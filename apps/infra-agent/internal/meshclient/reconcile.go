package meshclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Desired is the whole mesh view for one Node. Convex builds it from declared links
// (convexnode.decodeSnapshot). Grants come only from declared consumer links.
type Desired struct {
	V         int        `json:"v"`
	Fleet     []Peer     `json:"fleet"`
	Relays    Relays     `json:"relays"`
	Exposures []Exposure `json:"exposures"`
	Links     []Link     `json:"links"`
}

func validName(s string) bool {
	if len(s) < 1 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._-", c)
		if !ok {
			return false
		}
	}
	return true
}
func (d Desired) Validate() error {
	if d.V != 1 {
		return errors.New("mesh desired state must be v1")
	}
	if len(d.Fleet) > 4096 || len(d.Exposures) > 128 || len(d.Links) > 128 || len(d.Relays.List) > 16 {
		return errors.New("mesh desired state exceeds fleet/service/link limits")
	}
	for _, r := range d.Relays.List {
		if r.URL == "" || r.NoQUIC && r.QUICPort != 0 {
			return errors.New("invalid mesh relay entry")
		}
	}
	ids := map[string]bool{}
	for _, p := range d.Fleet {
		if !ValidID(p.ID) || ids[p.ID] || len(p.DirectAddrs) > 32 || len(p.RelayURLs) > 16 {
			return errors.New("invalid or duplicate fleet endpoint")
		}
		ids[p.ID] = true
	}
	names := map[string]bool{}
	for _, e := range d.Exposures {
		if !validName(e.Name) || names[e.Name] || len(e.AllowedPeers) > 4096 {
			return errors.New("invalid or duplicate mesh exposure")
		}
		names[e.Name] = true
		host, port, err := net.SplitHostPort(e.Target)
		p, eport := strconv.Atoi(port)
		if err != nil || eport != nil || p < 1 || p > 65535 || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
			return fmt.Errorf("exposure %s must target loopback", e.Name)
		}
		for _, peer := range e.AllowedPeers {
			if !ValidID(peer) {
				return errors.New("invalid exposure peer grant")
			}
		}
	}
	names = map[string]bool{}
	for _, l := range d.Links {
		if !validName(l.Name) || names[l.Name] || !validName(l.Service) || !ValidID(l.Peer) || l.Listen == "" {
			return errors.New("invalid or duplicate mesh link")
		}
		names[l.Name] = true
	}
	return nil
}

type Reconciler struct {
	Client *Client
	mu     sync.Mutex

	applied          bool
	appliedEndpoint  string
	appliedRelays    Relays
	appliedFleet     []Peer
	appliedExposures []Exposure
	appliedLinks     []Link
	batchUnsupported bool
}

// defaultMaxConnections matches erainfra-mesh's DEFAULT_MAX_CONNECTIONS (apps/mesh/src/api.rs).
const defaultMaxConnections uint32 = 256

func effectiveMaxConnections(v *uint32) uint32 {
	if v == nil {
		return defaultMaxConnections
	}
	return *v
}

func samePeerSet(a, b []string) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	x := slices.Clone(a)
	y := slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(slices.Compact(x), slices.Compact(y))
}

func sameExposure(got ExposureStatus, want Exposure) bool {
	return got.Name == want.Name &&
		got.Target == want.Target &&
		effectiveMaxConnections(got.MaxConnections) == effectiveMaxConnections(want.MaxConnections) &&
		samePeerSet(got.AllowedPeers, want.AllowedPeers)
}

func normalizeListen(listen string) string {
	portOnly := strings.TrimPrefix(listen, ":")
	if portOnly != "" {
		if p, err := strconv.Atoi(portOnly); err == nil && p >= 0 && p <= 65535 {
			return "127.0.0.1:" + portOnly
		}
	}
	return listen
}

func sameLink(got LinkStatus, want Link) bool {
	return got.Name == want.Name &&
		got.Peer == want.Peer &&
		got.Service == want.Service &&
		normalizeListen(got.Listen) == normalizeListen(want.Listen) &&
		effectiveMaxConnections(got.MaxConnections) == effectiveMaxConnections(want.MaxConnections)
}

