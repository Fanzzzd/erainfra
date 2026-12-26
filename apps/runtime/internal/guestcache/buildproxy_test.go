package guestcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Fanzzzd/erainfra/apps/cache-service/cachetest"
	"github.com/Fanzzzd/erainfra/internal/cachetoken"
)

// lines collects what the proxy logs.
type lines struct {
	mu  sync.Mutex
	all []string
}

func (l *lines) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = append(l.all, fmt.Sprintf(format, args...))
}

func (l *lines) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.all...)
}

// countingTransport counts round trips to the cache service, so a test can
// tell a request the proxy forwarded from one it answered itself.
type countingTransport struct {
	next  http.RoundTripper
	count atomic.Int64
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.count.Add(1)
	return c.next.RoundTrip(r)
}

func startProxy(t *testing.T, cfg BuildProxyConfig) *BuildProxy {
	t.Helper()
	proxy, err := StartBuildProxy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close(t.Context()) })
	return proxy
}

func send(t *testing.T, method, url string, body []byte, headers map[string]string) (int, []byte, http.Header) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(t.Context(), method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		if name == "Host" {
			request.Host = value
			continue
		}
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close() //nolint:errcheck // read-only body
	got, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, got, response.Header
}

// turbo is how the job's turbo calls the proxy: the placeholder token from
// the environment the guest hands it.
var turbo = map[string]string{"Authorization": "Bearer " + TurboToken}

func TestBuildProxyEnvironmentCarriesNoCredential(t *testing.T) {
	service := cachetest.Start(t, cachetest.Options{})
	bearer := service.PushJob("acme/web", "refs/heads/main")
	proxy := startProxy(t, BuildProxyConfig{CacheServiceURL: service.URL, RunnerToken: bearer})
	env := strings.Join(proxy.Env(), "\n")
	for _, want := range []string{
		"TURBO_API=" + proxy.URL(), "TURBO_TOKEN=" + TurboToken, "TURBO_TEAM=" + TurboTeam,
		"ERAINFRA_BUILD_CACHE_URL=" + proxy.URL(),
	} {
		if !strings.Contains(env, want) {
			t.Errorf("Env() lacks %q:\n%s", want, env)
		}
	}
	if strings.Contains(env, bearer) {
		t.Fatal("the runner bearer is in the job's environment")
	}
	if !strings.HasPrefix(proxy.URL(), "http://127.0.0.1:") {
		t.Fatalf("the proxy listens on %s, want guest loopback", proxy.URL())
	}
}

// The proxy is the job's only way in, and it presents the runner bearer: an
// artifact turbo uploads under the placeholder token is filed under the
// runner's repository and found again by the next job of that repository.
func TestBuildProxyCarriesTurboToTheCacheServiceAsTheRunner(t *testing.T) {
	service := cachetest.Start(t, cachetest.Options{})
	first := startProxy(t, BuildProxyConfig{CacheServiceURL: service.URL, RunnerToken: service.PushJob("acme/web", "refs/heads/main"), Arch: "amd64"})
	artifact := []byte("compressed task outputs")
	status, body, _ := send(t, http.MethodPut, first.URL()+"/v8/artifacts/0abc?slug="+TurboTeam, artifact,
		map[string]string{"Authorization": turbo["Authorization"], "x-artifact-duration": "88", "Content-Type": "application/octet-stream"})
	if status != http.StatusAccepted {
		t.Fatalf("upload through the proxy = %d %s", status, body)
	}

	// A later job of the same repository, on a new runner.
	second := startProxy(t, BuildProxyConfig{CacheServiceURL: service.URL, RunnerToken: service.PushJob("acme/web", "refs/heads/main"), Arch: "amd64"})
	status, body, headers := send(t, http.MethodGet, second.URL()+"/v8/artifacts/0abc?slug="+TurboTeam, nil, turbo)
	if status != http.StatusOK || !bytes.Equal(body, artifact) || headers.Get("x-artifact-duration") != "88" {
		t.Fatalf("download through the proxy = %d %q %v", status, body, headers)
	}
	status, _, headers = send(t, http.MethodHead, second.URL()+"/v8/artifacts/0abc", nil, turbo)
	if status != http.StatusOK || headers.Get("Content-Length") != fmt.Sprint(len(artifact)) {
		t.Fatalf("exists through the proxy = %d, Content-Length %s", status, headers.Get("Content-Length"))
	}
	status, body, _ = send(t, http.MethodGet, second.URL()+"/v8/artifacts/status", nil, turbo)
	if status != http.StatusOK || !strings.Contains(string(body), `"enabled"`) {
		t.Fatalf("status through the proxy = %d %s", status, body)
	}

	// Another repository's job sees none of it.
	other := startProxy(t, BuildProxyConfig{CacheServiceURL: service.URL, RunnerToken: service.PushJob("acme/api", "refs/heads/main"), Arch: "amd64"})
	if status, _, _ := send(t, http.MethodGet, other.URL()+"/v8/artifacts/0abc", nil, turbo); status != http.StatusNotFound {
		t.Fatalf("another repository's job read the artifact: %d", status)
	}
}

