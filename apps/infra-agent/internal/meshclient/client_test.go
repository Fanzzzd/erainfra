package meshclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

const testID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func fakeClient(t *testing.T, handler func(map[string]any) any) *Client {
	t.Helper()
	c := New("local-test")
	c.Dial = func(context.Context, string) (net.Conn, error) {
		a, b := net.Pipe()
		go func() {
			defer func() { _ = b.Close() }()
			// Read the whole line, as the sidecar does. A json.Decoder may stop at the closing brace
			// and leave the newline unread, which blocks the client's write on a synchronous pipe.
			line, err := bufio.NewReader(b).ReadBytes('\n')
			var request map[string]any
			if err != nil || json.Unmarshal(line, &request) != nil {
				return
			}
			reply := map[string]any{"v": 1, "id": request["id"], "ok": true, "result": handler(request)}
			_ = json.NewEncoder(b).Encode(reply)
		}()
		return a, nil
	}
	return c
}
func testStatus() any {
	return map[string]any{"endpoint_id": testID, "addr": Peer{ID: testID, RelayURLs: []string{}, DirectAddrs: []string{"127.0.0.1:9999"}}, "exposures": []ExposureStatus{}, "links": []LinkStatus{}}
}
func TestActualV1ShapesAndDefaultDeny(t *testing.T) {
	var requests []map[string]any
	var mu sync.Mutex
	c := fakeClient(t, func(r map[string]any) any {
		mu.Lock()
		defer mu.Unlock()
		requests = append(requests, r)
		switch r["op"] {
		case "status":
			return testStatus()
		case "link":
			return map[string]string{"listen": "127.0.0.1:15432"}
		case "sign_challenge":
			return Signature{EndpointID: testID, Signature: "signature"}
		default:
			return map[string]bool{"changed": true}
		}
	})
	ctx := t.Context()
	s, err := c.Status(ctx)
	if err != nil || s.EndpointID != testID {
		t.Fatalf("status: %v %v", s, err)
	}
	if err := c.SetFleet(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.SetRelays(ctx, Relays{}); err != nil {
		t.Fatal(err)
	}
	if err := c.Expose(ctx, Exposure{Name: "db", Target: "127.0.0.1:5432"}); err != nil {
		t.Fatal(err)
	}
	if listen, err := c.Link(ctx, Link{Name: "db", Peer: testID, Service: "db", Listen: "15432"}); err != nil || listen != "127.0.0.1:15432" {
		t.Fatalf("link: %s %v", listen, err)
	}
	if err := c.Unlink(ctx, "db"); err != nil {
		t.Fatal(err)
	}
	if err := c.Unexpose(ctx, "db"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SignChallenge(ctx, "erainfra/node-endpoint/v1\n{\"nonce\":\"x\"}"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SignChallenge(ctx, "arbitrary signing"); err == nil {
		t.Fatal("arbitrary signing must fail")
	}
	if _, ok := requests[1]["peers"].([]any); !ok {
		t.Fatal("nil peers must encode as []")
	}
	if _, ok := requests[2]["relays"].([]any); !ok {
		t.Fatal("nil relays must encode as []")
	}
	if a, ok := requests[3]["allowed_peers"].([]any); !ok || len(a) != 0 {
		t.Fatal("missing grants must be explicit empty []")
	}
	if len(requests) != 8 {
		t.Fatalf("unexpected requests: %d", len(requests))
	}
	for _, r := range requests {
		if r["v"] != float64(1) || r["id"] == nil {
			t.Fatal("unversioned request")
		}
	}
}
func TestDeadlineAndCancellationCloseTheConnection(t *testing.T) {
	c := New("stalled")
	c.Dial = func(context.Context, string) (net.Conn, error) {
		a, b := net.Pipe()
		go func() {
			defer func() { _ = b.Close() }()
			_, _ = bufio.NewReader(b).ReadBytes('\n')
			var one [1]byte
			_, _ = b.Read(one[:])
		}()
		return a, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.Status(ctx); err == nil {
		t.Fatal("stalled request succeeded")
	}
	if time.Since(start) > time.Second {
		t.Fatal("caller deadline was ignored")
	}
}
func TestResponseBoundsVersionAndTokenRedaction(t *testing.T) {
	for _, kind := range []string{"oversize", "version", "id", "secret"} {
		t.Run(kind, func(t *testing.T) {
			c := New("bad")
			c.Dial = func(context.Context, string) (net.Conn, error) {
				a, b := net.Pipe()
				go func() {
					defer func() { _ = b.Close() }()
					var r map[string]any
					line, _ := bufio.NewReader(b).ReadBytes('\n')
					_ = json.Unmarshal(line, &r)
					switch kind {
					case "oversize":
						_, _ = b.Write(bytes.Repeat([]byte("x"), MaxMessage+1))
					case "version":
						_ = json.NewEncoder(b).Encode(map[string]any{"v": 2, "id": r["id"], "ok": true})
					case "id":
						_ = json.NewEncoder(b).Encode(map[string]any{"v": 1, "id": 999, "ok": true})
					case "secret":
						_ = json.NewEncoder(b).Encode(map[string]any{"v": 1, "id": r["id"], "ok": false, "error": map[string]string{"code": "bad_request", "message": "relay-token-do-not-log"}})
					}
				}()
				return a, nil
			}
			_, err := c.Status(t.Context())
			if err == nil {
				t.Fatal("invalid response succeeded")
			}
			if strings.Contains(err.Error(), "relay-token-do-not-log") {
				t.Fatal("token leaked")
			}
		})
	}
}
func TestReconcileRevokesBeforeOpeningNewListeners(t *testing.T) {
	var ops []string
	c := fakeClient(t, func(r map[string]any) any {
		op := r["op"].(string)
		ops = append(ops, op)
		if op == "status" {
			return map[string]any{"endpoint_id": testID, "addr": Peer{ID: testID}, "exposures": []Exposure{{Name: "old"}}, "links": []Link{{Name: "old"}}}
		}
		return map[string]any{}
	})
	r := Reconciler{Client: c}
	d := Desired{V: 1, Exposures: []Exposure{{Name: "db", Target: "127.0.0.1:5432"}}, Links: []Link{{Name: "db", Peer: testID, Service: "db", Listen: "15432"}}}
	if _, err := r.Apply(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	want := "status unexpose unlink set_relays set_fleet expose link status"
	if strings.Join(ops, " ") != want {
		t.Fatalf("order: %v", ops)
	}
	ops = nil
	d.Exposures[0].Target = "192.168.1.10:5432"
	if _, err := r.Apply(t.Context(), d); err == nil {
		t.Fatal("nonloopback accepted")
	}
	if len(ops) != 0 {
		t.Fatal("invalid desired state partially changed the daemon")
	}
}
func TestOutputIsBoundedEvenForAChattyChild(t *testing.T) {
	b := &boundedOutput{}
	p := bytes.Repeat([]byte("x"), 1024*1024)
	n, err := b.Write(p)
	if err != nil || n != len(p) || len(b.data) != 64*1024 || b.total != uint64(len(p)) {
		t.Fatal("unbounded or blocking child output")
	}
}
func TestDesiredBounds(t *testing.T) {
	if (Desired{V: 1, Fleet: make([]Peer, 4097)}).Validate() == nil {
		t.Fatal("unbounded fleet")
	}
	if (Desired{V: 2}).Validate() == nil {
		t.Fatal("unknown version")
	}
	if fmt.Sprint(ErrUnsupported) == "" {
		t.Fatal("missing mixed-version error")
	}
}

func TestClientReusesPersistentConnAndRedialsOnEOF(t *testing.T) {
	var dials int
	var closeNext bool
	var mu sync.Mutex
	c := New("persistent-test")
	t.Cleanup(func() { _ = c.Close() })
	c.Dial = func(context.Context, string) (net.Conn, error) {
		mu.Lock()
		dials++
		mu.Unlock()
		a, b := net.Pipe()
		go func() {
			defer func() { _ = b.Close() }()
			br := bufio.NewReader(b)
			enc := json.NewEncoder(b)
			for {
				line, err := br.ReadBytes('\n')
				if err != nil {
					return
				}
				var req map[string]any
				if json.Unmarshal(line, &req) != nil {
					return
				}
				if enc.Encode(map[string]any{"v": 1, "id": req["id"], "ok": true, "result": testStatus()}) != nil {
					return
				}
				mu.Lock()
				drop := closeNext
				closeNext = false
				mu.Unlock()
				if drop {
					return
				}
			}
		}()
		return a, nil
	}

	ctx := t.Context()
	for range 5 {
		if _, err := c.Status(ctx); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	if dials != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 dial across 5 persistent calls, got %d", dials)
	}
	closeNext = true
	mu.Unlock()

	// Next call succeeds on the existing conn, which the server then closes.
	if _, err := c.Status(ctx); err != nil {
		t.Fatal(err)
	}
	// Following call detects the closed idle conn and redials cleanly.
	if _, err := c.Status(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotDials := dials
	mu.Unlock()
	if gotDials != 2 {
		t.Fatalf("expected 2 dials after idle EOF redial, got %d", gotDials)
	}
}

func TestClientDrainsMultipleStalePooledConnsAndGuardsBufferedBytes(t *testing.T) {
	var mu sync.Mutex
	var dials int
	var serverConns []net.Conn
	sendTrailing := false
	release := make(chan struct{})
	started := make(chan struct{}, 3)

	c := New("multi-stale-test")
	t.Cleanup(func() { _ = c.Close() })
	c.Dial = func(context.Context, string) (net.Conn, error) {
		a, b := net.Pipe()
		mu.Lock()
		dials++
		d := dials
		trailing := sendTrailing
		serverConns = append(serverConns, b)
		mu.Unlock()
		go func() {
			defer func() { _ = b.Close() }()
			br := bufio.NewReader(b)
			for {
				line, err := br.ReadBytes('\n')
				if err != nil {
					return
				}
				if d <= 3 {
					started <- struct{}{}
					<-release
				}
				var req map[string]any
				if json.Unmarshal(line, &req) != nil {
					return
				}
				resp, _ := json.Marshal(map[string]any{"v": 1, "id": req["id"], "ok": true, "result": testStatus()})
				resp = append(resp, '\n')
				if trailing {
					resp = append(resp, []byte("trailing-garbage\n")...)
				}
				if _, err := b.Write(resp); err != nil {
					return
				}
			}
		}()
		return a, nil
	}

	// Run 3 concurrent calls so 3 idle conns land in c.idle.
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.Status(t.Context())
			errs <- err
		}()
	}
	for range 3 {
		<-started
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Status: %v", err)
		}
	}

	// Close all 3 server-side conns (simulating a sidecar restart with 3 stale idle conns).
	mu.Lock()
	for _, sc := range serverConns {
		_ = sc.Close()
	}
	mu.Unlock()

	// Next call must drain stale idle conns and succeed on a single fresh dial.
	if _, err := c.Status(t.Context()); err != nil {
		t.Fatalf("Status after 3 stale idle conns: %v", err)
	}
	mu.Lock()
	if dials != 4 {
		mu.Unlock()
		t.Fatalf("dials after draining 3 stale conns = %d, want 4", dials)
	}
	// Now verify a response with trailing buffered bytes is not returned to the pool.
	sendTrailing = true
	for _, sc := range serverConns {
		_ = sc.Close()
	}
	mu.Unlock()

	if _, err := c.Status(t.Context()); err != nil {
		t.Fatalf("Status with trailing bytes: %v", err)
	}
	mu.Lock()
	sendTrailing = false
	dialsAfterTrailing := dials
	mu.Unlock()

	// Because pc.br.Buffered() > 0, that conn was closed instead of pooled; next call must redial cleanly.
	if _, err := c.Status(t.Context()); err != nil {
		t.Fatalf("Status after trailing-bytes conn discarded: %v", err)
	}
	mu.Lock()
	if dials != dialsAfterTrailing+1 {
		mu.Unlock()
		t.Fatalf("dials = %d, want %d (buffered-bytes conn must not be pooled)", dials, dialsAfterTrailing+1)
	}
	mu.Unlock()
}

func TestReconcileSkipsUnchangedExposuresAndLinks(t *testing.T) {
	var ops []string
	var maxConn uint32 = 256
	c := fakeClient(t, func(r map[string]any) any {
		op := r["op"].(string)
		ops = append(ops, op)
		switch op {
		case "status":
			return map[string]any{
				"endpoint_id": testID,
				"addr":        Peer{ID: testID},
				"exposures": []ExposureStatus{
					{Exposure: Exposure{Name: "db", Target: "127.0.0.1:5432", AllowedPeers: []string{testID}, MaxConnections: &maxConn}},
					{Exposure: Exposure{Name: "cache", Target: "127.0.0.1:6379", AllowedPeers: []string{}, MaxConnections: &maxConn}},
				},
				"links": []LinkStatus{
					{Link: Link{Name: "api-db", Peer: testID, Service: "db", Listen: "127.0.0.1:15432", MaxConnections: &maxConn}, Bound: "127.0.0.1:15432"},
				},
			}
		case "set_relays":
			return map[string]bool{"changed": false}
		default:
			return map[string]bool{"changed": true}
		}
	})
	r := Reconciler{Client: c}
	d := Desired{
		V: 1,
		Exposures: []Exposure{
			{Name: "db", Target: "127.0.0.1:5432", AllowedPeers: []string{testID}},
			{Name: "cache", Target: "127.0.0.1:6379"},
		},
		Links: []Link{
			{Name: "api-db", Peer: testID, Service: "db", Listen: "127.0.0.1:15432"},
		},
	}
	if _, err := r.Apply(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	want := "status set_relays set_fleet"
	if strings.Join(ops, " ") != want {
		t.Fatalf("no-op reconcile ops = %v, want %q", ops, want)
	}
}

func BenchmarkClientSetFleet(b *testing.B) {
	c := New("bench")
	b.Cleanup(func() { _ = c.Close() })
	c.Dial = func(context.Context, string) (net.Conn, error) {
		a, srv := net.Pipe()
		go func() {
			defer func() { _ = srv.Close() }()
			br := bufio.NewReader(srv)
			for {
				line, err := br.ReadBytes('\n')
				if err != nil {
					return
				}
				var req struct {
					ID uint64 `json:"id"`
				}
				if json.Unmarshal(line, &req) != nil {
					return
				}
				_, _ = fmt.Fprintf(srv, `{"v":1,"id":%d,"ok":true,"result":{"changed":false}}`+"\n", req.ID)
			}
		}()
		return a, nil
	}
	peers := make([]Peer, 100)
	for i := range peers {
		peers[i] = Peer{
			ID:          fmt.Sprintf("%064x", i+1),
			RelayURLs:   []string{"https://relay.example.com/"},
			DirectAddrs: []string{"203.0.113.1:41641", "10.0.0.2:41641"},
		}
	}
	ctx := b.Context()
	// Warm the persistent connection.
	if err := c.SetFleet(ctx, peers); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := c.SetFleet(ctx, peers); err != nil {
			b.Fatal(err)
		}
	}
}
