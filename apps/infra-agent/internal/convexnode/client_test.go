package convexnode

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeExecutor struct {
	calls int
	wait  bool
}

func (f *fakeExecutor) Execute(ctx context.Context, _ Payload) string {
	f.calls++
	if f.wait {
		<-ctx.Done()
		return "unknown"
	}
	return "success"
}

type fakeAPI struct {
	mu                          sync.Mutex
	result                      string
	reportFail, renewFail, huge bool
	claims                      int
	refusedFirst                bool
	// kind is the one queued command's kind; empty is an operate command.
	kind string
	// spec is the spec text the last result carried.
	spec string
	// output and truncated are what the last logs result carried.
	output    string
	truncated any
	// statusOf answers commands/status. Nil answers every command but cmd-1 as a terminal
	// success; cmd-1 is pending until its result arrives. noStatus answers 404, as a control
	// plane older than the endpoint does.
	statusOf    map[string]string
	noStatus    bool
	statusAsked [][]string
	// heartbeats is every heartbeat body received. legacyHeartbeat refuses any field but
	// version, as a control plane older than the command health fields does.
	heartbeats      []map[string]any
	legacyHeartbeat bool
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer erainfra_node_") {
		w.WriteHeader(401)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	send := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch r.URL.Path {
	case "/api/v1/nodes/heartbeat":
		var b map[string]any
		if json.NewDecoder(r.Body).Decode(&b) != nil {
			w.WriteHeader(400)
			return
		}
		f.heartbeats = append(f.heartbeats, b)
		if f.legacyHeartbeat && len(b) != 1 {
			w.WriteHeader(400)
			send(map[string]string{"error": "unknown_field"})
			return
		}
		send(map[string]string{"nodeId": "node-a"})
	case "/api/v1/nodes/commands/status":
		if f.noStatus {
			w.WriteHeader(404)
			return
		}
		var b struct {
			IDs []string `json:"commandIds"`
		}
		if json.NewDecoder(r.Body).Decode(&b) != nil || len(b.IDs) > sweepBatch {
			w.WriteHeader(400)
			return
		}
		f.statusAsked = append(f.statusAsked, b.IDs)
		out := []map[string]string{}
		for _, id := range b.IDs {
			status, ok := f.statusOf[id]
			switch {
			case f.statusOf != nil && !ok:
				status = "missing"
			case f.statusOf == nil && id == "cmd-1" && f.result == "":
				status = "pending"
			case f.statusOf == nil && id == "cmd-1":
				status = f.result
			case f.statusOf == nil:
				status = "success"
			}
			out = append(out, map[string]string{"id": id, "status": status})
		}
		send(map[string]any{"commands": out})
	case "/api/v1/nodes/state":
		if f.huge {
			send(strings.Repeat("x", maxWireBytes+1))
			return
		}
		send(map[string]any{"revision": "rev1", "unchanged": false, "desired": map[string]any{"v": 1, "exposures": []any{}}})
	case "/api/v1/nodes/commands":
		if f.huge {
			send(strings.Repeat("x", maxWireBytes+1))
			return
		}
		if f.result != "" {
			send(map[string]any{"cursor": nil, "commands": []any{}})
			return
		}
		kind := f.kind
		if kind == "" {
			kind = "operate"
		}
		commands := []any{map[string]string{"id": "cmd-1", "idempotencyKey": "restart-1", "kind": kind}}
		if f.refusedFirst {
			commands = append([]any{map[string]string{"id": "stale-app", "idempotencyKey": "stale-1", "kind": "deploy"}}, commands...)
		}
		send(map[string]any{"cursor": nil, "commands": commands})
	case "/api/v1/nodes/commands/claim":
		var claim struct {
			ID string `json:"commandId"`
		}
		if json.NewDecoder(r.Body).Decode(&claim) != nil {
			w.WriteHeader(400)
			return
		}
		if claim.ID == "stale-app" {
			w.WriteHeader(409)
			return
		}
		f.claims++
		send(map[string]any{"epoch": f.claims, "leaseUntil": time.Now().Add(time.Minute).UnixMilli()})
	case "/api/v1/nodes/commands/payload":
		if f.kind == "build" || f.kind == "spec" {
			send(map[string]any{"kind": f.kind, "app": "shop", "service": "web", "dir": "", "image": "127.0.0.1:5000/shop-web:abc",
				"source": map[string]any{"kind": "upload", "url": "https://deployment.convex.cloud/api/storage/abc"}})
			return
		}
		if f.kind == "logs" {
			send(map[string]any{"kind": "logs", "operation": map[string]any{"name": "container.logs", "args": map[string]string{"name": "shop-web", "lines": "50"}}})
			return
		}
		send(map[string]any{"kind": "operate", "operation": map[string]any{"name": "systemctl.restart", "args": map[string]string{"unit": "portless-agent"}}})
	case "/api/v1/nodes/commands/renew":
		if f.renewFail {
			w.WriteHeader(409)
			return
		}
		send(nil)
	case "/api/v1/nodes/commands/result":
		if f.reportFail {
			w.WriteHeader(503)
			return
		}
		var b map[string]any
		if json.NewDecoder(r.Body).Decode(&b) != nil {
			w.WriteHeader(400)
			return
		}
		f.result, _ = b["outcome"].(string)
		f.spec, _ = b["spec"].(string)
		f.output, _ = b["output"].(string)
		f.truncated = b["truncated"]
		logs := f.kind == "logs" && len(b) == 6 && b["output"] != nil && b["truncated"] != nil
		if len(b) != 4 && (len(b) != 5 || f.spec == "") && !logs {
			w.WriteHeader(400)
			return
		}
		send(nil)
	default:
		w.WriteHeader(404)
	}
}
func clientFor(t *testing.T, api *fakeAPI, dir string, exec *fakeExecutor) (*Client, string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(api.serve))
	t.Cleanup(server.Close)
	c, err := New(Config{URL: server.URL, Credential: "erainfra_node_" + strings.Repeat("a", 64), StateDir: dir, AllowHTTPForTests: true}, exec)
	if err != nil {
		t.Fatal(err)
	}
	return c, server.URL
}
func TestResultReplayAfterNetworkFailureAndAgentRestart(t *testing.T) {
	ctx := context.Background()
	api := &fakeAPI{reportFail: true}
	exec := &fakeExecutor{}
	dir := privateDir(t)
	c, url := clientFor(t, api, dir, exec)
	if _, err := c.Step(ctx); err == nil {
		t.Fatal("expected report failure")
	}
	if exec.calls != 1 {
		t.Fatal(exec.calls)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	api.reportFail = false
	api.mu.Unlock()
	next, err := New(Config{URL: url, Credential: c.cfg.Credential, StateDir: dir, AllowHTTPForTests: true}, exec)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()
	if _, err = next.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if exec.calls != 1 {
		t.Fatal("restarted an already completed external effect")
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.result != "success" {
		t.Fatal(api.result)
	}
	data, err := os.ReadFile(filepath.Join(dir, "execution.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "operation") || strings.Contains(string(data), "portless-agent") {
		t.Fatal("payload leaked into journal")
	}
}
func TestInterruptedAcceptanceBecomesUnknownWithoutReexecution(t *testing.T) {
	dir := privateDir(t)
	j, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = j.append("node-a:restart-1", "cmd-1", "accepted"); err != nil {
		t.Fatal(err)
	}
	if err = j.Close(); err != nil {
		t.Fatal(err)
	}
	api := &fakeAPI{}
	exec := &fakeExecutor{}
	c, _ := clientFor(t, api, dir, exec)
	defer func() { _ = c.Close() }()
	if _, err = c.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exec.calls != 0 {
		t.Fatal("interrupted non-idempotent operation was executed again")
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.result != "unknown" {
		t.Fatal(api.result)
	}
}

// The journal admits one process, and a record damaged before the end fails closed. (A torn last
// record is recovered: journal_recovery_test.go.)
func TestJournalExclusiveLockAndCorruptRecordFailClosed(t *testing.T) {
	dir := privateDir(t)
	j, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if other, err := OpenJournal(dir); err == nil {
		_ = other.Close()
		t.Fatal("two processes admitted")
	}
	if err = j.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "execution.jsonl"), []byte(`{"key":"interrupted"`+"\n"+`{"key":"node-a:x","id":"x","outcome":"success"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if j, err = OpenJournal(dir); err == nil {
		_ = j.Close()
		t.Fatal("corrupt journal accepted")
	}
}
func TestExecutionCancelsWhenClaimCannotRenew(t *testing.T) {
	api := &fakeAPI{renewFail: true}
	exec := &fakeExecutor{wait: true}
	c, _ := clientFor(t, api, privateDir(t), exec)
	defer func() { _ = c.Close() }()
	c.RenewInterval = time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := c.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if exec.calls != 1 {
		t.Fatal(exec.calls)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.result != "unknown" {
		t.Fatal(api.result)
	}
}
func TestResponseBufferBound(t *testing.T) {
	api := &fakeAPI{huge: true}
	exec := &fakeExecutor{}
	c, _ := clientFor(t, api, privateDir(t), exec)
	defer func() { _ = c.Close() }()
	if _, err := c.Step(context.Background()); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatal(err)
	}
	if exec.calls != 0 {
		t.Fatal("executed from oversized response")
	}
}
func TestRefusedStaleCommandDoesNotStarveOtherApps(t *testing.T) {
	api := &fakeAPI{refusedFirst: true}
	exec := &fakeExecutor{}
	c, _ := clientFor(t, api, privateDir(t), exec)
	defer func() { _ = c.Close() }()
	if _, err := c.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exec.calls != 1 {
		t.Fatal("stale App blocked the rest of the queue")
	}
}
func TestFullJournalRefusesExecution(t *testing.T) {
	api := &fakeAPI{}
	exec := &fakeExecutor{}
	c, _ := clientFor(t, api, privateDir(t), exec)
	defer func() { _ = c.Close() }()
	c.journal.bytes = maxJournalBytes
	if _, err := c.Step(context.Background()); err == nil {
		t.Fatal("full journal accepted work")
	}
	if exec.calls != 0 {
		t.Fatal("executed without durable acceptance")
	}
}

func TestPollingBounds(t *testing.T) {
	delay := time.Duration(0)
	for i := 0; i < 20; i++ {
		delay = idleDelay(delay, false)
	}
	if delay != 5*time.Second || idleDelay(delay, true) != 0 {
		t.Fatalf("delay=%v busy=%v", delay, idleDelay(delay, true))
	}
	_, err := New(Config{URL: "http://127.0.0.1:1", Credential: "erainfra_node_" + strings.Repeat("a", 64), StateDir: privateDir(t)}, &fakeExecutor{})
	if err == nil {
		t.Fatal("cleartext allowed in production")
	}
}

type concurrentTestExecutor struct {
	mu             sync.Mutex
	buildStarted   chan struct{}
	releaseBuild   chan struct{}
	logsDone       chan struct{}
	appBDeployDone chan struct{}
	appCActive     int
	appCMaxActive  int
	appCDone       chan struct{}
	appCCount      int
}

func (e *concurrentTestExecutor) ReadLogs(_ context.Context, _ Payload) ([]byte, bool, error) {
	close(e.logsDone)
	return []byte("ok\n"), false, nil
}

func (e *concurrentTestExecutor) Execute(ctx context.Context, p Payload) string {
	switch {
	case p.Kind == "build" && p.App == "app-a":
		close(e.buildStarted)
		select {
		case <-e.releaseBuild:
			return "success"
		case <-ctx.Done():
			return "unknown"
		}
	case p.Kind == "deploy" && p.App == "app-b":
		close(e.appBDeployDone)
		return "success"
	case p.Kind == "deploy" && p.App == "app-c":
		e.mu.Lock()
		e.appCActive++
		if e.appCActive > e.appCMaxActive {
			e.appCMaxActive = e.appCActive
		}
		e.mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		e.mu.Lock()
		e.appCActive--
		e.appCCount++
		if e.appCCount == 2 {
			close(e.appCDone)
		}
		e.mu.Unlock()
		return "success"
	default:
		return "success"
	}
}

func TestIndependentHeartbeatAndConcurrencyWithPerAppSerialization(t *testing.T) {
	var mu sync.Mutex
	heartbeats := 0
	claimed := map[string]bool{}
	completed := map[string]string{}
	queue := []map[string]string{
		{"id": "cmd-build-a", "idempotencyKey": "k-build-a", "kind": "build"},
	}
	payloads := map[string]map[string]any{
		"cmd-build-a": {"kind": "build", "app": "app-a", "service": "web", "image": "127.0.0.1:5000/a:1", "source": map[string]any{"kind": "upload", "url": "https://x.test/a"}},
		"cmd-logs":    {"kind": "logs", "operation": map[string]any{"name": "container.logs", "args": map[string]string{"name": "app-a-web", "lines": "10"}}},
		"cmd-dep-b":   {"kind": "deploy", "app": "app-b", "services": []any{map[string]any{"name": "web", "image": "127.0.0.1:5000/b:1"}}},
		"cmd-dep-c1":  {"kind": "deploy", "app": "app-c", "services": []any{map[string]any{"name": "web", "image": "127.0.0.1:5000/c:1"}}},
		"cmd-dep-c2":  {"kind": "deploy", "app": "app-c", "services": []any{map[string]any{"name": "web", "image": "127.0.0.1:5000/c:2"}}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		send := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		switch r.URL.Path {
		case "/api/v1/nodes/heartbeat":
			heartbeats++
			send(map[string]string{"nodeId": "node-a"})
		case "/api/v1/nodes/commands":
			var out []map[string]string
			for _, cmd := range queue {
				if completed[cmd["id"]] == "" {
					out = append(out, cmd)
				}
			}
			send(map[string]any{"cursor": nil, "commands": out})
		case "/api/v1/nodes/commands/claim":
			var req struct {
				ID string `json:"commandId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if claimed[req.ID] {
				w.WriteHeader(409)
				return
			}
			claimed[req.ID] = true
			send(map[string]any{"epoch": 1, "leaseUntil": time.Now().Add(time.Minute).UnixMilli()})
		case "/api/v1/nodes/commands/payload":
			var req struct {
				ID string `json:"commandId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			send(payloads[req.ID])
		case "/api/v1/nodes/commands/renew":
			send(nil)
		case "/api/v1/nodes/commands/result":
			var req struct {
				ID      string `json:"commandId"`
				Outcome string `json:"outcome"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			completed[req.ID] = req.Outcome
			send(nil)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)

	exec := &concurrentTestExecutor{
		buildStarted:   make(chan struct{}),
		releaseBuild:   make(chan struct{}),
		logsDone:       make(chan struct{}),
		appBDeployDone: make(chan struct{}),
		appCDone:       make(chan struct{}),
	}
	c, err := New(Config{URL: server.URL, Credential: "erainfra_node_" + strings.Repeat("a", 64), StateDir: privateDir(t), AllowHTTPForTests: true}, exec)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	c.HeartbeatInterval = 25 * time.Millisecond

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	// Wait until the slow build on app-a is actively running.
	select {
	case <-exec.buildStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("build never started")
	}

	// Enqueue logs, deploy(app-b), and two deploys for app-c while app-a build is still blocked.
	mu.Lock()
	hbBefore := heartbeats
	queue = append(queue,
		map[string]string{"id": "cmd-logs", "idempotencyKey": "k-logs", "kind": "logs"},
		map[string]string{"id": "cmd-dep-b", "idempotencyKey": "k-dep-b", "kind": "deploy"},
		map[string]string{"id": "cmd-dep-c1", "idempotencyKey": "k-dep-c1", "kind": "deploy"},
		map[string]string{"id": "cmd-dep-c2", "idempotencyKey": "k-dep-c2", "kind": "deploy"},
	)
	mu.Unlock()

	// All of logs, app-b deploy, and both serialized app-c deploys must finish while app-a build is still blocked.
	for name, ch := range map[string]chan struct{}{
		"logs":  exec.logsDone,
		"app-b": exec.appBDeployDone,
		"app-c": exec.appCDone,
	} {
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s starved behind slow build", name)
		}
	}

	// Independent heartbeats must have kept firing while the build was blocked.
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		hb := heartbeats
		mu.Unlock()
		if hb >= hbBefore+2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("heartbeats starved during slow build: before=%d after=%d", hbBefore, hb)
		}
		time.Sleep(15 * time.Millisecond)
	}

	exec.mu.Lock()
	maxC := exec.appCMaxActive
	exec.mu.Unlock()
	if maxC != 1 {
		t.Fatalf("same-App mutating commands overlapped: max concurrent = %d, want 1", maxC)
	}

	close(exec.releaseBuild)
	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: %v", err)
	}
}

