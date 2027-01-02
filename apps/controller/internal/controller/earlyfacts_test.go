package controller

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Fanzzzd/erainfra/apps/controller/internal/cachefacts"
	"github.com/Fanzzzd/erainfra/apps/controller/internal/githubapi"
)

// hintingCache is a cache service that also holds job hints, and drops a
// runner's hint once its facts are pushed, as the real one does.
type hintingCache struct {
	fakeCache
	mu       sync.Mutex
	hints    []cachefacts.Hint
	prefixes []string
}

func (c *hintingCache) PendingHints(_ context.Context, prefixes []string) ([]cachefacts.Hint, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prefixes = prefixes
	pushed := map[string]bool{}
	for _, facts := range c.facts() {
		pushed[facts.Runner] = true
	}
	var out []cachefacts.Hint
	for _, hint := range c.hints {
		if !pushed[hint.Runner] {
			out = append(out, hint)
		}
	}
	return out, nil
}

// assignedRuns is GitHub's view: which runners each run's jobs are assigned to.
type assignedRuns struct {
	fakeRuns
	runners map[int64][]string
}

func (a assignedRuns) RunRunners(_ context.Context, _ string, runID int64) ([]string, error) {
	return a.runners[runID], nil
}

// RefExists answers like a repository with branches and no tags.
func (assignedRuns) RefExists(_ context.Context, _, ref string) (bool, error) {
	return strings.HasPrefix(ref, "heads/"), nil
}

func pushRun() githubapi.WorkflowRun {
	return githubapi.WorkflowRun{
		ID: 7, Event: "push", HeadBranch: "main", HeadSHA: "abc", Path: ".github/workflows/ci.yml",
		Repository: githubapi.Repository{ID: 1, FullName: "Fanzzzd/erainfra"},
	}
}

func runPoller(t *testing.T, cache *hintingCache, runs assignedRuns) {
	t.Helper()
	scaler, err := NewScaler(validConfig("erainfra-4vcpu-ubuntu-2404", 1), &fakeStore{}, &fakeIssuer{}, names("unused"),
		WithCachePublisher(cache, nil), WithWorkflowRuns(runs))
	if err != nil {
		t.Fatal(err)
	}
	scaler.hintPoll = 5 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	scaler.RunHintPoller(ctx, "erainfra-4vcpu-ubuntu-2404-")
	scaler.publishing.Wait()
}

// A hint GitHub confirms becomes the runner's facts, without JobStarted.
func TestConfirmedJobHintPublishesTheRunnersFacts(t *testing.T) {
	cache := &hintingCache{hints: []cachefacts.Hint{{
		Runner: "erainfra-4vcpu-ubuntu-2404-a", Repository: "Fanzzzd/erainfra", RunID: 7, RunAttempt: 1,
	}}}
	runPoller(t, cache, assignedRuns{fakeRuns: fakeRuns{run: pushRun()}, runners: map[int64][]string{7: {"erainfra-4vcpu-ubuntu-2404-a"}}})

	pushed := cache.facts()
	if len(pushed) != 1 || pushed[0].Runner != "erainfra-4vcpu-ubuntu-2404-a" || pushed[0].Repository != "Fanzzzd/erainfra" ||
		pushed[0].Ref != "refs/heads/main" {
		t.Fatalf("pushed = %#v, want the facts of erainfra-4vcpu-ubuntu-2404-a on refs/heads/main", pushed)
	}
	if len(cache.prefixes) != 1 || cache.prefixes[0] != "erainfra-4vcpu-ubuntu-2404-" {
		t.Fatalf("listed prefixes %q, want only this controller's", cache.prefixes)
	}
}

// A guest that names a run it is not assigned to gets nothing: GitHub's record
// decides, not the hint.
func TestJobHintGitHubDoesNotConfirmIsIgnored(t *testing.T) {
	cache := &hintingCache{hints: []cachefacts.Hint{{
		Runner: "erainfra-4vcpu-ubuntu-2404-liar", Repository: "Fanzzzd/erainfra", RunID: 7, RunAttempt: 1,
	}}}
	runPoller(t, cache, assignedRuns{fakeRuns: fakeRuns{run: pushRun()}, runners: map[int64][]string{7: {"erainfra-4vcpu-ubuntu-2404-a"}}})

	if pushed := cache.facts(); len(pushed) != 0 {
		t.Fatalf("pushed %#v for a runner GitHub does not assign to the run", pushed)
	}
}

// Without a cache that lists hints the poller does nothing and returns.
func TestHintPollerNeedsAHintSource(t *testing.T) {
	scaler, err := NewScaler(validConfig("erainfra-4vcpu-ubuntu-2404", 1), &fakeStore{}, &fakeIssuer{}, names("unused"),
		WithCachePublisher(&fakeCache{}, nil), WithWorkflowRuns(assignedRuns{}))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { scaler.RunHintPoller(t.Context(), "erainfra-4vcpu-ubuntu-2404-"); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the poller ran without a hint source")
	}
}

