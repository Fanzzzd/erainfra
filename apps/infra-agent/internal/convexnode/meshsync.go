package convexnode

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	gw "github.com/Fanzzzd/erainfra/apps/infra-agent/internal/gateway"
	"github.com/Fanzzzd/erainfra/apps/infra-agent/internal/meshclient"
	"github.com/Fanzzzd/erainfra/apps/infra-agent/internal/oplog"
)

// Sidecar is this Node's erainfra-mesh endpoint as connect-convex drives it. agent.MeshManager
// implements it while holding the single-controller lock.
type Sidecar interface {
	EndpointStatus(context.Context) (meshclient.Status, error)
	SignChallenge(context.Context, string) (meshclient.Signature, error)
	ApplyDesired(context.Context, meshclient.Desired) (meshclient.Status, error)
}

// MeshOptions configures RunMesh. Zero durations take the production defaults.
type MeshOptions struct {
	Sidecar Sidecar
	// Relays is this Node's relay policy. Convex's snapshot carries no relay token (a secret) and
	// no fleet relay policy in this phase, so the snapshot's own relays field is ignored.
	Relays meshclient.Relays
	// Poll is how often the sidecar's status is read. Default 5 s.
	Poll time.Duration
	// Settle is how long a new address must stay unchanged before it is published, so a Node
	// that is still discovering addresses or flapping between networks publishes once. Default 3 s.
	Settle time.Duration
	// MinPublishGap bounds publications (two requests and a signature each). Default 30 s.
	MinPublishGap time.Duration
	// StatePoll is how often the snapshot revision is checked. Default 10 s.
	StatePoll time.Duration
	// Bridge resolves the address a `bridge:<port>` listener binds (bridge.go). Nil closes every
	// such link.
	Bridge BridgeResolver
	// RoutesFile, when set, receives the gateway route table from each applied snapshot
	// (gateway.Table), for the `infra-agent gateway` proxy to serve. Route removals, route
	// modifications, and gateway demotions are written before the sidecar applies a new snapshot;
	// new or changed routes are written only after the sidecar holds the links they use. While
	// Convex is unreachable the file is left alone, so the proxy keeps serving the last copy. A
	// Node that is not a gateway gets an empty table.
	RoutesFile string
	// Logf receives operator-facing messages. Default oplog.Printf, which logs through log/slog.
	// Messages never carry a credential, a relay token or a response body.
	Logf func(format string, args ...any)
}

// Convex limits on a published address (nodeState.challenge).
const (
	maxPublishedRelays = 8
	maxPublishedDirect = 16
	maxDirectAddrBytes = 128
	refusalReminder    = 10 * time.Minute
)

// Refusal codes Convex returns as the 409 body of endpoint/challenge or endpoint.
const (
	refusedKeyChanged = "endpoint_key_changed"
	refusedInUse      = "endpoint_in_use"
)

type endpointRefusal struct {
	code       string
	key        string // the sidecar key Convex refused
	registered string // the key Convex holds for this Node, "" if none
	at         time.Time
	reminded   time.Time
}

type meshLoop struct {
	c          *Client
	o          MeshOptions
	now        func() time.Time
	readRoutes func(string) (gw.Table, error)

	published     *meshclient.Peer
	publishedAt   time.Time
	candidate     *meshclient.Peer
	candidateFrom time.Time
	lastAttempt   time.Time
	refusal       *endpointRefusal

	revision        string
	desired         *meshclient.Desired
	desiredRevision string
	desiredIngress  *MeshIngress
	desiredClosed   []closedLink
	converged       bool
	applied         bool
	ingress         *MeshIngress // of the applied revision; nil when this Node is not a gateway
	// tableRevision is the revision ingress came from. m.revision can be cleared to refetch while a
	// link stays closed; the route table keeps the revision it was applied under.
	tableRevision       string
	routesFor           string // the revision whose route table is on disk (or reported missing)
	routesDirty         bool   // true when ingress/tableRevision has changes not yet flushed to RoutesFile
	routesRevokePending bool   // true until pending revocations for desiredIngress are applied
	lastState           time.Time
	stateDue            bool
	lastFailure         map[string]time.Time
	// closed lists the snapshot's links this Node left closed, for tests and status.
	closed []closedLink
}