type lockRenewExecutor struct {
	mu           sync.Mutex
	executed     map[string]int
	blockByApp   map[string]chan struct{}
	startedByApp map[string]chan struct{}
}

func (e *lockRenewExecutor) Execute(_ context.Context, p Payload) string {
	e.mu.Lock()
	e.executed[p.App]++
	started := e.startedByApp[p.App]
	release := e.blockByApp[p.App]
	delete(e.startedByApp, p.App)
	delete(e.blockByApp, p.App)
	e.mu.Unlock()
	if started != nil {
		close(started)
	}
	if release != nil {
		<-release
	}
	return outcomeSuccess
}

func TestAcquireLockRenewsClaimAndAbortsOnRenewalRefusal(t *testing.T) {
	var mu sync.Mutex
	var pending []map[string]string
	renews := map[string]int{}
	results := map[string]string{}
	refuseRenewFor := "cmd-y2"
	refusedY2 := make(chan struct{})
	var refusedOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/nodes/heartbeat":
			_ = json.NewEncoder(w).Encode(map[string]any{"nodeId": "node-a"})
		case "/api/v1/nodes/commands":
			mu.Lock()
			cmds := pending
			pending = nil
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"commands": cmds})
		case "/api/v1/nodes/commands/claim":
			_ = json.NewEncoder(w).Encode(map[string]any{"epoch": 1, "leaseUntil": time.Now().Add(time.Minute).UnixMilli()})
		case "/api/v1/nodes/commands/payload":
			var req struct {
				CommandID string `json:"commandId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			app := "app-x"
			if strings.HasPrefix(req.CommandID, "cmd-y") {
				app = "app-y"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "deploy", "app": app})
		case "/api/v1/nodes/commands/renew":
			var req struct {
				CommandID string `json:"commandId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			renews[req.CommandID]++
			mu.Unlock()
			if req.CommandID == refuseRenewFor {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "lease_lost"})
				refusedOnce.Do(func() { close(refusedY2) })
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/api/v1/nodes/commands/result":
			var req struct {
				CommandID string `json:"commandId"`
				Outcome   string `json:"outcome"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			results[req.CommandID] = req.Outcome
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	startedX := make(chan struct{})
	releaseX := make(chan struct{})
	startedY := make(chan struct{})
	releaseY := make(chan struct{})
	exec := &lockRenewExecutor{
		executed:     map[string]int{},
		startedByApp: map[string]chan struct{}{"app-x": startedX, "app-y": startedY},
		blockByApp:   map[string]chan struct{}{"app-x": releaseX, "app-y": releaseY},
	}

	c, err := New(Config{
		URL:               srv.URL,
		Credential:        "erainfra_node_" + strings.Repeat("a", 64),
		StateDir:          privateDir(t),
		Version:           "test",
		AllowHTTPForTests: true,
	}, exec)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	c.RenewInterval = 15 * time.Millisecond
	c.HeartbeatInterval = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	// Part 1: start cmd-x1 first so it deterministically holds app-x's lock, then enqueue cmd-x2
	// and verify cmd-x2 keeps renewing its claim while waiting on the lock.
	mu.Lock()
	pending = []map[string]string{
		{"id": "cmd-x1", "idempotencyKey": "k-x1", "kind": "deploy"},
	}
	mu.Unlock()
	select {
	case <-startedX:
	case <-time.After(3 * time.Second):
		t.Fatal("cmd-x1 never started")
	}
	mu.Lock()
	pending = []map[string]string{
		{"id": "cmd-x2", "idempotencyKey": "k-x2", "kind": "deploy"},
	}
	mu.Unlock()
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := renews["cmd-x2"]
		mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("queued cmd-x2 stopped renewing while waiting on app lock: renews=%d", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(releaseX)
	deadline = time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		r1, r2 := results["cmd-x1"], results["cmd-x2"]
		mu.Unlock()
		if r1 == outcomeSuccess && r2 == outcomeSuccess {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("app-x commands did not complete: r1=%q r2=%q", r1, r2)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Part 2: start cmd-y1 first so it deterministically holds app-y's lock, then enqueue cmd-y2
	// which gets a 409 renewal refusal while waiting and must abort without journaling "accepted".
	mu.Lock()
	pending = []map[string]string{
		{"id": "cmd-y1", "idempotencyKey": "k-y1", "kind": "deploy"},
	}
	mu.Unlock()
	select {
	case <-startedY:
	case <-time.After(3 * time.Second):
		t.Fatal("cmd-y1 never started")
	}
	mu.Lock()
	pending = []map[string]string{
		{"id": "cmd-y2", "idempotencyKey": "k-y2", "kind": "deploy"},
	}
	mu.Unlock()
	select {
	case <-refusedY2:
	case <-time.After(3 * time.Second):
		t.Fatal("cmd-y2 never attempted renewal while waiting on lock")
	}
	// Give cmd-y2 time to observe the 409 and exit before releasing cmd-y1.
	time.Sleep(50 * time.Millisecond)
	close(releaseY)
	deadline = time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		r1 := results["cmd-y1"]
		mu.Unlock()
		if r1 == outcomeSuccess {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cmd-y1 did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: %v", err)
	}

	exec.mu.Lock()
	yExecs := exec.executed["app-y"]
	exec.mu.Unlock()
	if yExecs != 1 {
		t.Fatalf("app-y executed %d times, want 1 (cmd-y2 must not run after renewal refusal)", yExecs)
	}
	if outcome, exists, err := c.journal.lookup("node-a:k-y2", "cmd-y2"); err != nil || exists {
		t.Fatalf("cmd-y2 journaled despite renewal refusal: outcome=%q exists=%v err=%v", outcome, exists, err)
	}
}

func TestRunWorkerErrorPersistsBlockedAcrossEmptyPolls(t *testing.T) {
	var mu sync.Mutex
	var pending []map[string]string
	var failPayload bool
	emptyPolls := 0
	var heartbeats []map[string]any
	var logs []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/nodes/heartbeat":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			heartbeats = append(heartbeats, body)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"nodeId": "node-a"})
		case "/api/v1/nodes/commands":
			mu.Lock()
			cmds := pending
			pending = nil
			if len(cmds) == 0 {
				emptyPolls++
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"commands": cmds})
		case "/api/v1/nodes/commands/claim":
			_ = json.NewEncoder(w).Encode(map[string]any{"epoch": 1, "leaseUntil": time.Now().Add(time.Minute).UnixMilli()})
		case "/api/v1/nodes/commands/payload":
			mu.Lock()
			fail := failPayload
			mu.Unlock()
			if fail {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "internal"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "deploy", "app": "app-ok"})
		case "/api/v1/nodes/commands/result":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := New(Config{
		URL:               srv.URL,
		Credential:        "erainfra_node_" + strings.Repeat("a", 64),
		StateDir:          privateDir(t),
		Version:           "test",
		AllowHTTPForTests: true,
	}, &fakeExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	c.HeartbeatInterval = 30 * time.Millisecond
	c.Logf = func(format string, args ...any) {
		mu.Lock()
		logs = append(logs, format)
		mu.Unlock()
	}

	mu.Lock()
	failPayload = true
	pending = []map[string]string{{"id": "cmd-fail", "idempotencyKey": "k-fail", "kind": "deploy"}}
	mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	// Wait until several empty polls have completed AFTER the worker failed, and confirm the
	// latest heartbeat still reports commandsBlocked == "command_api".
	deadline := time.Now().Add(4 * time.Second)
	seenBlockedAfterEmptyPolls := false
	for !time.Now().After(deadline) {
		mu.Lock()
		ep := emptyPolls
		var lastHB map[string]any
		if len(heartbeats) > 0 {
			lastHB = heartbeats[len(heartbeats)-1]
		}
		mu.Unlock()
		if ep >= 3 && lastHB != nil && lastHB["commandsBlocked"] == blockedCommandAPI {
			seenBlockedAfterEmptyPolls = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !seenBlockedAfterEmptyPolls {
		mu.Lock()
		t.Fatalf("worker blocked state was cleared by empty polls: emptyPolls=%d heartbeats=%v", emptyPolls, heartbeats)
	}

	// Empty polls must not have falsely logged command polling recovery while the worker was blocked.
	mu.Lock()
	for _, line := range logs {
		if strings.Contains(line, "recovered") {
			mu.Unlock()
			t.Fatalf("empty poll logged false recovery while worker was blocked: %v", logs)
		}
	}
	failPayload = false
	pending = []map[string]string{{"id": "cmd-ok", "idempotencyKey": "k-ok", "kind": "deploy"}}
	mu.Unlock()

	// Once a worker succeeds, commandsBlocked clears on a subsequent heartbeat.
	deadline = time.Now().Add(4 * time.Second)
	cleared := false
	for !time.Now().After(deadline) {
		mu.Lock()
		var lastHB map[string]any
		if len(heartbeats) > 0 {
			lastHB = heartbeats[len(heartbeats)-1]
		}
		mu.Unlock()
		if lastHB != nil {
			if _, has := lastHB["commandsBlocked"]; !has {
				cleared = true
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !cleared {
		t.Fatal("commandsBlocked did not clear after worker succeeded")
	}

	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: %v", err)
	}
}

type blockingBuildExecutor struct {
	buildStarted chan struct{}
	releaseBuild chan struct{}
	mu           sync.Mutex
	executed     []string
}

func (e *blockingBuildExecutor) Execute(ctx context.Context, p Payload) string {
	if p.Kind == "build" {
		close(e.buildStarted)
		select {
		case <-e.releaseBuild:
			e.mu.Lock()
			e.executed = append(e.executed, "build:"+p.App)
			e.mu.Unlock()
			return outcomeSuccess
		case <-ctx.Done():
			return outcomeUnknown
		}
	}
	e.mu.Lock()
	e.executed = append(e.executed, p.Kind+":"+p.App)
	e.mu.Unlock()
	return outcomeSuccess
}

// Convex enforces a single active command lease per Node (nodeCommands.ts:claim) and rejects
// concurrent claims with HTTP 409. During a long build with more pending commands queued behind
// it, Run must not tight-spin GET commands or POST commands/claim, must keep heartbeating, and
// must promptly drain the remaining queue once the build completes.
func TestRunDoesNotSpinOn409NodeLeaseConflictDuringLongBuild(t *testing.T) {
	var mu sync.Mutex
	heartbeats := 0
	commandPolls := 0
	claimAttempts := 0
	claimConflicts := 0
	activeCmd := ""
	completed := map[string]string{}
	queue := []map[string]string{
		{"id": "cmd-build", "idempotencyKey": "k-build", "kind": "build"},
		{"id": "cmd-dep-1", "idempotencyKey": "k-dep-1", "kind": "deploy"},
		{"id": "cmd-dep-2", "idempotencyKey": "k-dep-2", "kind": "deploy"},
		{"id": "cmd-dep-3", "idempotencyKey": "k-dep-3", "kind": "deploy"},
	}
	payloads := map[string]map[string]any{
		"cmd-build": {"kind": "build", "app": "app-a", "service": "web", "image": "127.0.0.1:5000/a:1", "source": map[string]any{"kind": "upload", "url": "https://x.test/a"}},
		"cmd-dep-1": {"kind": "deploy", "app": "app-b", "services": []any{map[string]any{"name": "web", "image": "127.0.0.1:5000/b:1"}}},
		"cmd-dep-2": {"kind": "deploy", "app": "app-c", "services": []any{map[string]any{"name": "web", "image": "127.0.0.1:5000/c:1"}}},
		"cmd-dep-3": {"kind": "deploy", "app": "app-d", "services": []any{map[string]any{"name": "web", "image": "127.0.0.1:5000/d:1"}}},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		send := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		switch r.URL.Path {
		case "/api/v1/nodes/heartbeat":
			heartbeats++
			send(map[string]string{"nodeId": "node-a"})
		case "/api/v1/nodes/commands":
			commandPolls++
			var out []map[string]string
			for _, cmd := range queue {
				id := cmd["id"]
				if completed[id] == "" && id != activeCmd {
					out = append(out, cmd)
				}
			}
			send(map[string]any{"cursor": nil, "commands": out})
		case "/api/v1/nodes/commands/claim":
			claimAttempts++
			var req struct {
				ID string `json:"commandId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			// Mirror packages/backend/convex/infra/nodeCommands.ts: 1 active lease per Node.
			if activeCmd != "" && activeCmd != req.ID {
				claimConflicts++
				w.WriteHeader(http.StatusConflict)
				send(map[string]string{"error": "request_refused"})
				return
			}
			activeCmd = req.ID
			send(map[string]any{"epoch": 1, "leaseUntil": time.Now().Add(time.Minute).UnixMilli()})
		case "/api/v1/nodes/commands/payload":
			var req struct {
				ID string `json:"commandId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			send(payloads[req.ID])
		case "/api/v1/nodes/commands/renew":
			send(nil)
		case "/api/v1/nodes/commands/result":
			var req struct {
				ID      string `json:"commandId"`
				Outcome string `json:"outcome"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			completed[req.ID] = req.Outcome
			if activeCmd == req.ID {
				activeCmd = ""
			}
			send(nil)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	exec := &blockingBuildExecutor{
		buildStarted: make(chan struct{}),
		releaseBuild: make(chan struct{}),
	}
	c, err := New(Config{
		URL:               srv.URL,
		Credential:        "erainfra_node_" + strings.Repeat("a", 64),
		StateDir:          privateDir(t),
		Version:           "test",
		AllowHTTPForTests: true,
	}, exec)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	c.HeartbeatInterval = 25 * time.Millisecond
	c.RenewInterval = 40 * time.Millisecond

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	select {
	case <-exec.buildStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("build command never started")
	}

	mu.Lock()
	hbStart := heartbeats
	mu.Unlock()

	// Hold the build open for 400ms while 3 pending commands wait behind it.
	time.Sleep(400 * time.Millisecond)

	mu.Lock()
	hbDuring := heartbeats
	pollsDuring := commandPolls
	claimsDuring := claimAttempts
	conflictsDuring := claimConflicts
	mu.Unlock()

	if hbDuring < hbStart+4 {
		t.Fatalf("heartbeats starved during long build: before=%d after=%d", hbStart, hbDuring)
	}
	if pollsDuring > 3 {
		t.Fatalf("GET commands tight-spun during 409 Node-lease hold: polls=%d (want <= 3)", pollsDuring)
	}
	if conflictsDuring > 2 || claimsDuring > 3 {
		t.Fatalf("POST commands/claim tight-spun during 409 Node-lease hold: attempts=%d conflicts=%d", claimsDuring, conflictsDuring)
	}

	// Release the build and verify the queued commands drain cleanly right away.
	close(exec.releaseBuild)
	deadline := time.Now().Add(4 * time.Second)
	for {
		mu.Lock()
		nDone := len(completed)
		mu.Unlock()
		if nDone == len(queue) {
			break
		}
		if time.Now().After(deadline) {
			mu.Lock()
			t.Fatalf("queued commands did not drain after build finished: completed=%v", completed)
		}
		time.Sleep(15 * time.Millisecond)
	}

	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: %v", err)
	}

	mu.Lock()
	for _, cmd := range queue {
		if completed[cmd["id"]] != outcomeSuccess {
			t.Fatalf("command %s outcome = %q, want %q", cmd["id"], completed[cmd["id"]], outcomeSuccess)
		}
	}
	mu.Unlock()
}

func BenchmarkJournalCommandCycle(b *testing.B) {
	dir := b.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		b.Fatal(err)
	}
	j, err := OpenJournal(dir)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		key := "node-a:cmd-" + string(rune('a'+(i%26))) + "-" + time.Duration(i).String()
		id := key
		if err := j.append(key, id, outcomeAccepted); err != nil {
			b.Fatal(err)
		}
		if err := j.append(key, id, outcomeSuccess); err != nil {
			b.Fatal(err)
		}
		if _, err := j.settle(key, id); err != nil {
			b.Fatal(err)
		}
	}
}

func privateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}
