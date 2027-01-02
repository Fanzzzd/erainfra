package guest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Fanzzzd/erainfra/apps/runtime/internal/aptmirror"
	"github.com/Fanzzzd/erainfra/apps/runtime/internal/registrymirror"
)

const (
	maxMetadataBytes = 1 << 20
	// Local Firecracker MMDS is served in memory by the VMM with zero network
	// or disk I/O, so a short steady poll keeps warm-claim pickup around 12-25ms
	// instead of backing off to multi-second idle waits.
	defaultMetadataPollInterval = 25 * time.Millisecond
	mmdsTokenTTLSeconds         = 900
	mmdsTokenTTL                = mmdsTokenTTLSeconds * time.Second
	mmdsTokenRefreshMargin      = 60 * time.Second
)

type Metadata struct {
	Kind           string   `json:"kind"`
	RunnerName     string   `json:"runner_name"`
	JITConfig      string   `json:"runner_jit_config"`
	Command        []string `json:"experiment_command"`
	ResultToken    string   `json:"result_token"`
	CacheURL       string   `json:"cache_url"`
	CacheServiceV2 string   `json:"cache_service_v2"`
	// CacheServiceURL is where the in-guest interceptor forwards CacheService
	// requests. Empty means no cache; the guest runs exactly as before.
	CacheServiceURL string `json:"cache_service_url,omitempty"`
	// CacheRunnerToken is the runner-auth bearer the in-guest cache interceptor
	// presents to the cache service. Empty means no cache; the guest runs exactly
	// as it did before the cache existed.
	CacheRunnerToken string `json:"cache_runner_token,omitempty"`
	// RegistryMirrorURL is the host-side pull-through mirror for Docker Hub
	// that the guest writes into dockerd's registry-mirrors and BuildKit's
	// default configuration. Empty means no mirror; pulls go to Docker Hub.
	RegistryMirrorURL string `json:"registry_mirror_url,omitempty"`
	// AptMirrorURL is the host-side apt HTTP proxy the guest points apt at
	// through a fail-open probe. Empty means no mirror; apt fetches from the
	// sources the image names.
	AptMirrorURL string `json:"apt_mirror_url,omitempty"`
	// GitMirror turns on the git checkout mirror, which keeps its seeds in the
	// cache service at CacheServiceURL. False leaves the job's git exactly as
	// it is on a guest without one.
	GitMirror bool `json:"git_mirror,omitempty"`
	// LogRelay uploads the job's step logs to GitHub in parallel. It works in
	// the cache redirect, so it needs CacheServiceURL too. False leaves the
	// runner's uploads as they are.
	LogRelay       bool `json:"log_relay,omitempty"`
	ShutdownOnExit bool `json:"shutdown_on_exit"`
}

func (m Metadata) Validate() error {
	if m.RunnerName == "" {
		return errors.New("runner_name is required")
	}
	switch m.Kind {
	case "", "ci":
		if m.JITConfig == "" {
			return errors.New("runner_jit_config is required for CI")
		}
	case "experiment":
		if len(m.Command) == 0 || len(m.Command) > 32 || m.ResultToken == "" {
			return errors.New("experiment command and result token are required")
		}
	default:
		return errors.New("unknown runner kind")
	}
	// The host already validated these against provision-docker.sh's rules;
	// re-checking at the reading edge means a compromised or confused MMDS
	// value still cannot smuggle whitespace into the runner's environment.
	if m.CacheURL != "" {
		if !strings.HasPrefix(m.CacheURL, "http://") &&
			!strings.HasPrefix(m.CacheURL, "https://") {
			return errors.New("cache_url must be an absolute http(s) URL")
		}
		_, rest, _ := strings.Cut(m.CacheURL, "://")
		if host, _, _ := strings.Cut(rest, "/"); host == "" {
			return errors.New("cache_url must name a host")
		}
	}
	for _, r := range m.CacheURL {
		if r <= ' ' || r == 0x7f {
			return errors.New("cache_url must not contain whitespace or control characters")
		}
	}
	switch m.CacheServiceV2 {
	case "", "true", "false":
	default:
		return errors.New(`cache_service_v2 must be exactly "true" or "false"`)
	}
	// Checked again here because it is written into daemon.json, and a value
	// dockerd rejects there keeps dockerd from starting after its next restart.
	if m.RegistryMirrorURL != "" {
		if err := registrymirror.Validate(m.RegistryMirrorURL); err != nil {
			return fmt.Errorf("registry_mirror_url: %w", err)
		}
	}
	// Checked again here because its host is written into a shell script.
	if m.AptMirrorURL != "" {
		if err := aptmirror.Validate(m.AptMirrorURL); err != nil {
			return fmt.Errorf("apt_mirror_url: %w", err)
		}
	}
	return nil
}

type MetadataClient struct {
	baseURL      string
	client       *http.Client
	pollInterval time.Duration
	now          func() time.Time

	tokenMu        sync.Mutex
	token          string
	tokenExpiresAt time.Time
}