// The architecture is the guest's, not the client's: a client header cannot
// file outputs under another architecture or read another's.
func TestBuildProxyStampsTheGuestArchitecture(t *testing.T) {
	service := cachetest.Start(t, cachetest.Options{})
	amd64 := startProxy(t, BuildProxyConfig{CacheServiceURL: service.URL, RunnerToken: service.PushJob("acme/web", "refs/heads/main"), Arch: "amd64"})
	arm64 := startProxy(t, BuildProxyConfig{CacheServiceURL: service.URL, RunnerToken: service.PushJob("acme/web", "refs/heads/main"), Arch: "arm64"})
	headers := map[string]string{"Authorization": turbo["Authorization"], buildArchHeader: "arm64"}
	if status, body, _ := send(t, http.MethodPut, amd64.URL()+"/v8/artifacts/00aa", []byte("x86"), headers); status != http.StatusAccepted {
		t.Fatalf("upload = %d %s", status, body)
	}
	if status, _, _ := send(t, http.MethodGet, arm64.URL()+"/v8/artifacts/00aa", nil, turbo); status != http.StatusNotFound {
		t.Fatalf("an arm64 guest read an artifact an amd64 guest uploaded claiming arm64: %d", status)
	}
	if status, _, _ := send(t, http.MethodGet, amd64.URL()+"/v8/artifacts/00aa", nil, turbo); status != http.StatusOK {
		t.Fatalf("the amd64 guest's own read = %d", status)
	}
}