type countingAssignedRuns struct {
	fakeRuns
	mu      sync.Mutex
	runners map[int64][]string
	calls   atomic.Int64
	gate    chan struct{}
	entered chan struct{}
	enter   sync.Once
}

func (a *countingAssignedRuns) WorkflowRun(_ context.Context, _ string, runID int64) (githubapi.WorkflowRun, error) {
	run := a.run
	run.ID = runID
	return run, nil
}

func (a *countingAssignedRuns) RunRunners(ctx context.Context, _ string, runID int64) ([]string, error) {
	a.calls.Add(1)
	if a.entered != nil {
		a.enter.Do(func() { close(a.entered) })
	}
	if a.gate != nil {
		select {
		case <-a.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.runners[runID]), nil
}

func (*countingAssignedRuns) RefExists(_ context.Context, _, ref string) (bool, error) {
	return strings.HasPrefix(ref, "heads/"), nil
}

// Matrix hints for the same (repository, runID) in one poll tick share a single
// RunRunners GitHub API request regardless of repository casing.
func TestHintPollerCoalescesRunRunnersPerRun(t *testing.T) {
	cache := &hintingCache{hints: []cachefacts.Hint{
		{Runner: "erainfra-4vcpu-ubuntu-2404-a", Repository: "Fanzzzd/erainfra", RunID: 7, RunAttempt: 1},
		{Runner: "erainfra-4vcpu-ubuntu-2404-b", Repository: "fanzzzd/erainfra", RunID: 7, RunAttempt: 1},
		{Runner: "erainfra-4vcpu-ubuntu-2404-c", Repository: "Fanzzzd/erainfra", RunID: 7, RunAttempt: 1},
		{Runner: "erainfra-4vcpu-ubuntu-2404-d", Repository: "Fanzzzd/erainfra", RunID: 8, RunAttempt: 1},
		{Runner: "erainfra-4vcpu-ubuntu-2404-e", Repository: "Fanzzzd/erainfra", RunID: 8, RunAttempt: 1},
	}}
	runs := &countingAssignedRuns{
		fakeRuns: fakeRuns{run: pushRun()},
		runners: map[int64][]string{
			7: {"erainfra-4vcpu-ubuntu-2404-a", "erainfra-4vcpu-ubuntu-2404-b", "erainfra-4vcpu-ubuntu-2404-c"},
			8: {"erainfra-4vcpu-ubuntu-2404-d", "erainfra-4vcpu-ubuntu-2404-e"},
		},
	}
	scaler, err := NewScaler(validConfig("erainfra-4vcpu-ubuntu-2404", 1), &fakeStore{}, &fakeIssuer{}, names("unused"),
		WithCachePublisher(cache, nil), WithWorkflowRuns(runs))
	if err != nil {
		t.Fatal(err)
	}
	scaler.hintPoll = 5 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	scaler.RunHintPoller(ctx, "erainfra-4vcpu-ubuntu-2404-")
	scaler.publishing.Wait()

	if got := runs.calls.Load(); got != 2 {
		t.Fatalf("RunRunners calls = %d, want 2 (one per distinct run)", got)
	}
	if pushed := cache.facts(); len(pushed) != 5 {
		t.Fatalf("pushed %d facts, want 5", len(pushed))
	}
}

// A hint arriving on a later tick while RunRunners for the same (repository,
// runID) is still in flight shares that in-flight lookup instead of issuing a
// duplicate GitHub request.
func TestHintPollerCoalescesInFlightRunRunnersAcrossTicks(t *testing.T) {
	cache := &hintingCache{hints: []cachefacts.Hint{
		{Runner: "erainfra-4vcpu-ubuntu-2404-a", Repository: "Fanzzzd/erainfra", RunID: 7, RunAttempt: 1},
	}}
	runs := &countingAssignedRuns{
		fakeRuns: fakeRuns{run: pushRun()},
		runners: map[int64][]string{
			7: {"erainfra-4vcpu-ubuntu-2404-a", "erainfra-4vcpu-ubuntu-2404-b"},
		},
		gate:    make(chan struct{}),
		entered: make(chan struct{}),
	}
	scaler, err := NewScaler(validConfig("erainfra-4vcpu-ubuntu-2404", 1), &fakeStore{}, &fakeIssuer{}, names("unused"),
		WithCachePublisher(cache, nil), WithWorkflowRuns(runs))
	if err != nil {
		t.Fatal(err)
	}
	scaler.hintPoll = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		scaler.RunHintPoller(ctx, "erainfra-4vcpu-ubuntu-2404-")
	}()

	<-runs.entered
	cache.mu.Lock()
	cache.hints = append(cache.hints, cachefacts.Hint{
		Runner: "erainfra-4vcpu-ubuntu-2404-b", Repository: "Fanzzzd/erainfra", RunID: 7, RunAttempt: 1,
	})
	cache.mu.Unlock()
	// Allow at least one poll tick to observe the second hint while the first
	// RunRunners call is still blocked on runs.gate.
	time.Sleep(25 * time.Millisecond)
	close(runs.gate)

	deadline := time.Now().Add(time.Second)
	for len(cache.facts()) < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	scaler.publishing.Wait()

	if got := runs.calls.Load(); got != 1 {
		t.Fatalf("RunRunners calls = %d, want 1 shared in-flight call", got)
	}
	if pushed := cache.facts(); len(pushed) != 2 {
		t.Fatalf("pushed %d facts, want 2", len(pushed))
	}
}

