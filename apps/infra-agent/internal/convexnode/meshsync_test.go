//go:build !windows

package convexnode

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Fanzzzd/erainfra/apps/infra-agent/internal/agent"
	"github.com/Fanzzzd/erainfra/apps/infra-agent/internal/gateway"
	"github.com/Fanzzzd/erainfra/apps/infra-agent/internal/meshclient"
	"github.com/Fanzzzd/erainfra/apps/infra-agent/internal/meshclient/meshtest"
)

// meshNode is one connect-convex Infra Agent driven tick by tick on a fake clock: the production
// Client and meshLoop, the production MeshManager and NDJSON client, a fake sidecar on a real
// Unix socket and a fake Convex over HTTP.
type meshNode struct {
	t          *testing.T
	credential string
	client     *Client
	sidecar    *meshtest.Sidecar
	manager    *agent.MeshManager
	loop       *meshLoop
	clock      time.Time
	mu         sync.Mutex
	logs       []string
}

func newMeshNode(t *testing.T, f *fakeConvex, name string) *meshNode {
	t.Helper()
	n := &meshNode{t: t, credential: f.enroll(name), sidecar: meshtest.Start(t), clock: time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)}
	c, err := New(Config{URL: f.server.URL, Credential: n.credential, StateDir: privateDir(t), AllowHTTPForTests: true}, &fakeExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	c.now = func() time.Time { return n.clock }
	n.client = c
	control, err := os.MkdirTemp("", "mc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(control) })
	n.manager, err = agent.OpenMesh(t.Context(), agent.MeshOptions{Socket: n.sidecar.Socket, Dir: control})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.manager.Close() })
	n.loop = newMeshLoop(c, MeshOptions{
		Sidecar: n.manager,
		Relays:  meshclient.Relays{List: []meshclient.Relay{{URL: "https://relay.example", QUICPort: 443}}, AuthToken: "relay-secret"},
		Poll:    time.Second, Settle: 3 * time.Second, MinPublishGap: 30 * time.Second, StatePoll: 10 * time.Second,
		Logf: func(format string, args ...any) {
			n.mu.Lock()
			defer n.mu.Unlock()
			n.logs = append(n.logs, fmt.Sprintf(format, args...))
		},
	})
	return n
}

// heartbeat runs one command-loop step with a fresh heartbeat, as the next 15-second poll would.
func (n *meshNode) heartbeat() {
	n.t.Helper()
	n.client.lastHeartbeat = time.Time{}
	if _, err := n.client.Step(n.t.Context()); err != nil {
		n.t.Fatal(err)
	}
}

// advance moves the clock and runs one mesh tick.
func (n *meshNode) advance(d time.Duration) {
	n.clock = n.clock.Add(d)
	n.loop.tick(n.t.Context())
}

func (n *meshNode) logged(substr string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	count := 0
	for _, l := range n.logs {
		if strings.Contains(l, substr) {
			count++
		}
	}
	return count
}

func peerOf(s *meshtest.Sidecar, direct ...string) meshclient.Peer {
	return meshclient.Peer{ID: s.ID(), RelayURLs: []string{}, DirectAddrs: direct}
}

// Challenge, sign by the sidecar, publish; then the declared link's snapshot reaches the sidecar.
func TestConnectConvexPublishesWithProofThenAppliesSnapshot(t *testing.T) {
	f := newFakeConvex(t)
	a := newMeshNode(t, f, "a")
	peer := f.enroll("b")
	_, keyB, _ := ed25519.GenerateKey(nil)
	idB := hex.EncodeToString(keyB.Public().(ed25519.PublicKey))
	f.prove(peer, meshclient.Peer{ID: idB, RelayURLs: []string{}, DirectAddrs: []string{"192.0.2.7:4433"}})
	f.link("db", a.credential, peer, 5432, 0)

	a.advance(0)
	if challenges, _, _, _ := f.counts(); challenges != 0 {
		t.Fatal("published before the first heartbeat said which key Convex holds")
	}
	a.heartbeat()
	a.sidecar.SetAddr([]string{"https://relay.example/"}, []string{"10.0.0.2:41641", "127.0.0.1:41641", "10.0.0.2:41641"})
	a.advance(0)
	a.advance(time.Second)
	if challenges, _, _, _ := f.counts(); challenges != 0 {
		t.Fatal("published an address before it settled")
	}
	a.advance(2 * time.Second)
	challenges, publishes, full, _ := f.counts()
	if challenges != 1 || publishes != 1 || full != 1 {
		t.Fatalf("challenges=%d publishes=%d state=%d", challenges, publishes, full)
	}
	// The sidecar signed exactly the bytes Convex issued, and Convex verified them.
	signed := a.sidecar.Signed()
	if len(signed) != 1 || !strings.Contains(signed[0], challengeNote) || !strings.HasPrefix(signed[0], "erainfra/node-endpoint/v1\n{") {
		t.Fatalf("signed %q", signed)
	}
	registered, addr := f.registered(a.credential)
	want := meshclient.Peer{ID: a.sidecar.ID(), RelayURLs: []string{"https://relay.example/"}, DirectAddrs: []string{"10.0.0.2:41641", "127.0.0.1:41641"}}
	if registered != a.sidecar.ID() || addr == nil || !samePeer(*addr, want) {
		t.Fatalf("registered %s at %+v", registered, addr)
	}
	// The log names the home relay, which is how an operator checks a fleet relay took over.
	if line := "published mesh endpoint " + a.sidecar.ID() + " (1 relay https://relay.example/ quic_port=443, 2 direct addresses)"; a.logged(line) != 1 {
		t.Fatalf("no %q in %q", line, a.logs)
	}
	exposures := a.sidecar.Exposures()
	if len(exposures) != 1 || exposures["db"].Target != "127.0.0.1:5432" || !sameSet(exposures["db"].AllowedPeers, []string{idB}) {
		t.Fatalf("exposures %+v", exposures)
	}
	if fleet := a.sidecar.Fleet(); len(fleet) != 1 || fleet[0].ID != idB {
		t.Fatalf("fleet %+v", fleet)
	}
	// The Node's relay policy, token included, reaches the sidecar but not the local record.
	if r := a.sidecar.Relays(); r.AuthToken != "relay-secret" || len(r.List) != 1 || r.List[0] != (meshclient.Relay{URL: "https://relay.example", QUICPort: 443}) {
		t.Fatalf("relays %+v", r)
	}
	record, err := os.ReadFile(filepath.Join(a.client.cfg.StateDir, "desired.json"))
	if err != nil || strings.Contains(string(record), "relay-secret") || !strings.Contains(string(record), idB) {
		t.Fatalf("desired.json %s %v", record, err)
	}
	// The record keeps the relay's QUIC address discovery port and reads back as it was written.
	var recorded meshclient.Desired
	if err := json.Unmarshal(record, &recorded); err != nil || !strings.Contains(string(record), `"relays":[{"url":"https://relay.example","quic_port":443}]`) ||
		len(recorded.Relays.List) != 1 || recorded.Relays.List[0] != (meshclient.Relay{URL: "https://relay.example", QUICPort: 443}) {
		t.Fatalf("desired.json relays %s %+v %v", record, recorded.Relays, err)
	}
}

// A desired.json written before relay entries could be objects holds plain URL strings.
func TestOlderDesiredRecordStillDecodes(t *testing.T) {
	var d meshclient.Desired
	older := `{"v":1,"fleet":[],"relays":{"relays":["https://relay.example"],"n0_fallback":true},"exposures":[],"links":[]}`
	if err := json.Unmarshal([]byte(older), &d); err != nil || len(d.Relays.List) != 1 || d.Relays.List[0] != (meshclient.Relay{URL: "https://relay.example"}) || !d.Relays.N0Fallback {
		t.Fatalf("%+v %v", d.Relays, err)
	}
	if b, err := json.Marshal(d); err != nil || !strings.Contains(string(b), `"relays":{"relays":["https://relay.example"],"n0_fallback":true}`) {
		t.Fatalf("a plain URL must stay a plain string: %s %v", b, err)
	}
}