func newMeshLoop(c *Client, o MeshOptions) *meshLoop {
	if o.Poll <= 0 {
		o.Poll = 5 * time.Second
	}
	if o.Settle <= 0 {
		o.Settle = 3 * time.Second
	}
	if o.MinPublishGap <= 0 {
		o.MinPublishGap = 30 * time.Second
	}
	if o.StatePoll <= 0 {
		o.StatePoll = 10 * time.Second
	}
	if o.Logf == nil {
		o.Logf = oplog.Printf
	}
	return &meshLoop{c: c, o: o, now: c.now, readRoutes: gw.ReadTable, lastFailure: map[string]time.Time{}}
}

// RunMesh keeps the sidecar's address published in Convex and the sidecar converged to Convex's
// snapshot until ctx ends. It never returns an error: every failure is logged and retried at the
// poll rate, except an endpoint refusal, which waits for an operator.
func (c *Client) RunMesh(ctx context.Context, o MeshOptions) {
	m := newMeshLoop(c, o)
	ticker := time.NewTicker(m.o.Poll)
	defer ticker.Stop()
	for {
		m.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *meshLoop) tick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	now := m.now()
	st, err := m.o.Sidecar.EndpointStatus(ctx)
	if err != nil {
		m.fail("status", "mesh sidecar status failed: %v", err)
		return
	}
	reg := m.c.registration()
	if !reg.known {
		return // the command loop's first heartbeat has not answered yet
	}
	key := st.EndpointID
	if m.refusal != nil {
		if !m.refusalCleared(key, reg) {
			if now.Sub(m.refusal.reminded) >= refusalReminder {
				m.refusal.reminded = now
				m.logRefusal()
			}
			return
		}
		m.o.Logf("connect-convex: the mesh endpoint refusal is resolved; publishing %s", key)
		m.refusal, m.published = nil, nil
	}
	if reg.id != "" && reg.id != key {
		m.refuse(refusedKeyChanged, key, reg.id, now)
		return
	}
	// An operator reset, seen in a heartbeat taken after this process published: publish again.
	if reg.id == "" && m.published != nil && reg.at.After(m.publishedAt) {
		m.published = nil
	}
	addr := publishable(st.Addr)
	if m.published == nil || !samePeer(addr, *m.published) {
		if m.candidate == nil || !samePeer(addr, *m.candidate) {
			m.candidate, m.candidateFrom = &addr, now
		}
		if now.Sub(m.candidateFrom) >= m.o.Settle && (m.lastAttempt.IsZero() || now.Sub(m.lastAttempt) >= m.o.MinPublishGap) {
			m.lastAttempt = now
			if err := m.c.publishEndpoint(ctx, m.o.Sidecar, addr); err != nil {
				var status apiStatusError
				if errors.As(err, &status) && (status.code == refusedKeyChanged || status.code == refusedInUse) {
					m.refuse(status.code, key, reg.id, now)
					return
				}
				m.fail("publish", "publishing the mesh endpoint failed, retrying in %s: %v", m.o.MinPublishGap, err)
			} else {
				// Taken after the publication finished: a heartbeat sent later reflects it.
				m.published, m.publishedAt, m.stateDue = &addr, m.now(), true
				// iroh puts only the home relay in an address, so naming it shows an operator which
				// relay peers reach this Node through (docs/runbooks/run-a-fleet-relay.md).
				m.o.Logf("connect-convex: published mesh endpoint %s (%d relay%s, %d direct addresses)", key, len(addr.RelayURLs), namedRelays(addr.RelayURLs, m.o.Relays.List), len(addr.DirectAddrs))
			}
		}
	}
	// Peers can reach this sidecar only at a key Convex has proven, so nothing is applied before
	// this process has published it.
	if m.published == nil || m.published.ID != key {
		return
	}
	stateApplied := false
	if m.stateDue || now.Sub(m.lastState) >= m.o.StatePoll {
		m.stateDue, m.lastState = false, now
		stateApplied = m.syncState(ctx)
	}
	if !stateApplied && m.desired != nil {
		if m.routesRevokePending {
			m.revokePendingRoutes()
		}
		if !m.converged {
			m.applyPending(ctx)
		} else if drifted(st, *m.desired) {
			if _, err := m.o.Sidecar.ApplyDesired(ctx, *m.desired); err != nil {
				m.converged = false
				m.fail("apply", "re-applying the mesh snapshot after sidecar drift failed: %v", err)
			}
		}
	}
	if m.routesDirty || (m.applied && m.routesFor != m.tableRevision) {
		m.writeRoutes()
	}
}

