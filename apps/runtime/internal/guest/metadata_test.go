package guest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMetadataClientUsesMMDSv2WithoutLeakingJIT(t *testing.T) {
	const secret = "single-use-jit"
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
			_ = json.NewEncoder(response).Encode(Metadata{
				RunnerName:     "runner-a",
				JITConfig:      secret,
				ShutdownOnExit: true,
			})
		default:
			http.NotFound(response, request)
		}
	}))
	defer server.Close()

	metadata, err := NewMetadataClient(server.URL, server.Client()).Fetch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if metadata.RunnerName != "runner-a" || metadata.JITConfig != secret {
		t.Fatalf("metadata = %#v", metadata)
	}
	if strings.Contains(errString(err), secret) {
		t.Fatal("JIT leaked into an error")
	}
}

func TestMetadataCarriesTheRunnerBearer(t *testing.T) {
	const bearer = "erainfra-cache-runner-v1.payload.signature"
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/latest/api/token":
			_, _ = response.Write([]byte("mmds-token"))
		case "/latest/meta-data/runner-center":
			_ = json.NewEncoder(response).Encode(Metadata{
				RunnerName:       "runner-a",
				JITConfig:        "jit",
				CacheRunnerToken: bearer,
				ShutdownOnExit:   true,
			})
		default:
			http.NotFound(response, request)
		}
	}))
	defer server.Close()

	metadata, err := NewMetadataClient(server.URL, server.Client()).Fetch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if metadata.CacheRunnerToken != bearer {
		t.Fatalf("cache_runner_token = %q, want %q", metadata.CacheRunnerToken, bearer)
	}
	if err := metadata.Validate(); err != nil {
		t.Fatalf("a bearer-carrying metadata failed validation: %v", err)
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

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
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