func sameRelays(a, b Relays) bool {
	return a.AuthToken == b.AuthToken &&
		a.N0Fallback == b.N0Fallback &&
		slices.Equal(a.List, b.List)
}

func sameFleet(a, b []Peer) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	byID := make(map[string]Peer, len(a))
	for _, p := range a {
		byID[p.ID] = p
	}
	for _, p := range b {
		prev, ok := byID[p.ID]
		if !ok || !samePeerSet(prev.RelayURLs, p.RelayURLs) || !samePeerSet(prev.DirectAddrs, p.DirectAddrs) {
			return false
		}
	}
	return true
}

func exposuresDiffer(current []ExposureStatus, want []Exposure) bool {
	if len(current) != len(want) {
		return true
	}
	if len(want) == 0 {
		return false
	}
	byName := make(map[string]ExposureStatus, len(current))
	for _, e := range current {
		byName[e.Name] = e
	}
	for _, e := range want {
		got, ok := byName[e.Name]
		if !ok || !sameExposure(got, e) {
			return true
		}
	}
	return false
}

func linksDiffer(current []LinkStatus, want []Link) bool {
	if len(current) != len(want) {
		return true
	}
	if len(want) == 0 {
		return false
	}
	byName := make(map[string]LinkStatus, len(current))
	for _, l := range current {
		byName[l.Name] = l
	}
	for _, l := range want {
		got, ok := byName[l.Name]
		if !ok || !sameLink(got, l) {
			return true
		}
	}
	return false
}

func cloneUint32Ptr(p *uint32) *uint32 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func (r *Reconciler) invalidateApplied() {
	r.applied = false
	r.appliedEndpoint = ""
	r.appliedRelays = Relays{}
	r.appliedFleet = nil
	r.appliedExposures = nil
	r.appliedLinks = nil
}

func (r *Reconciler) recordApplied(endpointID string, d Desired) {
	r.applied = true
	r.appliedEndpoint = endpointID
	r.appliedRelays = Relays{
		List:       slices.Clone(d.Relays.List),
		AuthToken:  d.Relays.AuthToken,
		N0Fallback: d.Relays.N0Fallback,
	}
	r.appliedFleet = make([]Peer, len(d.Fleet))
	for i, p := range d.Fleet {
		r.appliedFleet[i] = Peer{
			ID:          p.ID,
			RelayURLs:   slices.Clone(p.RelayURLs),
			DirectAddrs: slices.Clone(p.DirectAddrs),
		}
	}
	r.appliedExposures = make([]Exposure, len(d.Exposures))
	for i, e := range d.Exposures {
		r.appliedExposures[i] = Exposure{
			Name:           e.Name,
			Target:         e.Target,
			AllowedPeers:   slices.Clone(e.AllowedPeers),
			MaxConnections: cloneUint32Ptr(e.MaxConnections),
		}
	}
	r.appliedLinks = make([]Link, len(d.Links))
	for i, l := range d.Links {
		r.appliedLinks[i] = Link{
			Name:           l.Name,
			Peer:           l.Peer,
			Service:        l.Service,
			Listen:         l.Listen,
			MaxConnections: cloneUint32Ptr(l.MaxConnections),
		}
	}
}