const revokingRevisionSuffix = "-revoking"

func isRevokingRevision(rev string) bool {
	return strings.Contains(rev, revokingRevisionSuffix)
}

// revokingRevision derives a deterministic revision string for an interim revoking route table
// from the desired snapshot revision and the table's gateway flag and routes. Including a digest
// of the table contents ensures gateway.Proxy.Reload never skips a replacement revoking table
// (for example, an empty table written after RoutesFile disappears during a same-revision
// restart) while keeping identical revoking tables idempotent.
func revokingRevision(revision string, ingress *MeshIngress) string {
	h := sha256.New()
	if ingress == nil {
		_, _ = h.Write([]byte("0\n"))
	} else {
		_, _ = h.Write([]byte("1\n"))
		routes := slices.Clone(ingress.Routes)
		slices.SortFunc(routes, func(a, b IngressRoute) int {
			return strings.Compare(a.Host, b.Host)
		})
		for _, r := range routes {
			_, _ = fmt.Fprintf(h, "%d:%s:", len(r.Host), r.Host)
			if r.Upstream == nil {
				_, _ = h.Write([]byte("nil\n"))
			} else {
				_, _ = fmt.Fprintf(h, "%d:%s\n", len(*r.Upstream), *r.Upstream)
			}
		}
	}
	sum := h.Sum(nil)
	return fmt.Sprintf("%s%s-%x", revision, revokingRevisionSuffix, sum[:6])
}

// revokePendingRoutes flushes route removals, route modifications, and gateway demotions to
// RoutesFile before Sidecar.ApplyDesired runs. A removed local App route bypasses the sidecar,
// so holding the old table until an unrelated listener bind succeeds would keep revoked routes
// reachable indefinitely. Brand-new routes wait until ApplyDesired succeeds.
func (m *meshLoop) revokePendingRoutes() {
	current := m.ingress
	if !m.applied && m.tableRevision == "" {
		if m.o.RoutesFile == "" {
			m.routesRevokePending = false
			return
		}
		tb, err := m.readRoutes(m.o.RoutesFile)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || m.desiredIngress == nil {
				// A running gateway proxy retains its last in-memory table when RoutesFile
				// disappears, so write an empty revoking table to clear stale routes even if
				// Sidecar.ApplyDesired keeps failing.
				if m.desiredIngress == nil {
					m.ingress = nil
				} else {
					m.ingress = &MeshIngress{}
				}
				m.tableRevision = revokingRevision(m.desiredRevision, m.ingress)
				m.routesDirty = true
				m.routesRevokePending = false
				m.writeRoutes()
				return
			}
			m.fail("routes", "reading existing gateway route table failed; retrying: %v", err)
			m.routesRevokePending = true
			return
		}
		if !tb.Gateway {
			m.routesRevokePending = false
			return
		}
		routes := make([]IngressRoute, len(tb.Routes))
		for i, r := range tb.Routes {
			routes[i] = IngressRoute(r)
		}
		current = &MeshIngress{Routes: routes}
	}
	m.routesRevokePending = false
	if m.desiredIngress == nil {
		if current != nil {
			m.ingress = nil
			m.tableRevision = revokingRevision(m.desiredRevision, m.ingress)
			m.routesDirty = true
			m.writeRoutes()
		}
		return
	}
	if current == nil {
		return
	}
	retained, changed := filterRetainedRoutes(current.Routes, m.desiredIngress.Routes)
	if !changed {
		return
	}
	m.ingress = &MeshIngress{Routes: retained}
	m.tableRevision = revokingRevision(m.desiredRevision, m.ingress)
	m.routesDirty = true
	m.writeRoutes()
}