// The publication log names the home relay, and its QUIC address discovery setting when the
// policy sets one other than the default. iroh writes the URL with a trailing slash.
func TestNamedRelays(t *testing.T) {
	policy := []meshclient.Relay{
		{URL: "https://Relay.On99.ai", QUICPort: 443},
		{URL: "https://default.example", QUICPort: meshclient.DefaultQUICPort},
		{URL: "https://plain.example"},
		{URL: "https://noqad.example/", NoQUIC: true},
	}
	for urls, want := range map[string]string{
		"":                                    "",
		"https://relay.on99.ai/":              " https://relay.on99.ai/ quic_port=443",
		"https://default.example/":            " https://default.example/",
		"https://plain.example/":              " https://plain.example/",
		"https://noqad.example/":              " https://noqad.example/ quic=false",
		"https://aps1-1.relay.n0.iroh.link./": " https://aps1-1.relay.n0.iroh.link./",
	} {
		var list []string
		if urls != "" {
			list = []string{urls}
		}
		if got := namedRelays(list, policy); got != want {
			t.Errorf("namedRelays(%q) = %q, want %q", urls, got, want)
		}
	}
}

// A new address is republished once it settles, a flapping one is not, and publications are
// bounded by MinPublishGap.
func TestConnectConvexRepublishesChangedAddressWithDebounceAndRateBound(t *testing.T) {
	f := newFakeConvex(t)
	a := newMeshNode(t, f, "a")
	a.heartbeat()
	a.advance(0)
	a.advance(3 * time.Second)
	if _, publishes, _, _ := f.counts(); publishes != 1 {
		t.Fatal("first publication")
	}
	// A reordered status is not a change.
	a.sidecar.SetAddr(nil, []string{"127.0.0.1:41641"})
	for range 40 {
		a.advance(time.Second)
	}
	if _, publishes, _, _ := f.counts(); publishes != 1 {
		t.Fatalf("republished an unchanged address: %d", publishes)
	}
	// Flapping between networks every second never settles.
	for i := range 20 {
		a.sidecar.SetAddr(nil, []string{fmt.Sprintf("198.51.100.%d:41641", i)})
		a.advance(time.Second)
	}
	if _, publishes, _, _ := f.counts(); publishes != 1 {
		t.Fatalf("published a flapping address: %d", publishes)
	}
	// Settled: published after Settle, since the last attempt was long enough ago.
	a.sidecar.SetAddr(nil, []string{"203.0.113.9:41641"})
	a.advance(time.Second)
	a.advance(3 * time.Second)
	if _, publishes, _, _ := f.counts(); publishes != 2 {
		t.Fatalf("settled change not republished: %d", publishes)
	}
	if _, addr := f.registered(a.credential); addr == nil || addr.DirectAddrs[0] != "203.0.113.9:41641" {
		t.Fatalf("registered %+v", addr)
	}
	// Another settled change right away waits for MinPublishGap.
	a.sidecar.SetAddr(nil, []string{"203.0.113.10:41641"})
	for range 10 {
		a.advance(time.Second)
	}
	if _, publishes, _, _ := f.counts(); publishes != 2 {
		t.Fatalf("publication rate not bounded: %d", publishes)
	}
	for range 25 {
		a.advance(time.Second)
	}
	if _, publishes, _, _ := f.counts(); publishes != 3 {
		t.Fatalf("change never republished: %d", publishes)
	}
}

// A changed key on a registered Node is refused by Convex, logged loudly and not retried; an
// operator reset lets the new key publish.
func TestConnectConvexSurfacesAKeyChangeRefusalWithoutRetrying(t *testing.T) {
	f := newFakeConvex(t)
	a := newMeshNode(t, f, "a")
	a.heartbeat()
	a.advance(0)
	a.advance(3 * time.Second)
	old := a.sidecar.ID()
	if registered, _ := f.registered(a.credential); registered != old {
		t.Fatal("not published")
	}
	a.heartbeat()
	a.sidecar.Rekey()
	for range 121 {
		a.advance(5 * time.Second) // just over ten minutes
	}
	challenges, publishes, _, _ := f.counts()
	if challenges != 1 || publishes != 1 {
		t.Fatalf("retried a refused key: challenges=%d publishes=%d", challenges, publishes)
	}
	if a.logged("ERROR: Convex refused mesh key "+a.sidecar.ID()) < 1 || a.logged("resetEndpoint") < 1 || a.logged(old) < 1 {
		t.Fatalf("refusal not surfaced: %q", a.logs)
	}
	// One reminder per ten minutes, not one per poll.
	if n := a.logged("ERROR"); n != 2 {
		t.Fatalf("%d refusal lines in ten minutes", n)
	}
	// The heartbeat said the old key, so no challenge was even requested for the new one. A
	// stale heartbeat that has not seen the registration yet gets the refusal from Convex itself.
	b := newMeshNode(t, f, "b")
	b.heartbeat() // Convex holds no key for b yet...
	// ...and then registers another one before b's next heartbeat.
	f.prove(b.credential, meshclient.Peer{ID: strings.Repeat("ab", 32), RelayURLs: []string{}, DirectAddrs: []string{}})
	b.advance(0)
	b.advance(3 * time.Second)
	for range 30 {
		b.advance(5 * time.Second)
	}
	if b.logged("ERROR: Convex refused mesh key") != 1 {
		t.Fatalf("Convex's refusal not surfaced once: %q", b.logs)
	}
	if challenges, _, _, _ := f.counts(); challenges != 2 {
		t.Fatalf("challenge retried after a refusal: %d", challenges)
	}

	// The operator resets a's endpoint; the next heartbeat shows it and the new key publishes.
	f.reset(a.credential)
	a.advance(5 * time.Second)
	if _, publishes, _, _ := f.counts(); publishes != 1 {
		t.Fatal("acted on a reset before a heartbeat showed it")
	}
	a.heartbeat()
	a.advance(time.Second)
	a.advance(3 * time.Second)
	if registered, _ := f.registered(a.credential); registered != a.sidecar.ID() {
		t.Fatalf("new key not published after reset: %s", registered)
	}
	if a.logged("refusal is resolved") != 1 {
		t.Fatalf("%q", a.logs)
	}
}

// A key another Node holds is refused as endpoint_in_use and never retried.
func TestConnectConvexKeyHeldByAnotherNodeIsRefusedOnce(t *testing.T) {
	f := newFakeConvex(t)
	a := newMeshNode(t, f, "a")
	other := f.enroll("other")
	f.prove(other, peerOf(a.sidecar, "127.0.0.1:1"))
	a.heartbeat()
	for range 100 {
		a.advance(5 * time.Second)
	}
	if challenges, publishes, _, _ := f.counts(); challenges != 1 || publishes != 0 {
		t.Fatalf("challenges=%d publishes=%d", challenges, publishes)
	}
	if a.logged("another Node already registered it") != 1 {
		t.Fatalf("%q", a.logs)
	}
	if len(a.sidecar.Exposures())+len(a.sidecar.Links()) != 0 || a.sidecar.Ops("set_fleet") != 0 {
		t.Fatal("applied a snapshot for a key Convex refused")
	}
}