func NewMetadataClient(baseURL string, client *http.Client) *MetadataClient {
	if client == nil {
		client = &http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{Proxy: nil},
		}
	}
	return &MetadataClient{
		baseURL:      baseURL,
		client:       client,
		pollInterval: defaultMetadataPollInterval,
		now:          time.Now,
	}
}

func (c *MetadataClient) Fetch(ctx context.Context) (Metadata, error) {
	poll := c.pollInterval
	if poll <= 0 {
		poll = defaultMetadataPollInterval
	}
	timer := time.NewTimer(poll)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()

	for {
		metadata, err := c.fetchOnce(ctx)
		if err == nil {
			return metadata, nil
		}
		timer.Reset(poll)
		select {
		case <-ctx.Done():
			return Metadata{}, ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *MetadataClient) fetchOnce(ctx context.Context) (Metadata, error) {
	token, err := c.getToken(ctx, false)
	if err != nil {
		return Metadata{}, err
	}
	payload, statusCode, err := c.fetchMetadataWithToken(ctx, token)
	if err != nil && statusCode == http.StatusUnauthorized {
		// Token expired or rotated on the VMM side: refresh once immediately
		// while preserving strict MMDSv2 token authentication (no v1 fallback).
		token, err = c.getToken(ctx, true)
		if err != nil {
			return Metadata{}, err
		}
		payload, _, err = c.fetchMetadataWithToken(ctx, token)
	}
	if err != nil {
		return Metadata{}, err
	}

	var metadata Metadata
	if err := json.Unmarshal(payload, &metadata); err != nil {
		return Metadata{}, fmt.Errorf("decode MMDS metadata: %w", err)
	}
	if err := metadata.Validate(); err != nil {
		return Metadata{}, fmt.Errorf("validate MMDS metadata: %w", err)
	}
	return metadata, nil
}

func (c *MetadataClient) getToken(ctx context.Context, forceRefresh bool) (string, error) {
	now := c.now
	if now == nil {
		now = time.Now
	}
	currentTime := now()
	c.tokenMu.Lock()
	if !forceRefresh && c.token != "" && currentTime.Add(mmdsTokenRefreshMargin).Before(c.tokenExpiresAt) {
		token := c.token
		c.tokenMu.Unlock()
		return token, nil
	}
	c.tokenMu.Unlock()

	tokenRequest, err := http.NewRequestWithContext(ctx, http.MethodPut, c.baseURL+"/latest/api/token", nil)
	if err != nil {
		return "", fmt.Errorf("create MMDS token request: %w", err)
	}
	tokenRequest.Header.Set("X-Metadata-Token-TTL-Seconds", fmt.Sprintf("%d", mmdsTokenTTLSeconds))
	tokenResponse, err := c.client.Do(tokenRequest)
	if err != nil {
		return "", fmt.Errorf("request MMDS token: %w", err)
	}
	rawToken, err := readResponse(tokenResponse, http.StatusOK)
	if err != nil {
		return "", fmt.Errorf("read MMDS token: %w", err)
	}
	token := string(rawToken)
	c.tokenMu.Lock()
	c.token = token
	c.tokenExpiresAt = now().Add(mmdsTokenTTL)
	c.tokenMu.Unlock()
	return token, nil
}

func (c *MetadataClient) fetchMetadataWithToken(ctx context.Context, token string) ([]byte, int, error) {
	metadataRequest, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		c.baseURL+"/latest/meta-data/runner-center",
		nil,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("create MMDS metadata request: %w", err)
	}
	metadataRequest.Header.Set("Accept", "application/json")
	metadataRequest.Header.Set("X-Metadata-Token", token)
	metadataResponse, err := c.client.Do(metadataRequest)
	if err != nil {
		return nil, 0, fmt.Errorf("request MMDS metadata: %w", err)
	}
	statusCode := metadataResponse.StatusCode
	payload, err := readResponse(metadataResponse, http.StatusOK)
	if err != nil {
		return nil, statusCode, fmt.Errorf("read MMDS metadata: %w", err)
	}
	return payload, statusCode, nil
}

func readResponse(response *http.Response, expectedStatus int) ([]byte, error) {
	defer response.Body.Close() //nolint:errcheck // read-only body; a close error loses nothing
	if response.StatusCode != expectedStatus {
		// Drain short error bodies (such as 404 while parked) so net/http
		// reuses the keep-alive TCP connection across 25ms polls.
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
		return nil, fmt.Errorf("unexpected HTTP status %d", response.StatusCode)
	}
	payload, err := io.ReadAll(io.LimitReader(response.Body, maxMetadataBytes+1))
	if err != nil {
		return nil, err
	}
	if len(payload) > maxMetadataBytes {
		return nil, errors.New("MMDS response exceeded 1 MiB")
	}
	return payload, nil
}