// Apply authoritatively removes absent names. When the daemon supports the atomic batch
// `reconcile` RPC it sends only the sections that changed in one call (and 0 mutating RPCs on a
// no-op poll). Older daemons that reject `reconcile` as an unknown operation fall back cleanly
// to the v1 per-item RPCs: revoking old grants first, updating relays and fleet, applying
// changed provider grants, then opening changed consumer listeners.
func (r *Reconciler) Apply(ctx context.Context, d Desired) (Status, error) {
	if err := d.Validate(); err != nil {
		return Status{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	current, err := r.Client.Status(ctx)
	if err != nil {
		return Status{}, err
	}

	exposuresChanged := exposuresDiffer(current.Exposures, d.Exposures)
	linksChanged := linksDiffer(current.Links, d.Links)
	drifted := r.applied && (r.appliedEndpoint != current.EndpointID ||
		exposuresDiffer(current.Exposures, r.appliedExposures) ||
		linksDiffer(current.Links, r.appliedLinks))
	relaysChanged := !r.applied || drifted || !sameRelays(r.appliedRelays, d.Relays)
	fleetChanged := !r.applied || drifted || !sameFleet(r.appliedFleet, d.Fleet)

	if !exposuresChanged && !linksChanged && !relaysChanged && !fleetChanged {
		return current, nil
	}

	if !r.batchUnsupported {
		var req ReconcileRequest
		if relaysChanged {
			relays := d.Relays
			req.Relays = &relays
		}
		if fleetChanged {
			fleet := d.Fleet
			req.Fleet = &fleet
		}
		if exposuresChanged {
			exposures := d.Exposures
			req.Exposures = &exposures
		}
		if linksChanged {
			links := d.Links
			req.Links = &links
		}
		res, err := r.Client.Reconcile(ctx, req)
		if err == nil {
			if !res.Changed {
				r.recordApplied(current.EndpointID, d)
				return current, nil
			}
			st, err := r.Client.Status(ctx)
			if err != nil {
				r.invalidateApplied()
				return Status{}, err
			}
			r.recordApplied(st.EndpointID, d)
			return st, nil
		}
		if !isUnknownOp(err) {
			r.invalidateApplied()
			return Status{}, err
		}
		r.batchUnsupported = true
	}

	st, err := r.applyV1(ctx, current, d, relaysChanged, fleetChanged)
	if err != nil {
		r.invalidateApplied()
		return Status{}, err
	}
	return st, nil
}

func (r *Reconciler) applyV1(ctx context.Context, current Status, d Desired, updateRelays, updateFleet bool) (Status, error) {
	mutated := false
	wantedExp := make(map[string]bool, len(d.Exposures))
	for _, e := range d.Exposures {
		wantedExp[e.Name] = true
	}
	currentExp := make(map[string]ExposureStatus, len(current.Exposures))
	// Revocation does not wait for a subsequent connect operation or a daemon restart.
	for _, e := range current.Exposures {
		if !wantedExp[e.Name] {
			if err := r.Client.Unexpose(ctx, e.Name); err != nil {
				return Status{}, err
			}
			mutated = true
		} else {
			currentExp[e.Name] = e
		}
	}
	wantedLinks := make(map[string]bool, len(d.Links))
	for _, l := range d.Links {
		wantedLinks[l.Name] = true
	}
	currentLinks := make(map[string]LinkStatus, len(current.Links))
	for _, l := range current.Links {
		if !wantedLinks[l.Name] {
			if err := r.Client.Unlink(ctx, l.Name); err != nil {
				return Status{}, err
			}
			mutated = true
		} else {
			currentLinks[l.Name] = l
		}
	}
	relaysChanged := false
	if updateRelays {
		var err error
		relaysChanged, err = r.Client.setRelays(ctx, d.Relays)
		if err != nil {
			return Status{}, err
		}
	}
	if updateFleet {
		if err := r.Client.SetFleet(ctx, d.Fleet); err != nil {
			return Status{}, err
		}
	}
	for _, e := range d.Exposures {
		if got, ok := currentExp[e.Name]; ok && sameExposure(got, e) {
			continue
		}
		if err := r.Client.Expose(ctx, e); err != nil {
			return Status{}, err
		}
		mutated = true
	}
	for _, l := range d.Links {
		if got, ok := currentLinks[l.Name]; ok && sameLink(got, l) {
			continue
		}
		if _, err := r.Client.Link(ctx, l); err != nil {
			return Status{}, err
		}
		mutated = true
	}
	if !mutated && !relaysChanged {
		r.recordApplied(current.EndpointID, d)
		return current, nil
	}
	st, err := r.Client.Status(ctx)
	if err != nil {
		return Status{}, err
	}
	r.recordApplied(st.EndpointID, d)
	return st, nil
}
