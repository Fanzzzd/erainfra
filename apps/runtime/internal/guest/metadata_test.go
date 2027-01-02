package guest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestMetadataClientUsesMMDSv2WithoutLeakingJIT(t *testing.T) {
	const secret = "single-use-jit"
	// Every field, so a client that copies them one by one cannot lose one.
	want := Metadata{
		Kind:              "ci",
		RunnerName:        "runner-a",
		JITConfig:         secret,
		Command:           []string{"true"},
		ResultToken:       "result-token",
		CacheURL:          "http://10.0.0.1:8080/",
		CacheServiceV2:    "true",
		CacheServiceURL:   "http://10.0.0.1:8081",
		CacheRunnerToken:  "erainfra-cache-runner-v1.payload.signature",
		RegistryMirrorURL: "http://10.0.0.1:5000",
		AptMirrorURL:      "http://10.0.0.1:3142",
		GitMirror:         true,
		ShutdownOnExit:    true,
	}
	malformed := false
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/latest/api/token":
			if request.Method != http.MethodPut || request.Header.Get("X-Metadata-Token-TTL-Seconds") == "" {
				http.Error(response, "bad token request", http.StatusBadRequest)
				return
			}
			_, _ = response.Write([]byte("mmds-token"))
		case "/latest/meta-data/runner-center":
			if request.Header.Get("X-Metadata-Token") != "mmds-token" {
				http.Error(response, "unauthorized", http.StatusUnauthorized)
				return
			}
			if malformed {
				_, _ = response.Write([]byte(`{"runner_name":"runner-a","runner_jit_config":"` + secret + `","git_mirror":"yes"}`))
				return
			}
			_ = json.NewEncoder(response).Encode(want)
		default:
			http.NotFound(response, request)
		}
	}))
	defer server.Close()

	client := NewMetadataClient(server.URL, server.Client())
	metadata, err := client.Fetch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(metadata, want) {
		t.Fatalf("metadata = %#v, want %#v", metadata, want)
	}
	// The host offers each of these on its own, so none may depend on another.
	for name, alone := range map[string]Metadata{
		"cache":           {CacheURL: "http://10.0.0.1:8080/", CacheRunnerToken: "bearer"},
		"cache service":   {CacheServiceURL: "http://10.0.0.1:8081", CacheRunnerToken: "bearer"},
		"registry mirror": {RegistryMirrorURL: "http://10.0.0.1:5000"},
		"APT mirror":      {AptMirrorURL: "http://10.0.0.1:3142"},
		"Git mirror":      {GitMirror: true},
	} {
		want = alone
		want.RunnerName, want.JITConfig, want.ShutdownOnExit = "runner-a", secret, true
		if metadata, err = client.Fetch(t.Context()); err != nil || !reflect.DeepEqual(metadata, want) {
			t.Errorf("%s alone: metadata = %#v, %v, want %#v", name, metadata, err, want)
		}
	}
	malformed = true
	if _, err := client.fetchOnce(t.Context()); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("malformed metadata must fail without naming the JIT: %v", err)
	}
}

func TestMetadataClientWaitsForClaimUntilContextEnds(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		http.Error(response, "not claimed", http.StatusNotFound)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, err := NewMetadataClient(server.URL, server.Client()).Fetch(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Fetch error = %v, want context deadline", err)
	}
}

func TestMetadataValidationNeverEchoesJIT(t *testing.T) {
	metadata := Metadata{JITConfig: "must-not-leak"}
	err := metadata.Validate()
	if err == nil {
		t.Fatal("invalid metadata accepted")
	}
	if strings.Contains(err.Error(), metadata.JITConfig) {
		t.Fatalf("validation leaked JIT: %v", err)
	}
}

func TestMetadataAcceptsExperimentWithoutJIT(t *testing.T) {
	metadata := Metadata{
		Kind:        "experiment",
		RunnerName:  "experiment-a",
		Command:     []string{"node", "--version"},
		ResultToken: "result-token",
	}
	if err := metadata.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestMetadataCacheEndpointIsCheckedAtTheReadingEdge(t *testing.T) {
	valid := Metadata{RunnerName: "rc-a", JITConfig: "secret"}
	valid.CacheURL = "https://cache.internal:8080/v1"
	valid.CacheServiceV2 = "false"
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}

	// The host validated these already; the reading edge re-checks so a
	// confused MMDS value still cannot put whitespace into the runner's
	// environment.
	for _, tweak := range []func(*Metadata){
		func(m *Metadata) { m.CacheURL = "cache.internal" },
		func(m *Metadata) { m.CacheURL = "https://cache.internal/a b" },
		func(m *Metadata) { m.CacheURL = "https://" },
		func(m *Metadata) { m.CacheURL = "http://" },
		func(m *Metadata) { m.CacheURL = "https:///v1" },
		func(m *Metadata) { m.CacheServiceV2 = "True" },
	} {
		metadata := valid
		tweak(&metadata)
		if err := metadata.Validate(); err == nil {
			t.Fatalf("invalid cache endpoint accepted: %+v", metadata)
		}
	}
}

func TestMetadataClientCachesTokenAndRefreshesOn401(t *testing.T) {
	var (
		tokenReqs   int
		metaReqs    int
		curToken    = "tok-1"
		claimed     bool
		remoteAddrs = make(map[string]struct{})
	)
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		remoteAddrs[request.RemoteAddr] = struct{}{}
		switch request.URL.Path {
		case "/latest/api/token":
			tokenReqs++
			if tokenReqs > 1 {
				curToken = "tok-2"
			}
			_, _ = response.Write([]byte(curToken))
		case "/latest/meta-data/runner-center":
			metaReqs++
			if request.Header.Get("X-Metadata-Token") == "" {
				t.Error("metadata request missing X-Metadata-Token header")
			}
			if metaReqs == 5 && request.Header.Get("X-Metadata-Token") == "tok-1" {
				// Simulate token expiration/rotation on the VMM.
				http.Error(response, "unauthorized", http.StatusUnauthorized)
				return
			}
			if !claimed && metaReqs < 6 {
				http.Error(response, "not claimed", http.StatusNotFound)
				return
			}
			claimed = true
			if request.Header.Get("X-Metadata-Token") != "tok-2" {
				http.Error(response, "stale token", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(response).Encode(Metadata{
				RunnerName:     "runner-cached",
				JITConfig:      "secret-jit",
				ShutdownOnExit: true,
			})
		default:
			http.NotFound(response, request)
		}
	}))
	defer server.Close()

	client := NewMetadataClient(server.URL, server.Client())
	client.pollInterval = 5 * time.Millisecond
	metadata, err := client.Fetch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if metadata.RunnerName != "runner-cached" {
		t.Fatalf("metadata = %#v", metadata)
	}
	if tokenReqs != 2 {
		t.Fatalf("tokenReqs = %d, want 2 (1 initial cached across 404 polls + 1 refresh on 401)", tokenReqs)
	}
	if metaReqs != 6 {
		t.Fatalf("metaReqs = %d, want 6", metaReqs)
	}
	if len(remoteAddrs) != 1 {
		t.Fatalf("remoteAddrs = %v, want 1 reused keep-alive TCP connection across 404/401 polls", remoteAddrs)
	}
}