// An unchanged revision applies nothing; a changed one applies; sidecar drift re-applies.
func TestConnectConvexAppliesOnlyChangedRevisions(t *testing.T) {
	f := newFakeConvex(t)
	a := newMeshNode(t, f, "a")
	peer := f.enroll("b")
	f.prove(peer, meshclient.Peer{ID: strings.Repeat("bb", 32), RelayURLs: []string{}, DirectAddrs: []string{"192.0.2.7:4433"}})
	f.link("db", a.credential, peer, 5432, 0)
	a.heartbeat()
	a.advance(0)
	a.advance(3 * time.Second)
	reconciles := a.sidecar.Ops("reconcile")
	if reconciles != 1 || a.sidecar.Ops("expose") != 0 || a.sidecar.Ops("set_fleet") != 0 {
		t.Fatalf("first apply: reconcile=%d expose=%d set_fleet=%d", reconciles, a.sidecar.Ops("expose"), a.sidecar.Ops("set_fleet"))
	}
	for range 60 {
		a.advance(time.Second)
	}
	_, _, full, unchanged := f.counts()
	if full != 1 || unchanged != 6 {
		t.Fatalf("state polls: full=%d unchanged=%d", full, unchanged)
	}
	if a.sidecar.Ops("reconcile") != reconciles {
		t.Fatalf("an unchanged revision was applied: reconcile=%d", a.sidecar.Ops("reconcile"))
	}
	f.link("cache", peer, a.credential, 6379, 16379)
	a.advance(10 * time.Second)
	if links := a.sidecar.Links(); len(links) != 1 || links["cache"].Listen != "127.0.0.1:16379" {
		t.Fatalf("changed revision not applied: %+v", links)
	}
	// The sidecar restarted without its state: re-applied from the last snapshot, no fetch.
	_, _, full, _ = f.counts()
	a.sidecar.Forget()
	a.advance(time.Second)
	if len(a.sidecar.Exposures()) != 1 || len(a.sidecar.Links()) != 1 {
		t.Fatal("drift not repaired")
	}
	if _, _, again, _ := f.counts(); again != full {
		t.Fatal("drift repair fetched the snapshot")
	}
}

// A mesh state Convex refuses (for example a conflicting link name) must not stop commands.
func TestMeshStateFailureDoesNotBlockCommands(t *testing.T) {
	f := newFakeConvex(t)
	a := newMeshNode(t, f, "a")
	f.mu.Lock()
	f.stateStatus = http.StatusConflict
	f.commands = []map[string]string{{"node": a.credential, "id": "cmd-1", "key": "restart-1"}}
	f.mu.Unlock()
	a.heartbeat()
	a.advance(0)
	a.advance(3 * time.Second)
	a.advance(time.Minute)
	f.mu.Lock()
	result := f.results["cmd-1"]
	f.mu.Unlock()
	if result != "success" {
		t.Fatalf("command blocked behind mesh state: %q", result)
	}
	if a.logged("fetching the mesh snapshot failed") != 2 {
		t.Fatalf("%q", a.logs)
	}
}