func filterRetainedRoutes(current, desired []IngressRoute) ([]IngressRoute, bool) {
	desiredByHost := make(map[string]IngressRoute, len(desired))
	for _, r := range desired {
		desiredByHost[r.Host] = r
	}
	retained := make([]IngressRoute, 0, len(current))
	changed := false
	for _, r := range current {
		if want, ok := desiredByHost[r.Host]; ok && sameIngressRoute(r, want) {
			retained = append(retained, r)
		} else {
			changed = true
		}
	}
	return retained, changed
}

func sameIngressRoute(a, b IngressRoute) bool {
	if a.Host != b.Host {
		return false
	}
	if a.Upstream == nil || b.Upstream == nil {
		return a.Upstream == b.Upstream
	}
	return *a.Upstream == *b.Upstream
}

// writeRoutes hands the current route table to the gateway proxy. A failed write stays dirty and
// is retried on the next tick; the proxy keeps the previous table until one succeeds.
func (m *meshLoop) writeRoutes() {
	if m.o.RoutesFile == "" {
		if m.ingress != nil && !isRevokingRevision(m.tableRevision) {
			m.o.Logf("connect-convex: WARNING: Convex marks this Node a gateway, but ERAINFRA_GATEWAY_ROUTES_FILE is not set, so no gateway proxy receives its %d routes", len(m.ingress.Routes))
		}
		m.routesFor = m.tableRevision
		m.routesDirty = false
		return
	}
	t := gw.Table{V: 1, Revision: m.tableRevision, Gateway: m.ingress != nil, Routes: []gw.Route{}}
	if m.ingress != nil {
		for _, r := range m.ingress.Routes {
			t.Routes = append(t.Routes, gw.Route(r))
		}
	}
	if err := gw.WriteTable(m.o.RoutesFile, t); err != nil {
		m.fail("routes", "writing the gateway route table failed; the proxy keeps its last copy: %v", err)
		return
	}
	m.routesFor = m.tableRevision
	m.routesDirty = false
	if t.Gateway {
		m.o.Logf("connect-convex: gateway route table %s written (%d routes)", shortRevision(m.tableRevision), len(t.Routes))
	} else if isRevokingRevision(m.tableRevision) {
		m.o.Logf("connect-convex: gateway route table %s cleared", shortRevision(m.tableRevision))
	}
}

func (m *meshLoop) refusalCleared(key string, reg registration) bool {
	r := m.refusal
	if r.key != key {
		return true // the sidecar has another key now; judge that one afresh
	}
	if r.code == refusedInUse {
		return false // another Node holds this key; restart the agent once an operator fixes it
	}
	// Only a heartbeat taken after the refusal can show the operator's reset.
	return reg.at.After(r.at) && (reg.id == "" || reg.id == key)
}

func (m *meshLoop) refuse(code, key, registered string, now time.Time) {
	m.refusal = &endpointRefusal{code: code, key: key, registered: registered, at: m.now(), reminded: now}
	m.published = nil
	m.logRefusal()
}

func (m *meshLoop) logRefusal() {
	r := m.refusal
	switch r.code {
	case refusedInUse:
		m.o.Logf("connect-convex: ERROR: Convex refused mesh key %s because another Node already registered it. This Node's mesh links stay down. Give this Node its own key (a copied endpoint.key is the usual cause), or reset the other Node's endpoint, then restart the Infra Agent. Not retrying.", r.key)
	default:
		registered := r.registered
		if registered == "" {
			registered = "another key"
		}
		m.o.Logf("connect-convex: ERROR: Convex refused mesh key %s: this Node is registered as %s. This Node's mesh links stay down until an operator runs infra/nodes:resetEndpoint for it (only if the key change is expected), or the original endpoint.key is restored. Not retrying until then.", r.key, registered)
	}
}

// fail logs a retried failure at most once a minute per kind, so a dead sidecar does not flood
// the journal at the poll rate.
func (m *meshLoop) fail(kind, format string, args ...any) {
	now := m.now()
	if last, ok := m.lastFailure[kind]; ok && now.Sub(last) < time.Minute {
		return
	}
	m.lastFailure[kind] = now
	m.o.Logf("connect-convex: "+format, args...)
}

