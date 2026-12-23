// Package cachefacts publishes a job's identity to the erainfra cache service so
// the service can scope that runner's cache requests to the job's repository.
//
// A runner's VM boots before its repository is known: the JIT runner is
// repo-agnostic and only learns its job once GitHub claims it. So the cache
// bearer names only the runner, and the repository — with the read-versus-write
// decision that depends on the event and head repository — reaches the service
// out of band, here, at JobStarted. The service authenticates this push by an
// HMAC of the request body under a key it shares with the controller: a job,
// which never holds the key, cannot forge one.
package cachefacts

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Fanzzzd/erainfra/apps/controller/internal/httpclient"
)

// factsPath and adminHeader mirror the cache service's admin endpoint. They are a
// cross-service contract rather than an import because the controller and the
// cache service are separate programs that share only this HTTP shape and the
// signing key — the service's handler lives in an internal package the controller
// cannot reach.
const (
	factsPath   = "/_erainfra-cache-admin/facts"
	hintsPath   = "/_erainfra-cache-admin/job-hints"
	adminHeader = "X-Erainfra-Cache-Admin"
)

// MinSigningKeyLen mirrors the cache service's own minimum. A key shorter than
// this is refused at construction rather than used, so a misconfiguration fails
// here instead of at the first push — or worse, signs with a weak key.
const MinSigningKeyLen = 32

// Facts is a job's identity as the controller learns it at JobStarted: which
// runner is about to run the job, and the GitHub facts the cache service scopes
// that runner's requests from.
type Facts struct {
	Runner     string
	Repository string
	// RepositoryID is GitHub's ID for Repository. It tells apart repositories
	// that had the same name at different times. The cache service refuses
	// facts without it unless they grant nothing, as cold facts do.
	RepositoryID   int64
	HeadRepository string
	Event          string
	Ref            string
	BaseRef        string
	DefaultBranch  string
	Attempt        string
}

// request is the JSON the cache service's registerFactsRequest decodes. The field
// names and their omitempty-ness match it exactly: the body is signed, so both
// sides must serialize the same bytes.
type request struct {
	Runner         string `json:"runner"`
	Repository     string `json:"repository"`
	RepositoryID   int64  `json:"repositoryId,omitempty"`
	HeadRepository string `json:"headRepository,omitempty"`
	Event          string `json:"event,omitempty"`
	Ref            string `json:"ref"`
	BaseRef        string `json:"baseRef,omitempty"`
	DefaultBranch  string `json:"defaultBranch,omitempty"`
	Attempt        string `json:"attempt,omitempty"`
	ExpiresUnix    int64  `json:"expiresUnix"`
}

// Client publishes facts to one cache service.
type Client struct {
	baseURL    string
	signingKey []byte
	ttl        time.Duration
	http       *http.Client
	now        func() time.Time
}

// New builds a client that signs each push with signingKey and gives every pushed
// entry a lifetime of ttl. baseURL is the cache service's address; ttl must
// outlive the longest job whose cache should keep working, because the service
// evicts the facts when it lapses and every later request reads as a cold miss.
func New(baseURL string, signingKey []byte, ttl time.Duration) (*Client, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil, errors.New("cache facts base URL is required")
	}
	if len(signingKey) < MinSigningKeyLen {
		return nil, fmt.Errorf("cache signing key must be at least %d bytes", MinSigningKeyLen)
	}
	if ttl <= 0 {
		return nil, errors.New("cache facts ttl must be positive")
	}
	return &Client{
		baseURL:    baseURL,
		signingKey: append([]byte(nil), signingKey...),
		ttl:        ttl,
		http:       httpclient.New(10 * time.Second),
		now:        time.Now,
	}, nil
}

// Push registers a runner's facts. The entry expires ttl from now, which the
// service uses to evict it; the controller does not delete it, because a runner
// name is never reused and the VM is gone once the job ends.
func (c *Client) Push(ctx context.Context, facts Facts) error {
	body, err := json.Marshal(request{
		Runner:         facts.Runner,
		Repository:     facts.Repository,
		RepositoryID:   facts.RepositoryID,
		HeadRepository: facts.HeadRepository,
		Event:          facts.Event,
		Ref:            facts.Ref,
		BaseRef:        facts.BaseRef,
		DefaultBranch:  facts.DefaultBranch,
		Attempt:        facts.Attempt,
		ExpiresUnix:    c.now().Add(c.ttl).Unix(),
	})
	if err != nil {
		return fmt.Errorf("encode cache facts: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+factsPath, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build cache facts request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(adminHeader, c.sign(body))

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("push cache facts: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	// Drain a bounded amount so the keep-alive connection can be reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode != http.StatusNoContent {
		return &StatusError{Code: resp.StatusCode}
	}
	return nil
}

// StatusError is a push the cache service answered with something other than
// 204.
type StatusError struct {
	Code int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("cache facts push returned %d", e.Code)
}

// Retryable reports whether a failed push is worth sending again. A transport
// failure or a 5xx is the service restarting, overloaded, or unable to make the
// facts durable yet, all of which pass; a 4xx is a wrong signing key or facts the
// service will never accept, which sending again cannot fix. 408 and 429 are the
// two 4xx answers that do mean "later".
func Retryable(err error) bool {
	if err == nil {
		return false
	}
	var status *StatusError
	if !errors.As(err, &status) {
		return true
	}
	return status.Code >= 500 || status.Code == http.StatusRequestTimeout || status.Code == http.StatusTooManyRequests
}

// sign is the same HMAC the cache service checks: sha256 of the exact body under
// the shared key, hex encoded.
func (c *Client) sign(body []byte) string {
	mac := hmac.New(sha256.New, c.signingKey)
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// Hint is a runner's own claim about the workflow run it executes, as the cache
// service received it from the guest. It is untrusted: it only says which run
// to check with GitHub.
type Hint struct {
	Runner     string `json:"runner"`
	Repository string `json:"repository"`
	RunID      int64  `json:"runID"`
	RunAttempt int64  `json:"runAttempt"`
}

// PendingHints lists the hints of runners whose names start with one of
// prefixes and whose facts the service does not have yet.
func (c *Client) PendingHints(ctx context.Context, prefixes []string) ([]Hint, error) {
	body, err := json.Marshal(struct {
		NowUnix        int64    `json:"nowUnix"`
		RunnerPrefixes []string `json:"runnerPrefixes"`
	}{NowUnix: c.now().Unix(), RunnerPrefixes: prefixes})
	if err != nil {
		return nil, fmt.Errorf("encode job hints request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+hintsPath, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build job hints request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(adminHeader, c.sign(body))
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list job hints: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, &StatusError{Code: resp.StatusCode}
	}
	var out struct {
		Hints []Hint `json:"hints"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode job hints: %w", err)
	}
	return out.Hints, nil
}