// Run starts the mesh loop beside the command loop and stops both with the context.
func TestRunDrivesTheMeshLoop(t *testing.T) {
	f := newFakeConvex(t)
	a := newMeshNode(t, f, "a")
	a.client.now = time.Now
	a.client.Mesh = &MeshOptions{Sidecar: a.manager, Poll: 10 * time.Millisecond, Settle: 10 * time.Millisecond, MinPublishGap: 50 * time.Millisecond, StatePoll: 20 * time.Millisecond, Logf: func(string, ...any) {}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- a.client.Run(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if registered, _ := f.registered(a.credential); registered == a.sidecar.ID() {
			if _, _, full, _ := f.counts(); full > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("Run never published or fetched the snapshot")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil || ctx.Err() == nil {
			t.Fatalf("Run returned %v before its context ended", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

// The signature the sidecar returns verifies over the challenge as Convex stored it.
func TestChallengeBytesSurviveTheAgent(t *testing.T) {
	f := newFakeConvex(t)
	a := newMeshNode(t, f, "a")
	a.heartbeat()
	if err := a.client.publishEndpoint(t.Context(), a.manager, publishable(peerOf(a.sidecar, "127.0.0.1:41641"))); err != nil {
		t.Fatal(err)
	}
	signed := a.sidecar.Signed()[0]
	var parsed map[string]any
	if json.Unmarshal([]byte(strings.TrimPrefix(signed, "erainfra/node-endpoint/v1\n")), &parsed) != nil || parsed["note"] != challengeNote {
		t.Fatalf("message changed on the way to the sidecar: %q", signed)
	}
}

// When a newer snapshot revokes a peer grant and fails mid-way (for example a listener port is
// already in use after the daemon already applied fleet and exposure revocations), subsequent
// drift/retry ticks must never fall back to the previous snapshot and restore the revoked grant.
// Once the port clears, the daemon must converge forward to the newer snapshot.
func TestPartialReconcileFailureNeverReappliesRevokedGrant(t *testing.T) {
	f := newFakeConvex(t)
	a := newMeshNode(t, f, "a")

	peerA := f.enroll("peer-a")
	idA := strings.Repeat("aa", 32)
	f.prove(peerA, meshclient.Peer{ID: idA, RelayURLs: []string{}, DirectAddrs: []string{"192.0.2.10:4433"}})

	peerB := f.enroll("peer-b")
	idB := strings.Repeat("bb", 32)
	f.prove(peerB, meshclient.Peer{ID: idB, RelayURLs: []string{}, DirectAddrs: []string{"192.0.2.11:4433"}})

	// Revision 1: peerA is granted access to db on Node a.
	f.link("db", a.credential, peerA, 5432, 15432)
	a.heartbeat()
	a.advance(0)
	a.advance(3 * time.Second)

	if exps := a.sidecar.Exposures(); len(exps) != 1 || !sameSet(exps["db"].AllowedPeers, []string{idA}) {
		t.Fatalf("rev1 exposures = %+v, want peerA granted", exps)
	}
	if fleet := a.sidecar.Fleet(); len(fleet) != 1 || fleet[0].ID != idA {
		t.Fatalf("rev1 fleet = %+v, want peerA", fleet)
	}

	// Revision 2: revoke peerA's db grant and add a consumer link to peerB whose port bind fails.
	f.unlink("db", a.credential, peerA)
	f.link("cache", peerB, a.credential, 6379, 16379)
	a.sidecar.SetFailLink("cache", true)

	// Trigger state poll: sidecar applies revocations (removes peerA) then fails binding "cache".
	a.advance(10 * time.Second)
	assertPeerARevoked := func(when string) {
		t.Helper()
		if exps := a.sidecar.Exposures(); len(exps) != 0 {
			t.Fatalf("%s: revoked exposure reappeared: %+v", when, exps)
		}
		for _, p := range a.sidecar.Fleet() {
			if p.ID == idA {
				t.Fatalf("%s: revoked peerA restored in fleet: %+v", when, a.sidecar.Fleet())
			}
		}
	}
	assertPeerARevoked("after partial reconcile failure")
	if links := a.sidecar.Links(); len(links) != 0 {
		t.Fatalf("failing link should not be bound yet: %+v", links)
	}

	// Subsequent poll ticks (drift/retry ticks between StatePolls) must NEVER reapply rev1.
	for i := range 5 {
		a.advance(time.Second)
		assertPeerARevoked(fmt.Sprintf("drift/retry tick %d", i+1))
	}

	// Even if Convex is temporarily unreachable at the next StatePoll, never fall back to rev1.
	f.mu.Lock()
	f.stateStatus = http.StatusServiceUnavailable
	f.mu.Unlock()
	a.advance(10 * time.Second)
	assertPeerARevoked("during Convex outage while unconverged")

	// Clear the blocked port and restore Convex: the very next tick converges forward to rev2.
	a.sidecar.SetFailLink("cache", false)
	f.mu.Lock()
	f.stateStatus = 0
	f.mu.Unlock()
	a.advance(time.Second)

	assertPeerARevoked("after convergence")
	links := a.sidecar.Links()
	if len(links) != 1 || links["cache"].Peer != idB || links["cache"].Listen != "127.0.0.1:16379" {
		t.Fatalf("rev2 link not converged: %+v", links)
	}
	fleet := a.sidecar.Fleet()
	if len(fleet) != 1 || fleet[0].ID != idB {
		t.Fatalf("rev2 fleet = %+v, want only peerB", fleet)
	}
	record, err := os.ReadFile(filepath.Join(a.client.cfg.StateDir, "desired.json"))
	if err != nil || strings.Contains(string(record), idA) || !strings.Contains(string(record), idB) {
		t.Fatalf("desired.json = %s, err = %v", record, err)
	}

	// Once converged, steady-state polls send zero mutating reconcile calls.
	recAfter := a.sidecar.Ops("reconcile")
	for range 20 {
		a.advance(time.Second)
	}
	if a.sidecar.Ops("reconcile") != recAfter {
		t.Fatalf("converged snapshot re-applied: before=%d after=%d", recAfter, a.sidecar.Ops("reconcile"))
	}
}

type applySpySidecar struct {
	Sidecar
	beforeApply func()
}

func (s applySpySidecar) ApplyDesired(ctx context.Context, d meshclient.Desired) (meshclient.Status, error) {
	if s.beforeApply != nil {
		s.beforeApply()
	}
	return s.Sidecar.ApplyDesired(ctx, d)
}

// Gateway route removals and gateway demotions must be written to RoutesFile before
// Sidecar.ApplyDesired runs, so an unrelated listener bind failure cannot keep a removed local
// App route reachable indefinitely. Brand-new routes wait until ApplyDesired succeeds.
func TestGatewayRevocationsApplyBeforeSidecarFailureAndConverge(t *testing.T) {
	f := newFakeConvex(t)
	g := newMeshNode(t, f, "gw")
	routes := filepath.Join(t.TempDir(), "routes.json")
	g.loop.o.RoutesFile = routes

	// Record the RoutesFile contents seen immediately before each Sidecar.ApplyDesired call.
	var seenBeforeApply []gateway.Table
	g.loop.o.Sidecar = applySpySidecar{
		Sidecar: g.manager,
		beforeApply: func() {
			if tb, err := gateway.ReadTable(routes); err == nil {
				seenBeforeApply = append(seenBeforeApply, tb)
			}
		},
	}

	proxy, err := gateway.New(gateway.Config{Zones: []string{"example.test"}, RoutesFile: routes, Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}

	app1, _ := provenPeer(f, "app-1")
	app2, _ := provenPeer(f, "app-2")
	app3, _ := provenPeer(f, "app-3")

	// Rev 1: gateway has a local App route (127.0.0.1:8080) and a mesh route (web1).
	f.gateway(g.credential, true)
	f.route("localapp", g.credential, 8080, 0)
	f.route("web1", app1, 62001, 61234)

	g.heartbeat()
	g.advance(0)
	g.advance(3 * time.Second)

	tb := readRoutes(t, routes)
	if !tb.Gateway || len(tb.Routes) != 2 || upstreamOf(tb, "localapp") != "127.0.0.1:8080" || upstreamOf(tb, "web1") != "127.0.0.1:61234" {
		t.Fatalf("rev1 routes = %+v", tb)
	}
	if changed, err := proxy.Reload(); err != nil || !changed {
		t.Fatalf("proxy rev1 reload = (%v, %v), want (true, nil)", changed, err)
	}
	rev1 := tb.Revision

	// Rev 2: remove the local App route, keep web1, and add web2 whose listener bind fails.
	f.unroute("localapp")
	f.route("web2", app2, 62002, 61235)
	g.sidecar.SetFailLink("ingress.web2", true)
	seenBeforeApply = nil

	g.advance(10 * time.Second)

	// Verify RoutesFile was updated BEFORE Sidecar.ApplyDesired ran.
	if len(seenBeforeApply) != 1 {
		t.Fatalf("ApplyDesired saw %d pre-apply tables, want 1", len(seenBeforeApply))
	}
	if !seenBeforeApply[0].Gateway || len(seenBeforeApply[0].Routes) != 1 || upstreamOf(seenBeforeApply[0], "web1") != "127.0.0.1:61234" || upstreamOf(seenBeforeApply[0], "localapp") != "" || upstreamOf(seenBeforeApply[0], "web2") != "" {
		t.Fatalf("table before ApplyDesired = %+v, want only web1", seenBeforeApply[0])
	}

	// Verify RoutesFile immediately dropped localapp, kept web1, and did NOT add unready web2.
	tb = readRoutes(t, routes)
	if !tb.Gateway || len(tb.Routes) != 1 || upstreamOf(tb, "web1") != "127.0.0.1:61234" || upstreamOf(tb, "localapp") != "" || upstreamOf(tb, "web2") != "" {
		t.Fatalf("rev2 partial routes = %+v, want only web1", tb)
	}
	if tb.Revision == rev1 {
		t.Fatalf("rev2 revocation reused rev1 revision %q; proxy would skip reload", tb.Revision)
	}
	if changed, err := proxy.Reload(); err != nil || !changed {
		t.Fatalf("proxy rev2 revocation reload = (%v, %v), want (true, nil)", changed, err)
	}
	rev2Revoking := tb.Revision

	// Retry ticks while web2 still fails must keep localapp removed and web2 unpublished.
	for range 3 {
		g.advance(time.Second)
		tb = readRoutes(t, routes)
		if !tb.Gateway || len(tb.Routes) != 1 || upstreamOf(tb, "web1") != "127.0.0.1:61234" || upstreamOf(tb, "localapp") != "" || upstreamOf(tb, "web2") != "" {
			t.Fatalf("retry tick routes = %+v, want only web1", tb)
		}
	}

	// Rev 3: demote the Node from gateway while an unrelated link bind still fails in ApplyDesired.
	f.gateway(g.credential, false)
	f.link("cache", app3, g.credential, 6379, 16379)
	g.sidecar.SetFailLink("cache", true)
	seenBeforeApply = nil

	g.advance(10 * time.Second)

	if len(seenBeforeApply) != 1 || seenBeforeApply[0].Gateway || len(seenBeforeApply[0].Routes) != 0 {
		t.Fatalf("table before demotion ApplyDesired = %+v, want Gateway:false Routes:[]", seenBeforeApply)
	}
	tb = readRoutes(t, routes)
	if tb.Gateway || len(tb.Routes) != 0 {
		t.Fatalf("demoted routes = %+v, want Gateway:false Routes:[]", tb)
	}
	if tb.Revision == rev2Revoking {
		t.Fatalf("demotion reused revision %q; proxy would skip reload", tb.Revision)
	}
	if changed, err := proxy.Reload(); err != nil || !changed {
		t.Fatalf("proxy demotion reload = (%v, %v), want (true, nil)", changed, err)
	}

	// Clear the failing links and re-promote the gateway with web1 and web2 -> full convergence.
	g.sidecar.SetFailLink("cache", false)
	g.sidecar.SetFailLink("ingress.web2", false)
	f.gateway(g.credential, true)
	g.advance(10 * time.Second)

	tb = readRoutes(t, routes)
	if !tb.Gateway || len(tb.Routes) != 2 || upstreamOf(tb, "web1") != "127.0.0.1:61234" || upstreamOf(tb, "web2") != "127.0.0.1:61235" {
		t.Fatalf("converged routes = %+v, want web1 and web2", tb)
	}
	if isRevokingRevision(tb.Revision) {
		t.Fatalf("converged revision %q must not carry revoking suffix", tb.Revision)
	}
	if changed, err := proxy.Reload(); err != nil || !changed {
		t.Fatalf("proxy converged reload = (%v, %v), want (true, nil)", changed, err)
	}
	if links := g.sidecar.Links(); len(links) != 3 || links["ingress.web1"].Listen != "127.0.0.1:61234" || links["ingress.web2"].Listen != "127.0.0.1:61235" || links["cache"].Listen != "127.0.0.1:16379" {
		t.Fatalf("converged links = %+v", links)
	}
}

// When a gateway route is modified (for example a local App port changes) or a transient
// WriteTable failure blocks the immediate revocation write, the revoked state retries on
// subsequent ticks while ApplyDesired still fails, and promotes to the full revision once
// ApplyDesired succeeds.
func TestGatewayRevocationRetriesTransientWriteFailureAndPromotesOnConvergence(t *testing.T) {
	f := newFakeConvex(t)
	g := newMeshNode(t, f, "gw")
	routes := filepath.Join(t.TempDir(), "routes.json")
	g.loop.o.RoutesFile = routes

	proxy, err := gateway.New(gateway.Config{Zones: []string{"example.test"}, RoutesFile: routes, Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}

	app1, _ := provenPeer(f, "app-1")
	app2, _ := provenPeer(f, "app-2")

	// Rev 1: local App on 8080 and mesh route web1.
	f.gateway(g.credential, true)
	f.route("localapp", g.credential, 8080, 0)
	f.route("web1", app1, 62001, 61234)

	g.heartbeat()
	g.advance(0)
	g.advance(3 * time.Second)
	if changed, err := proxy.Reload(); err != nil || !changed {
		t.Fatalf("proxy rev1 reload = (%v, %v)", changed, err)
	}

	// Simulate a transient WriteTable failure (rename over a directory fails with EISDIR).
	if err := os.Remove(routes); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(routes, 0o755); err != nil {
		t.Fatal(err)
	}

	// Rev 2: modify localapp's port (8080 -> 8081), keep web1, add failing web2.
	f.route("localapp", g.credential, 8081, 0)
	f.route("web2", app2, 62002, 61235)
	g.sidecar.SetFailLink("ingress.web2", true)

	g.advance(10 * time.Second)
	if !g.loop.routesDirty {
		t.Fatal("routesDirty must stay true after a failed revocation write")
	}

	// Clear the transient filesystem error while ApplyDesired is still failing: the very next
	// retry tick must flush the revoked table (dropping modified localapp, keeping web1).
	if err := os.Remove(routes); err != nil {
		t.Fatal(err)
	}
	g.advance(time.Second)

	if g.loop.routesDirty {
		t.Fatal("routesDirty should clear after retry write succeeds")
	}
	tb := readRoutes(t, routes)
	if !tb.Gateway || len(tb.Routes) != 1 || upstreamOf(tb, "web1") != "127.0.0.1:61234" || upstreamOf(tb, "localapp") != "" || upstreamOf(tb, "web2") != "" {
		t.Fatalf("after write retry routes = %+v, want only web1", tb)
	}
	if changed, err := proxy.Reload(); err != nil || !changed {
		t.Fatalf("proxy rev2 revocation reload = (%v, %v), want (true, nil)", changed, err)
	}

	// Now clear the listener bind failure on the SAME rev2 snapshot: ApplyDesired succeeds and
	// promotes the full table (including modified localapp:8081 and web2) under rev2's revision.
	g.sidecar.SetFailLink("ingress.web2", false)
	g.advance(time.Second)

	tb = readRoutes(t, routes)
	if !tb.Gateway || len(tb.Routes) != 3 || upstreamOf(tb, "localapp") != "127.0.0.1:8081" || upstreamOf(tb, "web1") != "127.0.0.1:61234" || upstreamOf(tb, "web2") != "127.0.0.1:61235" {
		t.Fatalf("after rev2 convergence routes = %+v, want localapp:8081, web1, web2", tb)
	}
	if isRevokingRevision(tb.Revision) {
		t.Fatalf("converged revision %q must not carry revoking suffix", tb.Revision)
	}
	if changed, err := proxy.Reload(); err != nil || !changed {
		t.Fatalf("proxy rev2 converged reload = (%v, %v), want (true, nil)", changed, err)
	}
}

// After a process restart (!applied, empty tableRevision), a transient ReadTable failure while
// Sidecar.ApplyDesired keeps failing must not stall gateway route revocations even when Convex
// answers Unchanged on subsequent polls. Once ReadTable recovers, revoked local App routes are
// dropped independently of sidecar convergence, and the full table promotes once ApplyDesired
// succeeds.
func TestGatewayRevocationRetriesAfterRestartReadError(t *testing.T) {
	f := newFakeConvex(t)
	g := newMeshNode(t, f, "gw")
	routes := filepath.Join(t.TempDir(), "routes.json")
	g.loop.o.RoutesFile = routes

	localUpstream := "127.0.0.1:8080"
	web1Upstream := "127.0.0.1:61234"
	preRestart := gateway.Table{
		V:        1,
		Revision: "pre-restart-rev",
		Gateway:  true,
		Routes: []gateway.Route{
			{Host: "localapp", Upstream: &localUpstream},
			{Host: "web1", Upstream: &web1Upstream},
		},
	}
	if err := gateway.WriteTable(routes, preRestart); err != nil {
		t.Fatal(err)
	}

	proxy, err := gateway.New(gateway.Config{Zones: []string{"example.test"}, RoutesFile: routes, Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := proxy.Reload(); err != nil || !changed {
		t.Fatalf("proxy initial reload = (%v, %v), want (true, nil)", changed, err)
	}

	app1, _ := provenPeer(f, "app-1")
	app2, _ := provenPeer(f, "app-2")
	// Desired snapshot after restart: localapp is revoked, web1 stays, web2 is new and fails bind.
	f.gateway(g.credential, true)
	f.route("web1", app1, 62001, 61234)
	f.route("web2", app2, 62002, 61235)
	g.sidecar.SetFailLink("ingress.web2", true)

	failRead := true
	g.loop.readRoutes = func(path string) (gateway.Table, error) {
		if failRead {
			return gateway.Table{}, errors.New("transient read failure")
		}
		return gateway.ReadTable(path)
	}

	// Tick 1: publish and fetch snapshot; ReadTable fails and ApplyDesired fails.
	g.heartbeat()
	g.advance(0)
	g.advance(3 * time.Second)

	if !g.loop.routesRevokePending {
		t.Fatal("routesRevokePending must stay true after a transient ReadTable failure")
	}
	if g.loop.applied || g.loop.tableRevision != "" {
		t.Fatalf("loop state after tick 1: applied=%v tableRevision=%q", g.loop.applied, g.loop.tableRevision)
	}
	tb := readRoutes(t, routes)
	if tb.Revision != preRestart.Revision || len(tb.Routes) != 2 || upstreamOf(tb, "localapp") != localUpstream || upstreamOf(tb, "web1") != web1Upstream {
		t.Fatalf("tick 1 unexpectedly modified RoutesFile: %+v", tb)
	}
	if g.logged("reading existing gateway route table failed; retrying") != 1 {
		t.Fatalf("expected transient read failure log, got %q", g.logs)
	}

	// Tick 2: Convex returns Unchanged, ApplyDesired still fails, ReadTable now succeeds.
	failRead = false
	g.advance(10 * time.Second)

	if _, _, full, unchanged := f.counts(); full != 1 || unchanged != 1 {
		t.Fatalf("state poll counts after tick 2: full=%d unchanged=%d, want 1 and 1", full, unchanged)
	}
	if g.loop.routesRevokePending {
		t.Fatal("routesRevokePending should clear after ReadTable recovers")
	}
	if g.loop.applied {
		t.Fatal("applied must stay false while ApplyDesired is still failing")
	}
	tb = readRoutes(t, routes)
	if !tb.Gateway || len(tb.Routes) != 1 || upstreamOf(tb, "web1") != web1Upstream || upstreamOf(tb, "localapp") != "" || upstreamOf(tb, "web2") != "" {
		t.Fatalf("tick 2 routes = %+v, want only web1", tb)
	}
	if !strings.HasPrefix(tb.Revision, g.loop.desiredRevision+revokingRevisionSuffix+"-") {
		t.Fatalf("tick 2 revision %q must carry revoking prefix %q", tb.Revision, g.loop.desiredRevision+revokingRevisionSuffix+"-")
	}
	if changed, err := proxy.Reload(); err != nil || !changed {
		t.Fatalf("proxy tick 2 revocation reload = (%v, %v), want (true, nil)", changed, err)
	}

	// Tick 3: ApplyDesired succeeds; full table promotes under <rev>.
	g.sidecar.SetFailLink("ingress.web2", false)
	g.advance(time.Second)

	if !g.loop.applied || !g.loop.converged || g.loop.routesRevokePending {
		t.Fatalf("tick 3 loop state: applied=%v converged=%v revokePending=%v", g.loop.applied, g.loop.converged, g.loop.routesRevokePending)
	}
	tb = readRoutes(t, routes)
	if !tb.Gateway || len(tb.Routes) != 2 || upstreamOf(tb, "web1") != web1Upstream || upstreamOf(tb, "web2") != "127.0.0.1:61235" || upstreamOf(tb, "localapp") != "" {
		t.Fatalf("tick 3 promoted routes = %+v, want web1 and web2", tb)
	}
	if tb.Revision != g.loop.desiredRevision || isRevokingRevision(tb.Revision) {
		t.Fatalf("tick 3 revision = %q, want %q", tb.Revision, g.loop.desiredRevision)
	}
	if changed, err := proxy.Reload(); err != nil || !changed {
		t.Fatalf("proxy tick 3 promoted reload = (%v, %v), want (true, nil)", changed, err)
	}
}

// After a process restart, if the Node is demoted from gateway while ReadTable fails with a
// non-ErrNotExist error and Sidecar.ApplyDesired also fails, RoutesFile must still be overwritten
// immediately with Gateway:false and empty routes without waiting to parse the stale file.
func TestGatewayDemotionAfterRestartIgnoresReadError(t *testing.T) {
	f := newFakeConvex(t)
	g := newMeshNode(t, f, "gw")
	routes := filepath.Join(t.TempDir(), "routes.json")
	g.loop.o.RoutesFile = routes

	localUpstream := "127.0.0.1:8080"
	web1Upstream := "127.0.0.1:61234"
	preRestart := gateway.Table{
		V:        1,
		Revision: "pre-restart-rev",
		Gateway:  true,
		Routes: []gateway.Route{
			{Host: "localapp", Upstream: &localUpstream},
			{Host: "web1", Upstream: &web1Upstream},
		},
	}
	if err := gateway.WriteTable(routes, preRestart); err != nil {
		t.Fatal(err)
	}

	proxy, err := gateway.New(gateway.Config{Zones: []string{"example.test"}, RoutesFile: routes, Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := proxy.Reload(); err != nil || !changed {
		t.Fatalf("proxy initial reload = (%v, %v), want (true, nil)", changed, err)
	}

	var seenBeforeApply []gateway.Table
	g.loop.o.Sidecar = applySpySidecar{
		Sidecar: g.manager,
		beforeApply: func() {
			if tb, err := gateway.ReadTable(routes); err == nil {
				seenBeforeApply = append(seenBeforeApply, tb)
			}
		},
	}
	g.loop.readRoutes = func(string) (gateway.Table, error) {
		return gateway.Table{}, errors.New("corrupt routes file")
	}

	app1, _ := provenPeer(f, "app-1")
	f.gateway(g.credential, false)
	f.link("cache", app1, g.credential, 6379, 16379)
	g.sidecar.SetFailLink("cache", true)

	g.heartbeat()
	g.advance(0)
	g.advance(3 * time.Second)

	if g.loop.routesRevokePending || g.loop.routesDirty || g.loop.applied {
		t.Fatalf("demotion state: revokePending=%v dirty=%v applied=%v", g.loop.routesRevokePending, g.loop.routesDirty, g.loop.applied)
	}
	if len(seenBeforeApply) != 1 || seenBeforeApply[0].Gateway || len(seenBeforeApply[0].Routes) != 0 {
		t.Fatalf("table before ApplyDesired = %+v, want Gateway:false Routes:[]", seenBeforeApply)
	}
	tb := readRoutes(t, routes)
	if tb.Gateway || len(tb.Routes) != 0 {
		t.Fatalf("demoted routes = %+v, want Gateway:false Routes:[]", tb)
	}
	if !strings.HasPrefix(tb.Revision, g.loop.desiredRevision+revokingRevisionSuffix+"-") || tb.Revision == preRestart.Revision {
		t.Fatalf("demoted revision = %q, want revoking revision", tb.Revision)
	}
	if changed, err := proxy.Reload(); err != nil || !changed {
		t.Fatalf("proxy demotion reload = (%v, %v), want (true, nil)", changed, err)
	}
}

// When RoutesFile disappears before an Infra Agent restart, a running gateway.Proxy retains its
// last in-memory route table. Restarting the Infra Agent while Sidecar.ApplyDesired keeps failing
// (and Convex answers Unchanged) must still write an empty revoking table so the proxy drops
// stale routes, both when the Node stays a gateway and when it is demoted.
func TestGatewayMissingRoutesFileAfterRestartRevokesProxyRoutes(t *testing.T) {
	serveHost := func(t *testing.T, p *gateway.Proxy, host string) (int, string) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+host+"/", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	t.Run("gateway_stays_gateway", func(t *testing.T) {
		localApp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("local-app-ok"))
		}))
		t.Cleanup(localApp.Close)
		localPort := portOf(t, localApp.Listener.Addr().String())

		f := newFakeConvex(t)
		routes := filepath.Join(t.TempDir(), "routes.json")
		g1 := newMeshNode(t, f, "gw")
		g1.loop.o.RoutesFile = routes

		app1, _ := provenPeer(f, "app-1")
		app2, _ := provenPeer(f, "app-2")

		// Rev 1: gateway serves a local App route and a mesh route.
		f.gateway(g1.credential, true)
		f.route("localapp", g1.credential, localPort, 0)
		f.route("web1", app1, 62001, 61234)

		g1.heartbeat()
		g1.advance(0)
		g1.advance(3 * time.Second)

		proxy, err := gateway.New(gateway.Config{Zones: []string{"example.test"}, RoutesFile: routes, Logf: func(string, ...any) {}})
		if err != nil {
			t.Fatal(err)
		}
		if changed, err := proxy.Reload(); err != nil || !changed {
			t.Fatalf("proxy initial reload = (%v, %v), want (true, nil)", changed, err)
		}
		if code, body := serveHost(t, proxy, "localapp.example.test"); code != http.StatusOK || body != "local-app-ok" {
			t.Fatalf("initial localapp response = (%d, %q), want (200, local-app-ok)", code, body)
		}

		// Remove RoutesFile: proxy.Reload fails, and the proxy keeps serving the stale table.
		if err := os.Remove(routes); err != nil {
			t.Fatal(err)
		}
		if changed, err := proxy.Reload(); changed || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("proxy reload after remove = (%v, %v), want (false, ErrNotExist)", changed, err)
		}
		if code, body := serveHost(t, proxy, "localapp.example.test"); code != http.StatusOK || body != "local-app-ok" {
			t.Fatalf("stale localapp response = (%d, %q), want (200, local-app-ok)", code, body)
		}

		// Rev 2: revoke localapp, keep web1, add web2 whose listener bind keeps failing.
		f.unroute("localapp")
		f.route("web2", app2, 62002, 61235)

		// Restart the Infra Agent sharing the same RoutesFile path.
		g2 := newMeshNode(t, f, "gw")
		g2.loop.o.RoutesFile = routes
		g2.sidecar.SetFailLink("ingress.web2", true)
		var seenBeforeApply []gateway.Table
		g2.loop.o.Sidecar = applySpySidecar{
			Sidecar: g2.manager,
			beforeApply: func() {
				if tb, err := gateway.ReadTable(routes); err == nil {
					seenBeforeApply = append(seenBeforeApply, tb)
				}
			},
		}

		_, _, fullBefore, unchangedBefore := f.counts()
		g2.heartbeat()
		g2.advance(0)
		g2.advance(3 * time.Second)

		if g2.loop.applied || g2.loop.converged || g2.loop.routesRevokePending || g2.loop.routesDirty {
			t.Fatalf("post-restart state = applied:%v converged:%v revokePending:%v dirty:%v",
				g2.loop.applied, g2.loop.converged, g2.loop.routesRevokePending, g2.loop.routesDirty)
		}
		if len(seenBeforeApply) != 1 || !seenBeforeApply[0].Gateway || len(seenBeforeApply[0].Routes) != 0 {
			t.Fatalf("table before ApplyDesired = %+v, want Gateway:true Routes:[]", seenBeforeApply)
		}
		tb := readRoutes(t, routes)
		if !tb.Gateway || len(tb.Routes) != 0 {
			t.Fatalf("revoking routes = %+v, want Gateway:true Routes:[]", tb)
		}
		wantRevoking := revokingRevision(g2.loop.desiredRevision, &MeshIngress{})
		if tb.Revision != wantRevoking || !strings.HasPrefix(tb.Revision, g2.loop.desiredRevision+revokingRevisionSuffix+"-") {
			t.Fatalf("revoking revision = %q, want %q", tb.Revision, wantRevoking)
		}
		if changed, err := proxy.Reload(); err != nil || !changed {
			t.Fatalf("proxy revoking reload = (%v, %v), want (true, nil)", changed, err)
		}
		if code, _ := serveHost(t, proxy, "localapp.example.test"); code != http.StatusNotFound {
			t.Fatalf("revoked localapp status = %d, want 404", code)
		}

		// Keep ApplyDesired failing across subsequent StatePolls where Convex returns Unchanged.
		for range 2 {
			g2.advance(10 * time.Second)
		}
		_, _, fullAfter, unchangedAfter := f.counts()
		if fullAfter != fullBefore+1 || unchangedAfter < unchangedBefore+2 {
			t.Fatalf("state polls = full:%d->%d unchanged:%d->%d", fullBefore, fullAfter, unchangedBefore, unchangedAfter)
		}
		tb = readRoutes(t, routes)
		if !tb.Gateway || len(tb.Routes) != 0 || tb.Revision != wantRevoking {
			t.Fatalf("routes during unchanged retries = %+v", tb)
		}
		if code, _ := serveHost(t, proxy, "localapp.example.test"); code != http.StatusNotFound {
			t.Fatalf("localapp status during retries = %d, want 404", code)
		}

		// Once ApplyDesired succeeds, the full table promotes cleanly under <rev>.
		g2.sidecar.SetFailLink("ingress.web2", false)
		g2.advance(time.Second)

		if !g2.loop.applied || !g2.loop.converged || g2.loop.routesRevokePending || g2.loop.routesDirty {
			t.Fatalf("converged state = applied:%v converged:%v revokePending:%v dirty:%v",
				g2.loop.applied, g2.loop.converged, g2.loop.routesRevokePending, g2.loop.routesDirty)
		}
		tb = readRoutes(t, routes)
		if !tb.Gateway || len(tb.Routes) != 2 || upstreamOf(tb, "web1") != "127.0.0.1:61234" || upstreamOf(tb, "web2") != "127.0.0.1:61235" || upstreamOf(tb, "localapp") != "" {
			t.Fatalf("promoted routes = %+v, want web1 and web2", tb)
		}
		if tb.Revision != g2.loop.desiredRevision || isRevokingRevision(tb.Revision) {
			t.Fatalf("promoted revision = %q, want %q", tb.Revision, g2.loop.desiredRevision)
		}
		if changed, err := proxy.Reload(); err != nil || !changed {
			t.Fatalf("proxy promoted reload = (%v, %v), want (true, nil)", changed, err)
		}
		if code, _ := serveHost(t, proxy, "localapp.example.test"); code != http.StatusNotFound {
			t.Fatalf("localapp status after promote = %d, want 404", code)
		}
	})

	t.Run("gateway_demoted", func(t *testing.T) {
		localApp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("local-app-ok"))
		}))
		t.Cleanup(localApp.Close)
		localPort := portOf(t, localApp.Listener.Addr().String())

		f := newFakeConvex(t)
		routes := filepath.Join(t.TempDir(), "routes.json")
		g1 := newMeshNode(t, f, "gw")
		g1.loop.o.RoutesFile = routes

		app1, _ := provenPeer(f, "app-1")
		f.gateway(g1.credential, true)
		f.route("localapp", g1.credential, localPort, 0)
		f.route("web1", app1, 62001, 61234)

		g1.heartbeat()
		g1.advance(0)
		g1.advance(3 * time.Second)

		proxy, err := gateway.New(gateway.Config{Zones: []string{"example.test"}, RoutesFile: routes, Logf: func(string, ...any) {}})
		if err != nil {
			t.Fatal(err)
		}
		if changed, err := proxy.Reload(); err != nil || !changed {
			t.Fatalf("proxy initial reload = (%v, %v), want (true, nil)", changed, err)
		}
		if code, body := serveHost(t, proxy, "localapp.example.test"); code != http.StatusOK || body != "local-app-ok" {
			t.Fatalf("initial localapp response = (%d, %q), want (200, local-app-ok)", code, body)
		}

		// Remove RoutesFile: proxy.Reload fails and keeps serving the stale route.
		if err := os.Remove(routes); err != nil {
			t.Fatal(err)
		}
		if changed, err := proxy.Reload(); changed || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("proxy reload after remove = (%v, %v), want (false, ErrNotExist)", changed, err)
		}
		if code, body := serveHost(t, proxy, "localapp.example.test"); code != http.StatusOK || body != "local-app-ok" {
			t.Fatalf("stale localapp response = (%d, %q), want (200, local-app-ok)", code, body)
		}

		// Demote the gateway in Convex while an unrelated link bind keeps failing.
		f.gateway(g1.credential, false)
		f.link("cache", app1, g1.credential, 6379, 16379)

		g2 := newMeshNode(t, f, "gw")
		g2.loop.o.RoutesFile = routes
		g2.sidecar.SetFailLink("cache", true)
		var seenBeforeApply []gateway.Table
		g2.loop.o.Sidecar = applySpySidecar{
			Sidecar: g2.manager,
			beforeApply: func() {
				if tb, err := gateway.ReadTable(routes); err == nil {
					seenBeforeApply = append(seenBeforeApply, tb)
				}
			},
		}

		_, _, fullBefore, unchangedBefore := f.counts()
		g2.heartbeat()
		g2.advance(0)
		g2.advance(3 * time.Second)

		if g2.loop.applied || g2.loop.converged || g2.loop.routesRevokePending || g2.loop.routesDirty {
			t.Fatalf("post-restart demotion state = applied:%v converged:%v revokePending:%v dirty:%v",
				g2.loop.applied, g2.loop.converged, g2.loop.routesRevokePending, g2.loop.routesDirty)
		}
		if len(seenBeforeApply) != 1 || seenBeforeApply[0].Gateway || len(seenBeforeApply[0].Routes) != 0 {
			t.Fatalf("table before demotion ApplyDesired = %+v, want Gateway:false Routes:[]", seenBeforeApply)
		}
		tb := readRoutes(t, routes)
		if tb.Gateway || len(tb.Routes) != 0 {
			t.Fatalf("demoted routes = %+v, want Gateway:false Routes:[]", tb)
		}
		wantDemoted := revokingRevision(g2.loop.desiredRevision, nil)
		if tb.Revision != wantDemoted || !strings.HasPrefix(tb.Revision, g2.loop.desiredRevision+revokingRevisionSuffix+"-") {
			t.Fatalf("demoted revision = %q, want %q", tb.Revision, wantDemoted)
		}
		if changed, err := proxy.Reload(); err != nil || !changed {
			t.Fatalf("proxy demotion reload = (%v, %v), want (true, nil)", changed, err)
		}
		if code, _ := serveHost(t, proxy, "localapp.example.test"); code != http.StatusNotFound {
			t.Fatalf("demoted localapp status = %d, want 404", code)
		}

		// Subsequent Unchanged polls while ApplyDesired still fails keep routes empty.
		g2.advance(10 * time.Second)
		_, _, fullAfter, unchangedAfter := f.counts()
		if fullAfter != fullBefore+1 || unchangedAfter < unchangedBefore+1 {
			t.Fatalf("state polls = full:%d->%d unchanged:%d->%d", fullBefore, fullAfter, unchangedBefore, unchangedAfter)
		}
		if code, _ := serveHost(t, proxy, "localapp.example.test"); code != http.StatusNotFound {
			t.Fatalf("demoted localapp status after unchanged poll = %d, want 404", code)
		}

		// Once ApplyDesired succeeds, the final non-gateway table promotes under <rev>.
		g2.sidecar.SetFailLink("cache", false)
		g2.advance(time.Second)

		if !g2.loop.applied || !g2.loop.converged || g2.loop.routesRevokePending || g2.loop.routesDirty {
			t.Fatalf("converged demotion state = applied:%v converged:%v revokePending:%v dirty:%v",
				g2.loop.applied, g2.loop.converged, g2.loop.routesRevokePending, g2.loop.routesDirty)
		}
		tb = readRoutes(t, routes)
		if tb.Gateway || len(tb.Routes) != 0 || tb.Revision != g2.loop.desiredRevision {
			t.Fatalf("promoted demoted routes = %+v, want Gateway:false Routes:[] rev=%q", tb, g2.loop.desiredRevision)
		}
		if changed, err := proxy.Reload(); err != nil || !changed {
			t.Fatalf("proxy converged demotion reload = (%v, %v), want (true, nil)", changed, err)
		}
	})
}

// If a gateway proxy loads a revoking table with retained routes (<rev>-revoking-<hash1>),
// RoutesFile then disappears, and Infra Agent restarts against the exact same desired snapshot
// <rev> while Sidecar.ApplyDesired still fails, the replacement empty revoking table must carry
// a distinct revision (<rev>-revoking-<hash2>) so gateway.Proxy.Reload does not skip reloading
// it and leaves no stale routes served.
func TestGatewayReloadsEmptyRevokingTableAfterSameRevisionFileLoss(t *testing.T) {
	serveHost := func(t *testing.T, p *gateway.Proxy, host string) (int, string) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+host+"/", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	localApp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("local-app-ok"))
	}))
	t.Cleanup(localApp.Close)
	localPort := portOf(t, localApp.Listener.Addr().String())

	web1App := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("web1-ok"))
	}))
	t.Cleanup(web1App.Close)
	web1Port := portOf(t, web1App.Listener.Addr().String())

	f := newFakeConvex(t)
	routes := filepath.Join(t.TempDir(), "routes.json")
	g1 := newMeshNode(t, f, "gw")
	g1.loop.o.RoutesFile = routes

	app1, _ := provenPeer(f, "app-1")
	app2, _ := provenPeer(f, "app-2")

	// Step 1: Gateway has localapp + web1, then rev2 revokes localapp and adds failing web2.
	f.gateway(g1.credential, true)
	f.route("localapp", g1.credential, localPort, 0)
	f.route("web1", app1, 62001, web1Port)

	g1.heartbeat()
	g1.advance(0)
	g1.advance(3 * time.Second)

	proxy, err := gateway.New(gateway.Config{Zones: []string{"example.test"}, RoutesFile: routes, Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := proxy.Reload(); err != nil || !changed {
		t.Fatalf("proxy rev1 reload = (%v, %v), want (true, nil)", changed, err)
	}
	if code, body := serveHost(t, proxy, "localapp.example.test"); code != http.StatusOK || body != "local-app-ok" {
		t.Fatalf("rev1 localapp = (%d, %q), want (200, local-app-ok)", code, body)
	}
	if code, body := serveHost(t, proxy, "web1.example.test"); code != http.StatusOK || body != "web1-ok" {
		t.Fatalf("rev1 web1 = (%d, %q), want (200, web1-ok)", code, body)
	}

	f.unroute("localapp")
	f.route("web2", app2, 62002, 61235)
	g1.sidecar.SetFailLink("ingress.web2", true)
	g1.advance(10 * time.Second)

	rev2 := g1.loop.desiredRevision
	tb := readRoutes(t, routes)
	revokingWithWeb1 := tb.Revision
	if !tb.Gateway || len(tb.Routes) != 1 || upstreamOf(tb, "web1") != fmt.Sprintf("127.0.0.1:%d", web1Port) {
		t.Fatalf("rev2 revoking routes = %+v, want only web1", tb)
	}
	if !strings.HasPrefix(revokingWithWeb1, rev2+revokingRevisionSuffix+"-") {
		t.Fatalf("rev2 revoking revision = %q, want prefix %q", revokingWithWeb1, rev2+revokingRevisionSuffix+"-")
	}
	if changed, err := proxy.Reload(); err != nil || !changed {
		t.Fatalf("proxy rev2 revoking reload = (%v, %v), want (true, nil)", changed, err)
	}
	if code, body := serveHost(t, proxy, "web1.example.test"); code != http.StatusOK || body != "web1-ok" {
		t.Fatalf("rev2 revoking web1 = (%d, %q), want (200, web1-ok)", code, body)
	}
	if code, _ := serveHost(t, proxy, "localapp.example.test"); code != http.StatusNotFound {
		t.Fatalf("rev2 revoking localapp = %d, want 404", code)
	}

	// Step 2: Delete RoutesFile; proxy.Reload fails and keeps serving web1 from memory.
	if err := os.Remove(routes); err != nil {
		t.Fatal(err)
	}
	if changed, err := proxy.Reload(); changed || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("proxy reload after remove = (%v, %v), want (false, ErrNotExist)", changed, err)
	}
	if code, body := serveHost(t, proxy, "web1.example.test"); code != http.StatusOK || body != "web1-ok" {
		t.Fatalf("stale web1 after remove = (%d, %q), want (200, web1-ok)", code, body)
	}

	// Step 3: Restart Infra Agent against the exact same desired snapshot rev2 while
	// ApplyDesired still fails; RoutesFile gets an empty table with a distinct revision.
	g2 := newMeshNode(t, f, "gw")
	g2.loop.o.RoutesFile = routes
	g2.sidecar.SetFailLink("ingress.web2", true)
	g2.heartbeat()
	g2.advance(0)
	g2.advance(3 * time.Second)

	if g2.loop.desiredRevision != rev2 {
		t.Fatalf("restarted desiredRevision = %q, want exact same %q", g2.loop.desiredRevision, rev2)
	}
	tb = readRoutes(t, routes)
	revokingEmpty := tb.Revision
	if !tb.Gateway || len(tb.Routes) != 0 {
		t.Fatalf("restarted empty revoking routes = %+v, want Gateway:true Routes:[]", tb)
	}
	if !strings.HasPrefix(revokingEmpty, rev2+revokingRevisionSuffix+"-") {
		t.Fatalf("restarted revoking revision = %q, want prefix %q", revokingEmpty, rev2+revokingRevisionSuffix+"-")
	}
	if revokingEmpty == revokingWithWeb1 {
		t.Fatalf("empty revoking table reused retained-route revision %q; proxy would skip reload", revokingEmpty)
	}

	// Step 4: proxy.Reload must NOT skip the empty revoking table, and web1 must answer 404.
	if changed, err := proxy.Reload(); err != nil || !changed {
		t.Fatalf("proxy reload empty revoking table = (%v, %v), want (true, nil)", changed, err)
	}
	if code, _ := serveHost(t, proxy, "web1.example.test"); code != http.StatusNotFound {
		t.Fatalf("web1 after empty revoking reload = %d, want 404", code)
	}

	// Step 5: Clear ApplyDesired failure and verify full promotion to plain rev2.
	g2.sidecar.SetFailLink("ingress.web2", false)
	g2.advance(time.Second)

	tb = readRoutes(t, routes)
	if !tb.Gateway || len(tb.Routes) != 2 || upstreamOf(tb, "web1") != fmt.Sprintf("127.0.0.1:%d", web1Port) || upstreamOf(tb, "web2") != "127.0.0.1:61235" || upstreamOf(tb, "localapp") != "" {
		t.Fatalf("promoted routes = %+v, want web1 and web2", tb)
	}
	if tb.Revision != rev2 || isRevokingRevision(tb.Revision) {
		t.Fatalf("promoted revision = %q, want plain %q", tb.Revision, rev2)
	}
	if changed, err := proxy.Reload(); err != nil || !changed {
		t.Fatalf("proxy promoted reload = (%v, %v), want (true, nil)", changed, err)
	}
	if code, body := serveHost(t, proxy, "web1.example.test"); code != http.StatusOK || body != "web1-ok" {
		t.Fatalf("promoted web1 = (%d, %q), want (200, web1-ok)", code, body)
	}
	if code, _ := serveHost(t, proxy, "localapp.example.test"); code != http.StatusNotFound {
		t.Fatalf("promoted localapp = %d, want 404", code)
	}
}