// gatedRuns holds the run's job list back until the run itself has been read.
type gatedRuns struct {
	assignedRuns
	read     chan struct{}
	readOnce *sync.Once
}

func (g gatedRuns) WorkflowRun(ctx context.Context, repository string, runID int64) (githubapi.WorkflowRun, error) {
	g.readOnce.Do(func() { close(g.read) })
	return g.assignedRuns.WorkflowRun(ctx, repository, runID)
}

func (g gatedRuns) RunRunners(ctx context.Context, repository string, runID int64) ([]string, error) {
	select {
	case <-g.read:
		return g.assignedRuns.RunRunners(ctx, repository, runID)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// The run is read while GitHub is still being asked for its runners, and a
// runner GitHub does not confirm gets no facts from that reading.
func TestHintLookupsOverlapAndOnlyConfirmedRunnersGetFacts(t *testing.T) {
	cache := &hintingCache{hints: []cachefacts.Hint{
		{Runner: "erainfra-4vcpu-ubuntu-2404-a", Repository: "Fanzzzd/erainfra", RunID: 7, RunAttempt: 1},
		{Runner: "erainfra-4vcpu-ubuntu-2404-liar", Repository: "Fanzzzd/erainfra", RunID: 7, RunAttempt: 1},
	}}
	runs := gatedRuns{
		assignedRuns: assignedRuns{fakeRuns: fakeRuns{run: pushRun()}, runners: map[int64][]string{7: {"erainfra-4vcpu-ubuntu-2404-a"}}},
		read:         make(chan struct{}), readOnce: &sync.Once{},
	}
	scaler, err := NewScaler(validConfig("erainfra-4vcpu-ubuntu-2404", 1), &fakeStore{}, &fakeIssuer{}, names("unused"),
		WithCachePublisher(cache, nil), WithWorkflowRuns(runs))
	if err != nil {
		t.Fatal(err)
	}
	scaler.hintPoll = 5 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	scaler.RunHintPoller(ctx, "erainfra-4vcpu-ubuntu-2404-")
	scaler.publishing.Wait()
	if pushed := cache.facts(); len(pushed) != 1 || pushed[0].Runner != "erainfra-4vcpu-ubuntu-2404-a" {
		t.Fatalf("pushed %#v, want the facts of erainfra-4vcpu-ubuntu-2404-a once", pushed)
	}
}

// lateRuns lists no runner for a run until it has been asked misses times.
type lateRuns struct {
	assignedRuns
	misses int64
	asked  *atomic.Int64
}

func (l lateRuns) RunRunners(ctx context.Context, repository string, runID int64) ([]string, error) {
	if l.asked.Add(1) <= l.misses {
		return nil, nil
	}
	return l.assignedRuns.RunRunners(ctx, repository, runID)
}

// A runner GitHub lists a moment late is found on the next polls, and one it
// never lists is not asked about on every poll.
func TestAnUnconfirmedHintIsCheckedAgainSoonButNotForever(t *testing.T) {
	for name, tc := range map[string]struct{ misses, asked, pushed int64 }{
		"listed late":  {misses: hintQuickRetries, asked: hintQuickRetries + 1, pushed: 1},
		"never listed": {misses: 1000, asked: hintQuickRetries + 1, pushed: 0},
	} {
		t.Run(name, func(t *testing.T) {
			cache := &hintingCache{hints: []cachefacts.Hint{{
				Runner: "erainfra-4vcpu-ubuntu-2404-a", Repository: "Fanzzzd/erainfra", RunID: 7, RunAttempt: 1,
			}}}
			runs := lateRuns{
				assignedRuns: assignedRuns{fakeRuns: fakeRuns{run: pushRun()}, runners: map[int64][]string{7: {"erainfra-4vcpu-ubuntu-2404-a"}}},
				misses:       tc.misses, asked: &atomic.Int64{},
			}
			scaler, err := NewScaler(validConfig("erainfra-4vcpu-ubuntu-2404", 1), &fakeStore{}, &fakeIssuer{}, names("unused"),
				WithCachePublisher(cache, nil), WithWorkflowRuns(runs))
			if err != nil {
				t.Fatal(err)
			}
			scaler.hintPoll = 5 * time.Millisecond
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			scaler.RunHintPoller(ctx, "erainfra-4vcpu-ubuntu-2404-")
			scaler.publishing.Wait()
			if got := runs.asked.Load(); got != tc.asked {
				t.Errorf("asked GitHub %d times, want %d", got, tc.asked)
			}
			if got := int64(len(cache.facts())); got != tc.pushed {
				t.Errorf("pushed facts %d times, want %d", got, tc.pushed)
			}
		})
	}
}