func (m *meshLoop) syncState(ctx context.Context) bool {
	var state struct {
		Revision  string          `json:"revision"`
		Unchanged bool            `json:"unchanged"`
		Desired   json.RawMessage `json:"desired"`
	}
	if err := m.c.request(ctx, http.MethodGet, "state?revision="+url.QueryEscape(m.revision), nil, &state); err != nil {
		m.fail("state", "fetching the mesh snapshot failed; keeping the last applied one: %v", err)
		return false
	}
	if state.Unchanged && state.Revision == m.revision && m.desired != nil {
		return false
	}
	d, closed, err := decodeSnapshot(ctx, state.Desired, m.o.Bridge)
	var ingress *MeshIngress
	if err == nil {
		ingress, err = decodeIngress(state.Desired)
	}
	if err != nil {
		m.fail("state", "refusing the mesh snapshot; keeping the last applied one: %v", err)
		return false
	}
	d.Relays = m.o.Relays
	// Adopt the latest validated desired snapshot before applying it, so a partial sidecar
	// failure (for example revocations applied before a listener bind fails) converges forward
	// on subsequent retries and never rolls back to an older snapshot carrying revoked grants.
	m.desired = &d
	m.desiredRevision = state.Revision
	m.desiredIngress = ingress
	m.desiredClosed = closed
	m.converged = false
	m.routesRevokePending = true
	if len(closed) > 0 {
		// Fetch the snapshot again at the next state poll, so a link closed for a transient reason
		// (the Docker daemon still starting) opens without waiting for Convex to change.
		m.revision = ""
	} else {
		m.revision = state.Revision
	}
	m.revokePendingRoutes()
	m.applyPending(ctx)
	return true
}

func (m *meshLoop) applyPending(ctx context.Context) {
	if _, err := m.o.Sidecar.ApplyDesired(ctx, *m.desired); err != nil {
		m.fail("apply", "applying mesh snapshot %s failed; retrying: %v", shortRevision(m.desiredRevision), err)
		return
	}
	alreadyApplied := m.applied && m.tableRevision == m.desiredRevision
	m.converged = true
	m.applied = true
	m.routesRevokePending = false
	m.ingress, m.tableRevision = m.desiredIngress, m.desiredRevision
	if !alreadyApplied || m.routesFor != m.tableRevision {
		m.routesDirty = true
	}
	m.closed = m.desiredClosed
	if len(m.desiredClosed) > 0 {
		for _, l := range m.desiredClosed {
			m.fail("link "+l.name, "mesh link %s stays closed: %s", l.name, l.reason)
		}
	}
	// A local record of what is applied, for an operator. Never a secret: no relay token is in it.
	recorded := *m.desired
	recorded.Relays.AuthToken = ""
	if b, err := json.Marshal(recorded); err == nil {
		_ = os.WriteFile(filepath.Join(m.c.cfg.StateDir, "desired.json"), b, 0600)
	}
	m.o.Logf("connect-convex: applied mesh snapshot %s (%d peers, %d exposures, %d links)", shortRevision(m.desiredRevision), len(m.desired.Fleet), len(m.desired.Exposures), len(m.desired.Links))
	if !alreadyApplied && m.desiredIngress != nil && m.desiredIngress.Overflow > 0 {
		m.o.Logf("connect-convex: ERROR: %d routes do not fit this gateway's mesh link budget and answer 503 here; see the ingress limits in docs/infra-management.md", m.desiredIngress.Overflow)
	}
}

func shortRevision(r string) string {
	base, rest, revoking := strings.Cut(r, revokingRevisionSuffix)
	if len(base) > 12 {
		base = base[:12]
	}
	if revoking {
		return base + revokingRevisionSuffix + rest
	}
	return base
}

// closedLink is a link of the snapshot this Node did not open, and why.
type closedLink struct{ name, reason string }