// A workflow that set its own TURBO_TOKEN meant some other remote cache, and
// which one is not in the request: Vercel, or a server its turbo.json names
// that the guest's TURBO_API outranks. The token leaves the guest for neither,
// nor for the cache service. turbo gets a 401 on its status check, which it
// prints once as "check TURBO_TOKEN", then the answers of a switched-off cache;
// the guest journal gets one line saying to set TURBO_API.
func TestBuildProxyNeverForwardsAWorkflowsOwnToken(t *testing.T) {
	service := cachetest.Start(t, cachetest.Options{})
	var outbound []string
	var mu sync.Mutex
	recording := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		outbound = append(outbound, r.Method+" "+r.URL.String()+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		return http.DefaultTransport.RoundTrip(r)
	})
	log := &lines{}
	proxy := startProxy(t, BuildProxyConfig{
		CacheServiceURL: service.URL, RunnerToken: service.PushJob("acme/web", "refs/heads/main"),
		Transport: recording, Logf: log.logf,
	})
	own := map[string]string{"Authorization": "Bearer the-workflows-own-secret"}
	cases := []struct {
		method, path string
		body         []byte
		status       int
		contains     string
	}{
		{http.MethodGet, "/v8/artifacts/status?teamId=team_123", nil, http.StatusUnauthorized, "set TURBO_API"},
		{http.MethodGet, "/v8/artifacts/ffee?teamId=team_123", nil, http.StatusNotFound, ""},
		{http.MethodHead, "/v8/artifacts/ffee", nil, http.StatusNotFound, ""},
		{http.MethodPut, "/v8/artifacts/ffee", []byte("outputs"), http.StatusAccepted, `"urls"`},
		{http.MethodPost, "/v8/artifacts", []byte(`{"hashes":["ffee"]}`), http.StatusOK, "{}"},
		{http.MethodPost, "/v8/artifacts/events", []byte(`[]`), http.StatusOK, ""},
	}
	for _, tc := range cases {
		status, body, _ := send(t, tc.method, proxy.URL()+tc.path, tc.body, own)
		if status != tc.status || !strings.Contains(string(body), tc.contains) {
			t.Errorf("%s %s = %d %s, want %d containing %q", tc.method, tc.path, status, body, tc.status, tc.contains)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(outbound) != 0 {
		t.Fatalf("requests carrying the workflow's own token left the proxy: %q", outbound)
	}
	got := log.snapshot()
	if len(got) != 1 || !strings.Contains(got[0], "set TURBO_API") || !strings.Contains(got[0], "https://vercel.com/api") {
		t.Fatalf("log = %q, want one line saying to set TURBO_API", got)
	}
}

// The proxy answers only the job's own build tools. A page in a browser the
// job runs can reach loopback by rebinding its DNS name to 127.0.0.1; its
// requests name the page's host, and a browser marks them with Origin or
// Sec-Fetch-Site. None of them reaches the cache service.
func TestBuildProxyRefusesOtherHostsAndBrowsers(t *testing.T) {
	service := cachetest.Start(t, cachetest.Options{})
	cache := &countingTransport{next: http.DefaultTransport}
	log := &lines{}
	proxy := startProxy(t, BuildProxyConfig{
		CacheServiceURL: service.URL, RunnerToken: service.PushJob("acme/web", "refs/heads/main"),
		Transport: cache, Logf: log.logf,
	})
	_, port, err := net.SplitHostPort(strings.TrimPrefix(proxy.URL(), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	refused := []map[string]string{
		{"Host": "rebind.attacker.example:" + port},
		{"Host": "localhost:" + port},
		{"Host": "127.0.0.1"},
		{"Origin": "http://rebind.attacker.example:" + port},
		{"Origin": "null"},
		{"Sec-Fetch-Site": "same-origin"},
	}
	for _, headers := range refused {
		for _, request := range []struct{ method, path string }{
			{http.MethodGet, "/v8/artifacts/status"},
			{http.MethodPut, "/v8/artifacts/00ff"},
			{http.MethodGet, "/go/" + strings.Repeat("c", 64)},
			{http.MethodPost, "/v8/artifacts/events"},
		} {
			merged := map[string]string{"Authorization": turbo["Authorization"]}
			for name, value := range headers {
				merged[name] = value
			}
			if status, body, _ := send(t, request.method, proxy.URL()+request.path, []byte("x"), merged); status != http.StatusForbidden {
				t.Errorf("%s %s with %v = %d %s, want 403", request.method, request.path, headers, status, body)
			}
		}
	}
	if got := cache.count.Load(); got != 0 {
		t.Fatalf("%d refused requests reached the cache service", got)
	}
	// The job's own tools, which name the advertised address, still get in,
	// whatever case they write it in.
	upper := map[string]string{"Authorization": turbo["Authorization"], "Host": strings.ToUpper(strings.TrimPrefix(proxy.URL(), "http://"))}
	if status, body, _ := send(t, http.MethodGet, proxy.URL()+"/v8/artifacts/status", nil, upper); status != http.StatusOK || !strings.Contains(string(body), "enabled") {
		t.Fatalf("turbo's own status check = %d %s", status, body)
	}
	if got := log.snapshot(); len(got) != 2 {
		t.Fatalf("log = %q, want one line for another host and one for a browser", got)
	}
}

// An upload the cache service could not store is a failure turbo hears about,
// so it warns for that task instead of believing the artifact is cached. A
// fork's refused upload is not: it stays a quiet 202 (see
// TestBuildProxyDropsAReadOnlyJobsUploadsQuietly). A read the store failed
// stays a miss.
func TestBuildProxyPassesAFailedUploadToTurbo(t *testing.T) {
	storeDown := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"code":"unavailable","message":"cache store unavailable"}`
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: r,
		}, nil
	})
	log := &lines{}
	proxy := startProxy(t, BuildProxyConfig{CacheServiceURL: "http://cache.invalid", RunnerToken: "erainfra-cache-runner-v1.x.y", Transport: storeDown, Logf: log.logf})
	for i := range 2 {
		status, body, _ := send(t, http.MethodPut, proxy.URL()+fmt.Sprintf("/v8/artifacts/0e0%d", i), []byte("outputs"), turbo)
		if status != http.StatusServiceUnavailable || !strings.Contains(string(body), "unavailable") {
			t.Fatalf("upload %d with the store down = %d %s, want the 503", i, status, body)
		}
	}
	if status, _, _ := send(t, http.MethodGet, proxy.URL()+"/v8/artifacts/0e00", nil, turbo); status != http.StatusNotFound {
		t.Fatalf("read with the store down = %d, want a miss", status)
	}
	got := log.snapshot()
	if len(got) != 2 || !strings.Contains(got[0], "could not store a turbo upload") {
		t.Fatalf("log = %q, want one line for the failed uploads and one for the failed read", got)
	}
}

// A fork's pull request reads the base branch's artifacts. Its uploads are
// refused by the cache service once, and from then on dropped in the guest
// without being sent, so turbo prints nothing and the job uploads nothing.
func TestBuildProxyDropsAReadOnlyJobsUploadsQuietly(t *testing.T) {
	service := cachetest.Start(t, cachetest.Options{})
	trusted := startProxy(t, BuildProxyConfig{CacheServiceURL: service.URL, RunnerToken: service.PushJob("acme/web", "refs/heads/main")})
	if status, _, _ := send(t, http.MethodPut, trusted.URL()+"/v8/artifacts/0001", []byte("main output"), turbo); status != http.StatusAccepted {
		t.Fatalf("trusted upload = %d", status)
	}

	forkBearer := service.RunnerToken(cachetoken.JobFacts{
		Repository: "acme/web", HeadRepository: "stranger/web", Event: "pull_request",
		Ref: "refs/pull/3/merge", BaseRef: "refs/heads/main", DefaultBranch: "refs/heads/main",
	})
	cache := &countingTransport{next: http.DefaultTransport}
	log := &lines{}
	fork := startProxy(t, BuildProxyConfig{CacheServiceURL: service.URL, RunnerToken: forkBearer, Transport: cache, Logf: log.logf})

	if status, body, _ := send(t, http.MethodGet, fork.URL()+"/v8/artifacts/0001", nil, turbo); status != http.StatusOK || string(body) != "main output" {
		t.Fatalf("fork read of the base branch = %d %q", status, body)
	}
	for i := range 3 {
		status, body, _ := send(t, http.MethodPut, fork.URL()+fmt.Sprintf("/v8/artifacts/0f0%d", i), []byte("fork output"), turbo)
		if status != http.StatusAccepted || string(body) != `{"urls":[]}` {
			t.Fatalf("fork upload %d = %d %s, want a quiet 202", i, status, body)
		}
	}
	// One read and one refused upload reached the service; the next two
	// uploads never left the guest.
	if got := cache.count.Load(); got != 2 {
		t.Fatalf("%d requests reached the cache service, want 2", got)
	}
	if status, _, _ := send(t, http.MethodGet, trusted.URL()+"/v8/artifacts/0f00", nil, turbo); status != http.StatusNotFound {
		t.Fatalf("a fork upload was stored: %d", status)
	}
	if got := log.snapshot(); len(got) != 1 || !strings.Contains(got[0], "may read the cache but not write") {
		t.Fatalf("log = %q, want one line about the read-only job", got)
	}
}

// When the cache service cannot be reached, turbo gets the answers of a cache
// that is switched off, the proxy logs one line, and during the cooldown it
// does not dial again.
func TestBuildProxyFailsOpenWhenTheCacheServiceIsUnreachable(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadURL := "http://" + listener.Addr().String()
	_ = listener.Close()

	cache := &countingTransport{next: buildTransport()}
	log := &lines{}
	proxy := startProxy(t, BuildProxyConfig{CacheServiceURL: deadURL, RunnerToken: "erainfra-cache-runner-v1.x.y", Transport: cache, Logf: log.logf})

	cases := []struct {
		method, path string
		body         []byte
		status       int
		contains     string
	}{
		{http.MethodGet, "/v8/artifacts/status", nil, http.StatusOK, `"disabled"`},
		{http.MethodGet, "/v8/artifacts/abcd", nil, http.StatusNotFound, ""},
		{http.MethodHead, "/v8/artifacts/abcd", nil, http.StatusNotFound, ""},
		{http.MethodPut, "/v8/artifacts/abcd", []byte("outputs"), http.StatusAccepted, `"urls"`},
		{http.MethodPost, "/v8/artifacts/events", []byte(`[]`), http.StatusOK, ""},
		{http.MethodPost, "/v8/artifacts", []byte(`{"hashes":["abcd"]}`), http.StatusOK, "{}"},
		{http.MethodGet, "/go/" + strings.Repeat("a", 64), nil, http.StatusBadGateway, ""},
	}
	for _, tc := range cases {
		status, body, _ := send(t, tc.method, proxy.URL()+tc.path, tc.body, turbo)
		if status != tc.status || !strings.Contains(string(body), tc.contains) {
			t.Errorf("%s %s = %d %s, want %d containing %q", tc.method, tc.path, status, body, tc.status, tc.contains)
		}
	}
	if got := cache.count.Load(); got != 1 {
		t.Fatalf("the proxy dialled the dead service %d times in its cooldown, want once", got)
	}
	if got := log.snapshot(); len(got) != 1 || !strings.Contains(got[0], "unreachable") {
		t.Fatalf("log = %q, want one line", got)
	}
}

// A build tool that is stopped mid-request says nothing about the cache
// service: the next request is still forwarded and the proxy logs nothing.
func TestBuildProxyStaysUpWhenTheClientGoesAway(t *testing.T) {
	const upload = 1 << 20
	for _, prefix := range []string{"/go/", "/v8/artifacts/"} {
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			t.Run(method+" "+prefix, func(t *testing.T) {
				entered := make(chan struct{}, 1)
				service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/dropped") {
						entered <- struct{}{}
						_, _ = io.Copy(io.Discard, r.Body)
						<-r.Context().Done()
					}
				}))
				defer service.Close()
				log := &lines{}
				client, handled := serveThroughProxy(t, BuildProxyConfig{CacheServiceURL: service.URL, RunnerToken: "t", Logf: log.logf})

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var body io.Reader
				if method == http.MethodPut {
					// Half the upload, then the client drops the connection.
					body = io.MultiReader(bytes.NewReader(make([]byte, upload/2)), iotest.ErrReader(errors.New("killed")))
				} else {
					go func() { <-entered; cancel() }()
				}
				request, err := http.NewRequestWithContext(ctx, method, client+prefix+"dropped", body)
				if err != nil {
					t.Fatal(err)
				}
				if method == http.MethodPut {
					request.ContentLength = upload
				}
				request.Header.Set("Authorization", turbo["Authorization"])
				if response, err := http.DefaultClient.Do(request); err == nil {
					_ = response.Body.Close()
					t.Fatalf("setup: the dropped request was answered %d", response.StatusCode)
				}
				<-handled

				if status, got, _ := send(t, http.MethodGet, client+prefix+"next", nil, turbo); status != http.StatusOK {
					t.Errorf("the next request = %d %s, want it forwarded", status, got)
				}
				if got := log.snapshot(); len(got) != 0 {
					t.Errorf("log = %q, want nothing", got)
				}
			})
		}
	}
}

// A build tool that waited past buildClientPatience gave up on the service, so the
// next request does not wait for the same hang.
func TestBuildProxyMarksAHungServiceDownWhenTheClientGivesUp(t *testing.T) {
	entered := make(chan struct{}, 1)
	service := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-r.Context().Done()
	}))
	defer service.Close()
	var waited atomic.Int64
	started := time.Now()
	log := &lines{}
	client, handled := serveThroughProxy(t, BuildProxyConfig{
		CacheServiceURL: service.URL, RunnerToken: "t", Logf: log.logf,
		Now: func() time.Time { return started.Add(time.Duration(waited.Load())) },
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		<-entered
		waited.Store(int64(2 * time.Second))
		cancel()
	}()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, client+"/go/hung", nil)
	if err != nil {
		t.Fatal(err)
	}
	if response, err := http.DefaultClient.Do(request); err == nil {
		_ = response.Body.Close()
		t.Fatal("setup: the hung request was answered")
	}
	<-handled
	if got := log.snapshot(); len(got) != 1 || !strings.Contains(got[0], "unreachable") {
		t.Fatalf("log = %q, want one line about the unreachable service", got)
	}
}

// A service that drops the connection in the middle of an upload is down, even
// though the proxy was still reading the client's body.
func TestBuildProxyMarksAServiceThatCutsAnUploadDown(t *testing.T) {
	service := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	defer service.Close()
	log := &lines{}
	client, handled := serveThroughProxy(t, BuildProxyConfig{CacheServiceURL: service.URL, RunnerToken: "t", Logf: log.logf})
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPut, client+"/go/cut", bytes.NewReader(make([]byte, 8<<20)))
	if err != nil {
		t.Fatal(err)
	}
	// The proxy may answer before the client has sent the whole body, so the
	// client can see either the answer or a write error.
	if response, err := http.DefaultClient.Do(request); err == nil {
		_ = response.Body.Close()
	}
	<-handled
	if got := log.snapshot(); len(got) != 1 || !strings.Contains(got[0], "unreachable") {
		t.Fatalf("log = %q, want one line about the unreachable service", got)
	}
}

// serveThroughProxy serves the proxy's handler from a test server that reports
// when each request's handler has returned. It returns the server's URL.
func serveThroughProxy(t *testing.T, cfg BuildProxyConfig) (string, <-chan struct{}) {
	t.Helper()
	handler := startProxy(t, cfg).handler
	handled := make(chan struct{}, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { handled <- struct{}{} }()
		r.Host = handler.host
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL, handled
}

// A service that answers again is used again once the cooldown has passed,
// and the proxy says so.
func TestBuildProxyRecoversAfterTheCooldown(t *testing.T) {
	service := cachetest.Start(t, cachetest.Options{})
	var broken atomic.Bool
	broken.Store(true)
	flaky := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if broken.Load() {
			return nil, errors.New("connection refused")
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	var clock atomic.Int64
	clock.Store(time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC).UnixNano())
	log := &lines{}
	proxy := startProxy(t, BuildProxyConfig{
		CacheServiceURL: service.URL, RunnerToken: service.PushJob("acme/web", "refs/heads/main"),
		Transport: flaky, Logf: log.logf, Now: func() time.Time { return time.Unix(0, clock.Load()) },
	})
	if status, _, _ := send(t, http.MethodGet, proxy.URL()+"/v8/artifacts/status", nil, turbo); status != http.StatusOK {
		t.Fatalf("status while down = %d", status)
	}
	broken.Store(false)
	clock.Add(int64(buildCooldown + time.Second))
	status, body, _ := send(t, http.MethodGet, proxy.URL()+"/v8/artifacts/status", nil, turbo)
	if status != http.StatusOK || !strings.Contains(string(body), "enabled") {
		t.Fatalf("status after recovery = %d %s", status, body)
	}
	if got := log.snapshot(); len(got) != 2 || !strings.Contains(got[1], "answers again") {
		t.Fatalf("log = %q", got)
	}
}

// A runner the service has no facts for yet is answered as a switched-off
// cache too, never with turbo's "check TURBO_TOKEN" advice: the job's token is
// not the problem.
func TestBuildProxyTurnsAnUnknownRunnerIntoAMiss(t *testing.T) {
	service := cachetest.Start(t, cachetest.Options{})
	log := &lines{}
	proxy := startProxy(t, BuildProxyConfig{CacheServiceURL: service.URL, RunnerToken: "erainfra-cache-runner-v1.e30.AAAA", Logf: log.logf})
	if status, body, _ := send(t, http.MethodGet, proxy.URL()+"/v8/artifacts/status", nil, turbo); status != http.StatusOK || !strings.Contains(string(body), "disabled") {
		t.Fatalf("status = %d %s", status, body)
	}
	if status, _, _ := send(t, http.MethodGet, proxy.URL()+"/v8/artifacts/aa", nil, turbo); status != http.StatusNotFound {
		t.Fatalf("read = %d, want a miss", status)
	}
	if status, _, _ := send(t, http.MethodPut, proxy.URL()+"/v8/artifacts/aa", []byte("x"), turbo); status != http.StatusAccepted {
		t.Fatalf("upload = %d, want a quiet 202", status)
	}
	if got := log.snapshot(); len(got) != 1 || !strings.Contains(got[0], "401") {
		t.Fatalf("log = %q, want one line naming the 401", got)
	}
}

// The Go helper's requests pass through with the runner bearer, and its
// errors are its own to handle.
func TestBuildProxyPassesGoRequestsThrough(t *testing.T) {
	service := cachetest.Start(t, cachetest.Options{})
	proxy := startProxy(t, BuildProxyConfig{CacheServiceURL: service.URL, RunnerToken: service.PushJob("acme/web", "refs/heads/main")})
	body := []byte("object file")
	sum := sha256.Sum256(body)
	output := hex.EncodeToString(sum[:])
	action := strings.Repeat("b", 64)
	if status, got, _ := send(t, http.MethodPut, proxy.URL()+"/go/"+action, body, map[string]string{"X-Erainfra-Go-Output-Id": output}); status != http.StatusNoContent {
		t.Fatalf("put = %d %s", status, got)
	}
	status, got, headers := send(t, http.MethodGet, proxy.URL()+"/go/"+action, nil, nil)
	if status != http.StatusOK || !bytes.Equal(got, body) || headers.Get("X-Erainfra-Go-Output-Id") != output {
		t.Fatalf("get = %d %q %v", status, got, headers)
	}
	if status, _, _ := send(t, http.MethodGet, proxy.URL()+"/elsewhere", nil, nil); status != http.StatusNotFound {
		t.Fatalf("an unknown path = %d, want 404", status)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
