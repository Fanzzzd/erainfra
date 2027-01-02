package logrelay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGitHub is the results API and blob storage on one server. It records
// what arrives, in order, as "<kind> <owner>".
type fakeGitHub struct {
	t      *testing.T
	server *httptest.Server

	mu      sync.Mutex
	events  []string
	blobs   map[string]string
	headers map[string]http.Header
	storage string
	// gate holds every step log's write while it is not nil.
	gate chan struct{}
	// notOK makes the completion of this owner's log answer {"ok":false}.
	notOK string
	// slowSign holds the first signing of this owner's log until the caller
	// gives up.
	slowSign string
	// putStatus answers the nth write of an owner's blob; zero stores it, and so
	// does storedButLost, which answers 500 like a front end that lost the
	// answer. A later write of a stored blob is a conflict, as in Azure.
	putStatus func(owner string, try int) int
	tries     map[string]int
	barrier   time.Duration
}

const storedButLost = -1

func newFakeGitHub(t *testing.T) *fakeGitHub {
	g := &fakeGitHub{t: t, blobs: map[string]string{}, headers: map[string]http.Header{}, tries: map[string]int{}, storage: azureStorage}
	g.server = httptest.NewTLSServer(g)
	t.Cleanup(g.server.Close)
	return g
}

func (g *fakeGitHub) record(event string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.events = append(g.events, event)
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if owner, ok := strings.CutPrefix(r.URL.Path, "/blob/"); ok {
		g.mu.Lock()
		gate := g.gate
		g.mu.Unlock()
		if gate != nil && owner != "job" {
			<-gate
		}
		if r.URL.Query().Get("sig") != "secret" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		g.mu.Lock()
		g.tries[owner]++
		try := g.tries[owner]
		g.mu.Unlock()
		if g.putStatus != nil {
			status := g.putStatus(owner, try)
			if status == storedButLost {
				g.mu.Lock()
				g.blobs[owner] = string(body)
				g.mu.Unlock()
				status = http.StatusInternalServerError
			}
			if status != 0 {
				w.WriteHeader(status)
				return
			}
		}
		g.mu.Lock()
		if _, exists := g.blobs[owner]; exists && r.Header.Get("If-None-Match") == "*" {
			g.mu.Unlock()
			w.Header().Set("X-Ms-Error-Code", blobExists)
			w.WriteHeader(http.StatusConflict)
			return
		}
		g.blobs[owner] += string(body)
		g.headers[owner] = r.Header.Clone()
		g.mu.Unlock()
		g.record(strings.TrimSpace("blob " + owner + " " + r.URL.Query().Get("comp")))
		w.WriteHeader(http.StatusCreated)
		return
	}
	var ids struct {
		Job  string `json:"workflow_job_run_backend_id"`
		Step string `json:"step_backend_id"`
	}
	_ = json.Unmarshal(body, &ids)
	owner := ids.Step
	if owner == "" {
		owner = ids.Job
	}
	if r.Header.Get("Authorization") != "Bearer job" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case signStep, receiver + "GetJobLogsSignedBlobURL":
		g.mu.Lock()
		slow := owner == g.slowSign
		if slow {
			g.slowSign = ""
		}
		g.mu.Unlock()
		if slow {
			<-r.Context().Done()
			return
		}
		g.record("sign " + owner)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"logs_url": g.server.URL + "/blob/" + owner + "?sig=secret", "blob_storage_type": g.storage, "soft_size_limit": "10",
		})
	case stepDone, jobDone:
		g.record("done " + owner)
		if owner == g.notOK {
			_, _ = io.WriteString(w, `{"ok":false}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	default:
		g.record("other " + r.URL.Path)
	}
}

func (g *fakeGitHub) seen() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.events)
}

// runner is what the GitHub runner does, one request after the other.
type runner struct {
	t      *testing.T
	client *http.Client
	url    string
}

func start(t *testing.T, g *fakeGitHub) (*runner, *Relay, *logLines) {
	t.Helper()
	results, err := url.Parse(g.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := g.server.Client().Transport
	lines := &logLines{}
	relay, err := New(Config{Results: results, ResultsTransport: transport, BlobTransport: transport, RetryWait: time.Millisecond, Barrier: g.barrier, Logf: lines.add})
	if err != nil {
		t.Fatal(err)
	}
	proxy := &httputil.ReverseProxy{Transport: transport, Rewrite: func(p *httputil.ProxyRequest) { p.SetURL(results) }}
	guest := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !relay.Serve(w, r, proxy) {
			proxy.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(guest.Close)
	return &runner{t: t, client: guest.Client(), url: guest.URL}, relay, lines
}

type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) add(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logLines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func (r *runner) do(method, target, body string, header http.Header) (int, string) {
	r.t.Helper()
	request, err := http.NewRequestWithContext(r.t.Context(), method, target, strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	request.Header = header
	response, err := r.client.Do(request)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		r.t.Fatal(err)
	}
	return response.StatusCode, string(answer)
}

func message(step string) string {
	if step == "" {
		return `{"workflow_run_backend_id":"run","workflow_job_run_backend_id":"job"}`
	}
	return `{"workflow_run_backend_id":"run","workflow_job_run_backend_id":"job","step_backend_id":"` + step + `"}`
}

func (r *runner) call(path, step string) (int, string) {
	r.t.Helper()
	return r.do(http.MethodPost, r.url+path, message(step), http.Header{"Authorization": {"Bearer job"}})
}

func (r *runner) sign(step string) string {
	r.t.Helper()
	path := signStep
	if step == "" {
		path = receiver + "GetJobLogsSignedBlobURL"
	}
	code, answer := r.call(path, step)
	var fields map[string]string
	if code != http.StatusOK || json.Unmarshal([]byte(answer), &fields) != nil {
		r.t.Fatalf("sign %q answered %d %s", step, code, answer)
	}
	if fields["blob_storage_type"] == "" || fields["soft_size_limit"] != "10" {
		r.t.Fatalf("sign %q lost GitHub's fields: %s", step, answer)
	}
	return fields["logs_url"]
}

func blockBlob() http.Header {
	return http.Header{"X-Ms-Blob-Type": {"BlockBlob"}, "X-Ms-Version": {"2024-11-04"}, "If-None-Match": {"*"}}
}

// upload sends one whole log and its completion.
func (r *runner) upload(step, content string) {
	r.t.Helper()
	if code, _ := r.do(http.MethodPut, r.sign(step), content, blockBlob()); code != http.StatusCreated {
		r.t.Fatalf("write of %q answered %d", step, code)
	}
	path := stepDone
	if step == "" {
		path = jobDone
	}
	if code, answer := r.call(path, step); code != http.StatusOK || strings.TrimSpace(answer) != `{"ok":true}` {
		r.t.Fatalf("completion of %q answered %d %s", step, code, answer)
	}
}

func TestStepLogsDoNotHoldTheRunnerAndTheJobLogWaitsForThem(t *testing.T) {
	github := newFakeGitHub(t)
	runner, _, lines := start(t, github)
	runner.upload("s1", "first") // teaches the relay GitHub's answer

	gate := make(chan struct{})
	github.mu.Lock()
	github.gate = gate
	github.mu.Unlock()
	// With blob storage standing still, every one of these still returns.
	for i := 2; i <= 6; i++ {
		runner.upload(fmt.Sprintf("s%d", i), fmt.Sprintf("log %d", i))
	}
	for _, event := range github.seen() {
		if strings.HasPrefix(event, "done ") && event != "done s1" {
			t.Fatalf("%q before its log was stored", event)
		}
	}

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		runner.upload("", "whole job")
	}()
	select {
	case <-finished:
		t.Fatal("the job log completed while step logs were still on their way")
	case <-time.After(100 * time.Millisecond):
	}
	close(gate)
	<-finished

	if !strings.HasPrefix(runner.sign(""), github.server.URL) {
		t.Error("the relay took the job's own log")
	}
	events := github.seen()
	events = events[:len(events)-1]
	if last := events[len(events)-1]; last != "done job" {
		t.Fatalf("last request was %q, want the job log's completion: %v", last, events)
	}
	for i := 1; i <= 6; i++ {
		step := fmt.Sprintf("s%d", i)
		if slices.Index(events, "blob "+step) < 0 || slices.Index(events, "done "+step) < slices.Index(events, "blob "+step) {
			t.Errorf("%s was not stored and then completed: %v", step, events)
		}
	}
	if github.blobs["s4"] != "log 4" || github.blobs["job"] != "whole job" {
		t.Errorf("stored %q", github.blobs)
	}
	if got := github.headers["s4"]; got.Get("X-Ms-Blob-Type") != "BlockBlob" || got.Get("If-None-Match") != "*" {
		t.Errorf("the runner's blob headers were lost: %v", got)
	}
	if lines.String() != "" {
		t.Errorf("logged %q", lines)
	}
}

func TestAWriteIsRetriedAndALostAnswerCountsAsStored(t *testing.T) {
	github := newFakeGitHub(t)
	github.putStatus = func(owner string, try int) int {
		switch {
		case owner == "s2" && try <= 2:
			return http.StatusServiceUnavailable
		case owner == "s3" && try == 1:
			return storedButLost
		}
		return 0
	}
	runner, _, lines := start(t, github)
	for _, step := range []string{"s1", "s2", "s3", ""} {
		runner.upload(step, "log")
	}
	for _, want := range []string{"blob s2", "done s2", "done s3", "done job"} {
		if !slices.Contains(github.seen(), want) {
			t.Errorf("no %q in %v", want, github.seen())
		}
	}
	if github.blobs["s3"] != "log" || github.tries["s3"] != 2 {
		t.Errorf("s3 is %q after %d writes", github.blobs["s3"], github.tries["s3"])
	}
	if lines.String() != "" {
		t.Errorf("logged %q", lines)
	}
}

// A conflict that does not say the blob exists is a failure.
func TestAnotherConflictIsNotAStoredLog(t *testing.T) {
	github := newFakeGitHub(t)
	github.putStatus = func(owner string, try int) int {
		switch {
		case owner != "s2":
			return 0
		case try == 1:
			return http.StatusInternalServerError
		}
		return http.StatusConflict
	}
	runner, relay, lines := start(t, github)
	runner.upload("s1", "log")
	runner.upload("s2", "log")
	relay.Wait(t.Context())
	if slices.Contains(github.seen(), "done s2") || !strings.Contains(lines.String(), "blob storage answered 409") {
		t.Errorf("events %v, logged %q", github.seen(), lines)
	}
}

// A signing request that times out does not use up the write's own time.
func TestASlowSigningLeavesTheWriteItsAttempts(t *testing.T) {
	github := newFakeGitHub(t)
	github.slowSign = "s2"
	github.putStatus = func(owner string, try int) int {
		if owner == "s2" && try < attempts {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	runner, relay, lines := start(t, github)
	relay.attemptTimeout = 200 * time.Millisecond
	runner.upload("s1", "log")
	runner.upload("s2", "log")
	relay.Wait(t.Context())
	if !slices.Contains(github.seen(), "done s2") || lines.String() != "" {
		t.Errorf("events %v, logged %q", github.seen(), lines)
	}
}

// A write sent again while the relay holds all it may is still answered from what
// the relay holds.
func TestARepeatedWriteNeedsNoMemory(t *testing.T) {
	github := newFakeGitHub(t)
	runner, relay, lines := start(t, github)
	runner.upload("s1", "log")
	gate := make(chan struct{})
	github.mu.Lock()
	github.gate = gate
	github.mu.Unlock()
	target := runner.sign("s2")
	runner.do(http.MethodPut, target, "log", blockBlob())
	if _, forward := relay.admit(&upload{}, true, maxPendingBytes-len("log")); forward {
		t.Fatal("the relay holds more than the log")
	}
	if code, _ := runner.do(http.MethodPut, target, "log", blockBlob()); code != http.StatusCreated {
		t.Errorf("the repeated write answered %d", code)
	}
	close(gate)
	runner.call(stepDone, "s2")
	relay.Wait(t.Context())
	if github.tries["s2"] != 1 || !slices.Contains(github.seen(), "done s2") || lines.String() != "" {
		t.Errorf("%d writes, events %v, logged %q", github.tries["s2"], github.seen(), lines)
	}
}

// Blob storage may have kept a write whose answer was lost. A repeat of it goes
// to blob storage too, so the runner gets the conflict it knows how to read.
func TestAForwardedLogIsNeverTaken(t *testing.T) {
	github := newFakeGitHub(t)
	github.putStatus = func(owner string, try int) int {
		if owner == "s2" && try == 1 {
			return storedButLost
		}
		return 0
	}
	runner, relay, lines := start(t, github)
	runner.upload("s1", "log")
	relay.Wait(t.Context())
	target := runner.sign("s2")
	if _, forward := relay.admit(&upload{}, true, maxPendingBytes); forward {
		t.Fatal("the relay still holds a log")
	}
	if code, _ := runner.do(http.MethodPut, target, "log", blockBlob()); code != http.StatusInternalServerError {
		t.Fatalf("the forwarded write answered %d", code)
	}
	relay.release(maxPendingBytes)
	if code, _ := runner.do(http.MethodPut, target, "log", blockBlob()); code != http.StatusConflict {
		t.Errorf("the repeated write answered %d, want blob storage's conflict", code)
	}
	runner.call(stepDone, "s2")
	if !slices.Contains(github.seen(), "done s2") || lines.String() != "" {
		t.Errorf("events %v, logged %q", github.seen(), lines)
	}
}

// A log is replaced when the runner asks for its URL again. A write that was
// under way then is refused, because nothing would wait for it. So is a write
// that was under way while another write of the log was forwarded.
func TestAReplacedOrForwardedLogIsNotTaken(t *testing.T) {
	relay, err := New(Config{
		Results: &url.URL{Scheme: "https", Host: "results"}, ResultsTransport: http.DefaultTransport, BlobTransport: http.DefaultTransport,
	})
	if err != nil {
		t.Fatal(err)
	}
	old, current := &upload{id: "old"}, &upload{id: "current"}
	relay.logs["current"] = current
	if first, same := relay.take(old, [32]byte{}); first || same {
		t.Error("took a log that was replaced")
	}
	current.forwarded = true
	if first, same := relay.take(current, [32]byte{}); first || same {
		t.Error("took a log that another write forwarded")
	}
	current.forwarded = false
	if first, _ := relay.take(current, [32]byte{}); !first || relay.owed != 1 {
		t.Errorf("the current log was not taken, owes %d", relay.owed)
	}
}

// Logs signed at the same time share the limit.
func TestTheLimitHoldsForConcurrentSigning(t *testing.T) {
	github := newFakeGitHub(t)
	runner, relay, _ := start(t, github)
	runner.upload("s1", "log")
	relay.Wait(t.Context())
	var signing sync.WaitGroup
	for i := range maxLogs + 64 {
		signing.Go(func() { runner.call(signStep, fmt.Sprintf("n%d", i)) })
	}
	signing.Wait()
	relay.mu.Lock()
	defer relay.mu.Unlock()
	if len(relay.logs) != maxLogs || len(relay.byOwner) != maxLogs {
		t.Errorf("keeps %d logs and %d owners", len(relay.logs), len(relay.byOwner))
	}
}

// A write that breaks off on its way to the relay can be sent again.
func TestABrokenWriteCanBeSentAgain(t *testing.T) {
	github := newFakeGitHub(t)
	runner, relay, lines := start(t, github)
	runner.upload("s1", "log")
	target := runner.sign("s2")
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPut, target, io.MultiReader(strings.NewReader("who"), errorReader{}))
	if err != nil {
		t.Fatal(err)
	}
	request.Header, request.ContentLength = blockBlob(), int64(len("whole"))
	if response, err := runner.client.Do(request); err == nil {
		_ = response.Body.Close()
		t.Fatal("the broken write was answered")
	}
	if code, _ := runner.do(http.MethodPut, target, "whole", blockBlob()); code != http.StatusCreated {
		t.Fatalf("the second write answered %d", code)
	}
	// The runner sends the same write again when it did not get the answer.
	if code, _ := runner.do(http.MethodPut, target, "whole", blockBlob()); code != http.StatusCreated {
		t.Errorf("a repeated write answered %d", code)
	}
	if code, _ := runner.do(http.MethodPut, target, "other", blockBlob()); code != http.StatusConflict {
		t.Errorf("a write after the log was taken answered %d", code)
	}
	runner.call(stepDone, "s2")
	relay.Wait(t.Context())
	if github.blobs["s2"] != "whole" || !slices.Contains(github.seen(), "done s2") || lines.String() != "" {
		t.Errorf("stored %q, events %v, logged %q", github.blobs["s2"], github.seen(), lines)
	}
}

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// A completion sent again while the log is on its way is answered, and GitHub
// gets one.
func TestARepeatedCompletionIsSentOnce(t *testing.T) {
	github := newFakeGitHub(t)
	runner, relay, _ := start(t, github)
	runner.upload("s1", "log")
	gate := make(chan struct{})
	github.mu.Lock()
	github.gate = gate
	github.mu.Unlock()
	runner.upload("s2", "log")
	for range 3 {
		if code, _ := runner.call(stepDone, "s2"); code != http.StatusOK {
			t.Errorf("a repeated completion answered %d", code)
		}
	}
	relay.mu.Lock()
	owed := relay.owed
	relay.mu.Unlock()
	if owed != 2 {
		t.Errorf("owes %d requests, want the write and one completion", owed)
	}
	close(gate)
	relay.Wait(t.Context())
	count := 0
	for _, event := range github.seen() {
		if event == "done s2" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("GitHub got %d completions", count)
	}
}

func TestACompletionGitHubRefusesIsReported(t *testing.T) {
	github := newFakeGitHub(t)
	github.notOK = "s2"
	runner, relay, lines := start(t, github)
	runner.upload("s1", "log")
	runner.upload("s2", "log")
	relay.Wait(t.Context())
	if !strings.Contains(lines.String(), "did not answer ok") {
		t.Errorf("logged %q", lines)
	}
}

// The relay keeps nothing about a log that is done, and signs no more logs than
// it can keep track of.
func TestTheRelayForgetsFinishedLogsAndBoundsOpenOnes(t *testing.T) {
	github := newFakeGitHub(t)
	runner, relay, _ := start(t, github)
	runner.upload("s1", "log")
	for i := range 20 {
		runner.upload(fmt.Sprintf("n%d", i), "log")
	}
	relay.Wait(t.Context())
	relay.mu.Lock()
	logs, owners, pending := len(relay.logs), len(relay.byOwner), relay.pending
	relay.mu.Unlock()
	if logs != 0 || owners != 0 || pending != 0 {
		t.Errorf("kept %d logs, %d owners and %d bytes", logs, owners, pending)
	}
	for i := range maxLogs {
		if got := runner.sign(fmt.Sprintf("open%d", i)); !strings.HasPrefix(got, runner.url) {
			t.Fatalf("log %d was signed by GitHub", i)
		}
	}
	if got := runner.sign("more"); !strings.HasPrefix(got, github.server.URL) {
		t.Errorf("signed URL %q past the limit is not GitHub's", got)
	}
}

func TestALogThatCannotBeStoredIsReportedAndNotCompleted(t *testing.T) {
	github := newFakeGitHub(t)
	github.putStatus = func(owner string, _ int) int {
		if owner == "s2" {
			return http.StatusForbidden
		}
		return 0
	}
	runner, _, lines := start(t, github)
	runner.upload("s1", "log")
	runner.upload("s2", "log")
	runner.upload("s3", "log")
	runner.upload("", "job")
	events := github.seen()
	if slices.Contains(events, "done s2") || !slices.Contains(events, "done s3") {
		t.Errorf("events %v", events)
	}
	// A completion the runner sends again must not reach GitHub without its log.
	if code, _ := runner.call(stepDone, "s2"); code != http.StatusOK || slices.Contains(github.seen(), "done s2") {
		t.Errorf("a repeated completion answered %d, events %v", code, github.seen())
	}
	if github.tries["s2"] != 1 {
		t.Errorf("a refused write was tried %d times", github.tries["s2"])
	}
	if got := lines.String(); !strings.Contains(got, "step s2 did not reach GitHub") || !strings.Contains(got, "blob storage answered 403") || strings.Contains(got, "secret") {
		t.Errorf("logged %q", got)
	}
}

// The runner writes a long step's log in pieces to an append blob. Order
// matters there, so the relay passes each piece on while the runner waits.
func TestALogInPiecesGoesThroughInOrder(t *testing.T) {
	github := newFakeGitHub(t)
	runner, relay, _ := start(t, github)
	runner.upload("s1", "log")
	target := runner.sign("s2")
	if code, _ := runner.do(http.MethodPut, target, "", http.Header{"X-Ms-Blob-Type": {"AppendBlob"}}); code != http.StatusCreated {
		t.Fatalf("create answered %d", code)
	}
	for _, piece := range []string{"a", "b", "c"} {
		target = runner.sign("s2") // the runner asks again for each piece
		// A slow signing inside the append would make the runner repeat it, and
		// blob storage would hold the piece twice.
		if !strings.HasPrefix(target, github.server.URL) {
			t.Fatalf("a later piece got %q, not GitHub's URL", target)
		}
		if code, _ := runner.do(http.MethodPut, target+"&comp=appendblock", piece, http.Header{}); code != http.StatusCreated {
			t.Fatalf("append answered %d", code)
		}
	}
	if code, _ := runner.call(stepDone, "s2"); code != http.StatusOK {
		t.Fatalf("completion answered %d", code)
	}
	want := []string{"sign s1", "blob s1", "done s1", "sign s2", "blob s2",
		"sign s2", "blob s2 appendblock", "sign s2", "blob s2 appendblock", "sign s2", "blob s2 appendblock", "done s2"}
	if got := github.seen(); !slices.Equal(got, want) {
		t.Errorf("GitHub saw %v, want %v", got, want)
	}
	if relay.mu.Lock(); len(relay.logs) != 0 || len(relay.byOwner) != 0 {
		t.Errorf("kept %d logs", len(relay.logs))
	}
	relay.mu.Unlock()
	if github.blobs["s2"] != "abc" {
		t.Errorf("stored %q", github.blobs["s2"])
	}
}

// The first log of a job can be one in pieces. GitHub signs its first piece
// before the relay knows any answer, so a later piece gets a local URL. The
// signing must not take its time from the append.
func TestAnAppendDoesNotWaitForItsSigning(t *testing.T) {
	github := newFakeGitHub(t)
	runner, _, _ := start(t, github)
	if code, _ := runner.do(http.MethodPut, runner.sign("s1")+"&comp=appendblock", "a", http.Header{}); code != http.StatusCreated {
		t.Fatalf("the first piece answered %d", code)
	}
	target := runner.sign("s1")
	if code, _ := runner.do(http.MethodPut, target+"&comp=appendblock", "b", http.Header{}); code != http.StatusServiceUnavailable {
		t.Fatalf("an append that waited for its signing answered %d, want 503", code)
	}
	if got := github.blobs["s1"]; got != "a" {
		t.Fatalf("blob storage has %q after the refused append", got)
	}
	if code, _ := runner.do(http.MethodPut, target+"&comp=appendblock", "b", http.Header{}); code != http.StatusCreated {
		t.Fatalf("the repeated append answered %d", code)
	}
	if got := runner.sign("s1"); !strings.HasPrefix(got, github.server.URL) {
		t.Errorf("the next piece got %q, not GitHub's URL", got)
	}
	if got := github.blobs["s1"]; got != "ab" {
		t.Errorf("blob storage has %q", got)
	}
}

func TestALogTooLargeToHoldIsWrittenWhileTheRunnerWaits(t *testing.T) {
	github := newFakeGitHub(t)
	runner, _, _ := start(t, github)
	runner.upload("s1", "log")
	large := string(bytes.Repeat([]byte("x"), maxLogBytes+1))
	if code, _ := runner.do(http.MethodPut, runner.sign("s2"), large, blockBlob()); code != http.StatusCreated {
		t.Fatalf("write answered %d", code)
	}
	if github.blobs["s2"] != large {
		t.Fatal("the write returned before blob storage had the log")
	}
}

// An answer that is not the one the relay knows leaves the runner's uploads as
// they are without it.
func TestAnUnknownAnswerKeepsEveryUploadOnGitHub(t *testing.T) {
	github := newFakeGitHub(t)
	github.storage = "BLOB_STORAGE_TYPE_OTHER"
	runner, _, _ := start(t, github)
	for range 3 {
		if got := runner.sign("s1"); !strings.HasPrefix(got, github.server.URL) {
			t.Fatalf("signed URL %q is not GitHub's", got)
		}
	}
}

func TestOtherRequestsAndUnknownLogsAreNotAnswered(t *testing.T) {
	github := newFakeGitHub(t)
	runner, _, _ := start(t, github)
	runner.upload("s1", "log")
	runner.call(receiver+"CreateStepSummaryMetadata", "s1")
	if got := github.seen(); got[len(got)-1] != "other "+receiver+"CreateStepSummaryMetadata" {
		t.Errorf("GitHub saw %v", got)
	}
	if code, _ := runner.do(http.MethodPut, runner.url+localPrefix+"nope?sig=local", "x", blockBlob()); code != http.StatusNotFound {
		t.Errorf("an unknown log answered %d", code)
	}
}

func TestWaitEndsWithItsContext(t *testing.T) {
	github := newFakeGitHub(t)
	runner, relay, _ := start(t, github)
	relay.Wait(t.Context()) // nothing owed
	runner.upload("s1", "log")
	gate := make(chan struct{})
	github.mu.Lock()
	github.gate = gate
	github.mu.Unlock()
	runner.upload("s2", "log")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	relay.Wait(ctx)
	if ctx.Err() == nil {
		t.Error("Wait returned with a log still on its way")
	}
	close(gate)
	relay.Wait(t.Context())
	if !slices.Contains(github.seen(), "done s2") {
		t.Error("Wait returned before the log's completion was sent")
	}
}

// A step log that hangs must not take the job's own log with it.
func TestTheBarrierGivesUpOnAStuckStepLog(t *testing.T) {
	github := newFakeGitHub(t)
	github.barrier = 200 * time.Millisecond
	release := make(chan struct{})
	github.putStatus = func(owner string, _ int) int {
		if owner == "s2" {
			<-release
		}
		return 0
	}
	runner, relay, lines := start(t, github)
	runner.upload("s1", "log")
	runner.upload("s2", "stuck")
	runner.upload("", "whole job")
	events := github.seen()
	if !slices.Contains(events, "done job") || slices.Contains(events, "done s2") {
		t.Errorf("events %v", events)
	}
	if !strings.Contains(lines.String(), "stopped waiting for 2 step log requests") {
		t.Errorf("logged %q", lines)
	}
	close(release)
	relay.Wait(t.Context())
}