// decodeSnapshot checks a Convex snapshot and converts it into the reconciler's Desired. Every
// listener becomes a literal address before the sidecar sees it: a version-2 `bridge:<port>`
// listener is bound on this Node's Docker bridge gateway (bridge.go). A link whose listener
// cannot be resolved, or would bind every interface, is left out of the Desired and reported, so
// the reconciler keeps it closed; it never falls back to 0.0.0.0.
func decodeSnapshot(ctx context.Context, raw json.RawMessage, bridge BridgeResolver) (meshclient.Desired, []closedLink, error) {
	if len(raw) == 0 || len(raw) > 200*1024 || !json.Valid(raw) {
		return meshclient.Desired{}, nil, errors.New("invalid mesh desired state")
	}
	var from DesiredMesh
	if json.Unmarshal(raw, &from) != nil || (from.V != 1 && from.V != 2) {
		return meshclient.Desired{}, nil, errors.New("unsupported mesh desired state")
	}
	d := meshclient.Desired{V: 1, Fleet: []meshclient.Peer{}, Exposures: []meshclient.Exposure{}, Links: []meshclient.Link{}}
	for _, p := range from.Fleet {
		d.Fleet = append(d.Fleet, meshclient.Peer{ID: p.ID, RelayURLs: p.RelayURLs, DirectAddrs: p.DirectAddrs})
	}
	for _, e := range from.Exposures {
		d.Exposures = append(d.Exposures, meshclient.Exposure{Name: e.Name, Target: e.Target, AllowedPeers: e.AllowedPeers, MaxConnections: e.MaxConnections})
	}
	var closed []closedLink
	var gateway netip.Addr
	var gatewayErr error
	resolved := false
	for _, l := range from.Links {
		listen, reason := "", ""
		if port, scoped := strings.CutPrefix(l.Listen, "bridge:"); scoped {
			n, err := strconv.Atoi(port)
			switch {
			case from.V < 2:
				reason = "a bridge listener needs snapshot version 2"
			case err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port:
				reason = "invalid bridge listener port"
			default:
				if !resolved {
					resolved = true
					if bridge == nil {
						gatewayErr = errors.New("this agent has no Docker bridge resolver")
					} else {
						gateway, gatewayErr = bridge(ctx)
					}
				}
				if gatewayErr != nil {
					reason = "the Docker bridge address is unknown: " + gatewayErr.Error()
				} else {
					listen = netip.AddrPortFrom(gateway, uint16(n)).String()
				}
			}
		} else if addr, err := netip.ParseAddrPort(l.Listen); err != nil {
			reason = "invalid listener address"
		} else if addr.Addr().IsUnspecified() {
			reason = "refusing a listener on every interface"
		} else {
			listen = addr.String()
		}
		if reason != "" {
			closed = append(closed, closedLink{name: l.Name, reason: reason})
			continue
		}
		d.Links = append(d.Links, meshclient.Link{Name: l.Name, Peer: l.Peer, Service: l.Service, Listen: listen, MaxConnections: l.MaxConnections})
	}
	if err := d.Validate(); err != nil {
		return meshclient.Desired{}, nil, err
	}
	return d, closed, nil
}

// decodeIngress returns a gateway's route table from a snapshot decodeSnapshot accepted, or nil
// when the snapshot has none (the Node is not a gateway). A table that would send the proxy off
// loopback refuses the whole snapshot.
func decodeIngress(raw json.RawMessage) (*MeshIngress, error) {
	var from struct {
		Ingress *MeshIngress `json:"ingress"`
	}
	if err := json.Unmarshal(raw, &from); err != nil {
		return nil, err
	}
	if from.Ingress == nil {
		return nil, nil
	}
	t := gw.Table{V: 1, Gateway: true}
	for _, r := range from.Ingress.Routes {
		t.Routes = append(t.Routes, gw.Route(r))
	}
	if err := t.Validate(); err != nil {
		return nil, fmt.Errorf("gateway routes: %w", err)
	}
	return from.Ingress, nil
}

// drifted reports whether the sidecar no longer holds what was applied, for example after it
// restarted without its state file. Fleet and relays are not reported in a comparable form, so
// a drift in exposures or links re-applies the whole snapshot, which also restores them.
func drifted(st meshclient.Status, d meshclient.Desired) bool {
	if len(st.Exposures) != len(d.Exposures) || len(st.Links) != len(d.Links) {
		return true
	}
	exposures := map[string]meshclient.Exposure{}
	for _, e := range st.Exposures {
		exposures[e.Name] = e.Exposure
	}
	for _, want := range d.Exposures {
		got, ok := exposures[want.Name]
		if !ok || got.Target != want.Target || !sameSet(got.AllowedPeers, want.AllowedPeers) {
			return true
		}
	}
	links := map[string]meshclient.Link{}
	for _, l := range st.Links {
		links[l.Name] = l.Link
	}
	for _, want := range d.Links {
		got, ok := links[want.Name]
		if !ok || got.Peer != want.Peer || got.Service != want.Service {
			return true
		}
	}
	return false
}

func sameSet(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(slices.Compact(x), slices.Compact(y))
}

// publishable normalizes an address for comparison and fits it to Convex's limits. Order is not
// meaningful to a dialing peer, so sorting stops a reordered status from causing a publication.
func publishable(p meshclient.Peer) meshclient.Peer {
	relays := slices.Clone(p.RelayURLs)
	slices.Sort(relays)
	relays = slices.Compact(relays)
	if len(relays) > maxPublishedRelays {
		relays = relays[:maxPublishedRelays]
	}
	direct := []string{}
	for _, a := range p.DirectAddrs {
		if len(a) <= maxDirectAddrBytes {
			direct = append(direct, a)
		}
	}
	slices.Sort(direct)
	direct = slices.Compact(direct)
	if len(direct) > maxPublishedDirect {
		direct = direct[:maxPublishedDirect]
	}
	if relays == nil {
		relays = []string{}
	}
	return meshclient.Peer{ID: p.ID, RelayURLs: relays, DirectAddrs: direct}
}

// namedRelays is the relay part of the publication log line: empty for none, otherwise a space and
// the URLs. They come from the sidecar's own address and carry no token. A URL the Node's policy
// lists with a QUIC address discovery setting other than the default carries it, as written in
// ERAINFRA_MESH_RELAYS (" quic_port=443"), so the line shows what the Node measured the relay with.
func namedRelays(urls []string, policy []meshclient.Relay) string {
	var b strings.Builder
	for _, u := range urls {
		b.WriteString(" " + u)
		for _, r := range policy {
			if sameRelayURL(u, r.URL) {
				b.WriteString(r.QUICNote())
				break
			}
		}
	}
	return b.String()
}

// sameRelayURL compares a relay URL as iroh prints it (lowercase host, trailing slash) with one as
// an operator wrote it.
func sameRelayURL(a, b string) bool {
	norm := func(s string) string {
		u, err := url.Parse(s)
		if err != nil {
			return s
		}
		return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + strings.TrimSuffix(u.Path, "/")
	}
	return norm(a) == norm(b)
}

func samePeer(a, b meshclient.Peer) bool {
	return a.ID == b.ID && slices.Equal(a.RelayURLs, b.RelayURLs) && slices.Equal(a.DirectAddrs, b.DirectAddrs)
}

// publishEndpoint proves possession of the sidecar's key and publishes addr. The challenge message
// goes to the sidecar exactly as Convex sent it: JSON decoding and re-encoding preserve the UTF-8
// bytes, which is what both sides sign and verify.
func (c *Client) publishEndpoint(ctx context.Context, sidecar Sidecar, addr meshclient.Peer) error {
	var challenge struct {
		ChallengeID string `json:"challengeId"`
		Message     string `json:"message"`
	}
	if err := c.request(ctx, http.MethodPost, "endpoint/challenge", map[string]any{"address": addr}, &challenge); err != nil {
		return err
	}
	if challenge.ChallengeID == "" {
		return errors.New("convex issued no endpoint challenge")
	}
	sig, err := sidecar.SignChallenge(ctx, challenge.Message)
	if err != nil {
		return fmt.Errorf("sidecar could not sign the challenge: %w", err)
	}
	if sig.EndpointID != addr.ID {
		return errors.New("the sidecar's key changed while publishing")
	}
	return c.request(ctx, http.MethodPost, "endpoint", map[string]string{"challengeId": challenge.ChallengeID, "signature": sig.Signature}, nil)
}
