package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Fanzzzd/erainfra/apps/controller/internal/cachefacts"
	"github.com/Fanzzzd/erainfra/apps/controller/internal/fleet"
	"github.com/actions/scaleset"
)

type fakeCache struct {
	mu     sync.Mutex
	pushed []cachefacts.Facts
	err    error
	// errs, when set, answers the pushes in order; past its end, err answers.
	errs []error
}

func (f *fakeCache) Push(_ context.Context, facts cachefacts.Facts) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pushed = append(f.pushed, facts)
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		return err
	}
	return f.err
}

func (f *fakeCache) facts() []cachefacts.Facts {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]cachefacts.Facts(nil), f.pushed...)
}

type fakeStore struct {
	mu             sync.Mutex
	active         []fleet.Attempt
	cleanups       []fleet.RunnerCleanup
	cleaned        []fleet.RunnerCleanup
	created        []fleet.NewAttempt
	cancelled      []string
	started        []fleet.JobStarted
	completed      []fleet.JobCompleted
	createError    error
	cancelError    error
	startedError   error
	completedError error
}

func (f *fakeStore) RegisterProfile(context.Context, fleet.ProfileSpec) error { return nil }

func (f *fakeStore) ListActiveAttempts(context.Context, string) ([]fleet.Attempt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fleet.Attempt(nil), f.active...), nil
}

func (f *fakeStore) ListRunnerCleanups(context.Context, string) ([]fleet.RunnerCleanup, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fleet.RunnerCleanup(nil), f.cleanups...), nil
}

func (f *fakeStore) CompleteRunnerCleanup(
	_ context.Context,
	_ string,
	cleanup fleet.RunnerCleanup,
) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleaned = append(f.cleaned, cleanup)
	return nil
}

func (f *fakeStore) CreateAttempt(_ context.Context, attempt fleet.NewAttempt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createError != nil {
		return f.createError
	}
	f.created = append(f.created, attempt)
	f.active = append(f.active, fleet.Attempt{
		RunnerName: attempt.RunnerName,
		RunnerID:   attempt.RunnerID,
		State:      fleet.AttemptPending,
		CreatedAt:  time.Now(),
	})
	return nil
}

func (f *fakeStore) CancelAttempt(_ context.Context, _, runnerName, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cancelError != nil {
		return f.cancelError
	}
	f.cancelled = append(f.cancelled, runnerName)
	return nil
}

func (f *fakeStore) MarkJobStarted(_ context.Context, event fleet.JobStarted) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, event)
	return f.startedError
}

// startedEvents returns the MarkJobStarted calls so far: the first send of each
// job, which carries no head branch, when first is true, and the head-branch
// sends otherwise.
func (f *fakeStore) startedEvents(first bool) []fleet.JobStarted {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fleet.JobStarted
	for _, event := range f.started {
		if (event.HeadBranch == "") == first {
			out = append(out, event)
		}
	}
	return out
}

func (f *fakeStore) MarkJobCompleted(_ context.Context, event fleet.JobCompleted) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completed = append(f.completed, event)
	return f.completedError
}

type fakeIssuer struct {
	mu          sync.Mutex
	nextID      int64
	generated   []string
	removed     []int64
	generateErr error
	removeErr   error
}

func (f *fakeIssuer) GenerateJIT(_ context.Context, runnerName string) (JITConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.generateErr != nil {
		return JITConfig{}, f.generateErr
	}
	f.nextID++
	f.generated = append(f.generated, runnerName)
	return JITConfig{RunnerID: f.nextID, EncodedJITConfig: "secret-for-" + runnerName}, nil
}

func (f *fakeIssuer) RemoveRunner(_ context.Context, runnerID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, runnerID)
	return f.removeErr
}

func names(values ...string) func() (string, error) {
	var mu sync.Mutex
	index := 0
	return func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		value := values[index]
		index++
		return value, nil
	}
}

func validConfig(profile string, maxRunners int) Config {
	return Config{
		Profile:      profile,
		Executor:     "firecracker",
		ImageRelease: "ghcr.io/fanzzzd/runner@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		VCPUs:        2,
		MemoryMiB:    4096,
		MaxRunners:   maxRunners,
	}
}

func TestScalerReconcilesDesiredCountDurably(t *testing.T) {
	store := &fakeStore{}
	issuer := &fakeIssuer{nextID: 40}
	scaler, err := NewScaler(
		validConfig("erainfra-4vcpu-ubuntu-2404", 4),
		store,
		issuer,
		names("erainfra-4vcpu-ubuntu-2404-a", "erainfra-4vcpu-ubuntu-2404-b"),
	)
	if err != nil {
		t.Fatal(err)
	}

	actual, err := scaler.HandleDesiredRunnerCount(t.Context(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if actual != 2 {
		t.Fatalf("actual runners = %d, want 2", actual)
	}
	generated := slices.Clone(issuer.generated)
	slices.Sort(generated)
	if !reflect.DeepEqual(generated, []string{"erainfra-4vcpu-ubuntu-2404-a", "erainfra-4vcpu-ubuntu-2404-b"}) {
		t.Fatalf("generated runners = %v", issuer.generated)
	}
	if len(store.created) != 2 {
		t.Fatalf("created attempts = %d, want 2", len(store.created))
	}
	for _, attempt := range store.created {
		if attempt.EncodedJITConfig != "secret-for-"+attempt.RunnerName {
			t.Fatalf("JIT configuration for %q = %q", attempt.RunnerName, attempt.EncodedJITConfig)
		}
	}
}

func TestScalerDeletesAbandonedRunnersBeforeReplacingCapacity(t *testing.T) {
	cleanup := fleet.RunnerCleanup{RunnerName: "abandoned", RunnerID: 39}
	store := &fakeStore{cleanups: []fleet.RunnerCleanup{cleanup}}
	issuer := &fakeIssuer{nextID: 40}
	scaler, err := NewScaler(
		validConfig("erainfra-4vcpu-ubuntu-2404", 1),
		store,
		issuer,
		names("replacement"),
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := scaler.HandleDesiredRunnerCount(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(issuer.removed, []int64{39}) {
		t.Fatalf("removed = %v, want abandoned runner", issuer.removed)
	}
	if !reflect.DeepEqual(store.cleaned, []fleet.RunnerCleanup{cleanup}) {
		t.Fatalf("completed cleanups = %#v", store.cleaned)
	}
	if len(store.created) != 1 || store.created[0].RunnerName != "replacement" {
		t.Fatalf("created replacement = %#v", store.created)
	}
}

func TestScalerCapsDemandAndKeepsRunningAttempts(t *testing.T) {
	base := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{active: []fleet.Attempt{
		{RunnerName: "running", RunnerID: 1, State: fleet.AttemptRunning, CreatedAt: base},
		{RunnerName: "old-idle", RunnerID: 2, State: fleet.AttemptReady, CreatedAt: base.Add(time.Minute)},
		{RunnerName: "new-idle", RunnerID: 3, State: fleet.AttemptPending, CreatedAt: base.Add(2 * time.Minute)},
	}}
	issuer := &fakeIssuer{}
	scaler, err := NewScaler(
		func() Config {
			config := validConfig("erainfra-2vcpu-macos-15", 2)
			config.Executor = "tart"
			return config
		}(),
		store,
		issuer,
		names("unused"),
	)
	if err != nil {
		t.Fatal(err)
	}

	actual, err := scaler.HandleDesiredRunnerCount(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if actual != 1 {
		t.Fatalf("actual runners = %d, want 1", actual)
	}
	cancelled := slices.Clone(store.cancelled)
	slices.Sort(cancelled)
	if !reflect.DeepEqual(cancelled, []string{"new-idle", "old-idle"}) {
		t.Fatalf("cancelled = %v, want newest idle attempts", store.cancelled)
	}
	removed := slices.Clone(issuer.removed)
	slices.Sort(removed)
	if !reflect.DeepEqual(removed, []int64{2, 3}) {
		t.Fatalf("removed runner ids = %v", issuer.removed)
	}
}

func TestScalerCompensatesFailedAttemptCreation(t *testing.T) {
	store := &fakeStore{createError: errors.New("control plane unavailable")}
	issuer := &fakeIssuer{nextID: 80}
	scaler, err := NewScaler(
		validConfig("erainfra-4vcpu-ubuntu-2404", 1),
		store,
		issuer,
		names("erainfra-4vcpu-ubuntu-2404-orphan"),
	)
	if err != nil {
		t.Fatal(err)
	}

	_, err = scaler.HandleDesiredRunnerCount(t.Context(), 1)
	if err == nil || !strings.Contains(err.Error(), "create attempt") {
		t.Fatalf("error = %v, want create attempt failure", err)
	}
	if !reflect.DeepEqual(issuer.removed, []int64{81}) {
		t.Fatalf("removed runner ids = %v, want orphan cleanup", issuer.removed)
	}
	if strings.Contains(err.Error(), "secret-for") {
		t.Fatal("error leaked the JIT configuration")
	}
}

func TestScalerMapsLifecycleMessages(t *testing.T) {
	store := &fakeStore{}
	scaler, err := NewScaler(
		validConfig("erainfra-4vcpu-ubuntu-2404", 1),
		store,
		&fakeIssuer{},
		names("unused"),
	)
	if err != nil {
		t.Fatal(err)
	}
	queueTime := time.Date(2026, 8, 10, 12, 1, 0, 0, time.UTC)
	finishedAt := queueTime.Add(3 * time.Minute)

	err = scaler.HandleJobStarted(t.Context(), &scaleset.JobStarted{
		RunnerName: "erainfra-4vcpu-ubuntu-2404-a",
		JobMessageBase: scaleset.JobMessageBase{
			RunnerRequestID: 7,
			RepositoryName:  "erainfra",
			OwnerName:       "Fanzzzd",
			JobID:           "job-1",
			JobWorkflowRef:  "Fanzzzd/erainfra/.github/workflows/ci.yml@refs/heads/main",
			JobDisplayName:  "check",
			WorkflowRunID:   99,
			EventName:       "pull_request",
			QueueTime:       queueTime,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = scaler.HandleJobCompleted(t.Context(), &scaleset.JobCompleted{
		RunnerName: "erainfra-4vcpu-ubuntu-2404-a",
		Result:     "succeeded",
		JobMessageBase: scaleset.JobMessageBase{
			RunnerRequestID: 7,
			JobID:           "job-1",
			FinishTime:      finishedAt,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if started := store.startedEvents(true); len(started) != 1 || started[0].Repository != "erainfra" {
		t.Fatalf("started events = %#v", started)
	}
	if len(store.completed) != 1 || store.completed[0].FinishedAt != finishedAt {
		t.Fatalf("completed events = %#v", store.completed)
	}
}

// With no GitHub API to read the workflow run from, the controller cannot tell a
// job's real ref from the ref of the workflow file it came from, so it publishes
// read-only facts with nothing to read rather than trusting the workflow ref.
func TestScalerPublishesColdCacheFactsWithoutGitHub(t *testing.T) {
	cache := &fakeCache{}
	scaler, err := NewScaler(
		validConfig("erainfra-4vcpu-ubuntu-2404", 1),
		&fakeStore{},
		&fakeIssuer{},
		names("unused"),
		WithCachePublisher(cache, nil),
	)
	if err != nil {
		t.Fatal(err)
	}

	err = scaler.HandleJobStarted(t.Context(), &scaleset.JobStarted{
		RunnerName: "erainfra-4vcpu-ubuntu-2404-a",
		JobMessageBase: scaleset.JobMessageBase{
			RepositoryName: "erainfra",
			OwnerName:      "Fanzzzd",
			JobWorkflowRef: "Fanzzzd/erainfra/.github/workflows/ci.yml@refs/heads/main",
			EventName:      "push",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	scaler.publishing.Wait()

	want := cachefacts.Facts{
		Runner:         "erainfra-4vcpu-ubuntu-2404-a",
		Repository:     "Fanzzzd/erainfra",
		HeadRepository: unverifiedHeadRepository,
		Event:          "push",
		Ref:            unresolvedRef,
	}
	if pushed := cache.facts(); len(pushed) != 1 || pushed[0] != want {
		t.Fatalf("pushed facts = %#v, want one %#v", pushed, want)
	}
}

// The cache is an optimization: a publish that fails is logged, but the job start
// is still recorded, because the fleet accounting must not depend on the cache.
func TestScalerToleratesCacheFactsFailure(t *testing.T) {
	cache := &fakeCache{err: errors.New("cache down")}
	store := &fakeStore{}
	scaler, err := NewScaler(
		validConfig("erainfra-4vcpu-ubuntu-2404", 1),
		store,
		&fakeIssuer{},
		names("unused"),
		WithCachePublisher(cache, nil),
	)
	if err != nil {
		t.Fatal(err)
	}
	scaler.cacheRetry = retryPolicy{first: time.Millisecond, ceiling: time.Millisecond, window: 20 * time.Millisecond}

	err = scaler.HandleJobStarted(t.Context(), &scaleset.JobStarted{
		RunnerName: "erainfra-4vcpu-ubuntu-2404-a",
		JobMessageBase: scaleset.JobMessageBase{
			RepositoryName: "erainfra",
			OwnerName:      "Fanzzzd",
			JobWorkflowRef: "Fanzzzd/erainfra/.github/workflows/ci.yml@refs/heads/main",
			EventName:      "push",
		},
	})
	if err != nil {
		t.Fatalf("a cache publish failure failed the job: %v", err)
	}
	scaler.publishing.Wait()
	if started := store.startedEvents(true); len(started) != 1 {
		t.Fatalf("job start was not recorded despite cache failure: %#v", started)
	}
}

// startJobWithCache runs one JobStarted through a Scaler publishing to cache with
// a fast retry policy, and waits for the publish to finish.
func startJobWithCache(t *testing.T, cache *fakeCache, retry retryPolicy) {
	t.Helper()
	scaler, err := NewScaler(validConfig("erainfra-4vcpu-ubuntu-2404", 1), &fakeStore{}, &fakeIssuer{}, names("unused"),
		WithCachePublisher(cache, nil))
	if err != nil {
		t.Fatal(err)
	}
	scaler.cacheRetry = retry
	err = scaler.HandleJobStarted(t.Context(), &scaleset.JobStarted{
		RunnerName:     "erainfra-4vcpu-ubuntu-2404-a",
		JobMessageBase: scaleset.JobMessageBase{RepositoryName: "erainfra", OwnerName: "Fanzzzd", EventName: "push"},
	})
	if err != nil {
		t.Fatal(err)
	}
	scaler.publishing.Wait()
}

// The controller sends a job's facts once. A push the cache service could not
// take, because it was restarting or could not make the facts durable, is sent
// again until it lands, or that job's cache requests are refused until it ends.
func TestScalerRetriesACacheFactsPushTheServiceCouldNotTake(t *testing.T) {
	cache := &fakeCache{errs: []error{
		errors.New("connection refused"),
		&cachefacts.StatusError{Code: 503},
	}}
	startJobWithCache(t, cache, retryPolicy{first: time.Millisecond, ceiling: 2 * time.Millisecond, window: time.Minute})
	if pushed := cache.facts(); len(pushed) != 3 {
		t.Fatalf("pushes = %d, want 3 (two failures, then the one that landed)", len(pushed))
	}
}

// A refusal sending again cannot fix (a wrong signing key, facts the service will
// never accept) is not retried.
func TestScalerDoesNotRetryAPermanentCacheFactsRefusal(t *testing.T) {
	cache := &fakeCache{err: &cachefacts.StatusError{Code: 401}}
	startJobWithCache(t, cache, retryPolicy{first: time.Millisecond, ceiling: time.Millisecond, window: time.Minute})
	if pushed := cache.facts(); len(pushed) != 1 {
		t.Fatalf("pushes = %d, want 1", len(pushed))
	}
}

// Retrying is bounded: a service that stays down is given up on when the window
// closes.
func TestScalerGivesUpOnCacheFactsWhenTheWindowCloses(t *testing.T) {
	cache := &fakeCache{err: &cachefacts.StatusError{Code: 503}}
	started := time.Now()
	startJobWithCache(t, cache, retryPolicy{first: time.Millisecond, ceiling: 5 * time.Millisecond, window: 50 * time.Millisecond})
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("publish took %s; the retry window did not bound it", elapsed)
	}
	if pushed := cache.facts(); len(pushed) < 2 {
		t.Fatalf("pushes = %d, want retries before giving up", len(pushed))
	}
}

func TestScalerRejectsUnsafeConfiguration(t *testing.T) {
	missingProfile := validConfig("erainfra-4vcpu-ubuntu-2404", 1)
	missingProfile.Profile = ""
	negativeMinimum := validConfig("erainfra-4vcpu-ubuntu-2404", 1)
	negativeMinimum.MinRunners = -1
	badBounds := validConfig("erainfra-4vcpu-ubuntu-2404", 1)
	badBounds.MinRunners = 2
	zeroMaximum := validConfig("erainfra-4vcpu-ubuntu-2404", 0)
	tests := []Config{missingProfile, negativeMinimum, badBounds, zeroMaximum}
	for _, config := range tests {
		if _, err := NewScaler(config, &fakeStore{}, &fakeIssuer{}, names("unused")); err == nil {
			t.Fatalf("NewScaler(%+v) succeeded", config)
		}
	}
}

// GitHub reports a job cancelled before any Runner took it with an empty runner name. The
// controller has nothing to record for it and must keep listening rather than fail the message.
func TestScalerSkipsAJobCompletedThatNoRunnerTook(t *testing.T) {
	store := &fakeStore{}
	scaler, err := NewScaler(
		validConfig("erainfra-canary-4vcpu-ubuntu-2404", 1),
		store,
		&fakeIssuer{},
		names("unused"),
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, runner := range []string{"", "  "} {
		err = scaler.HandleJobCompleted(t.Context(), &scaleset.JobCompleted{
			RunnerName:     runner,
			Result:         "canceled",
			JobMessageBase: scaleset.JobMessageBase{JobID: "dd0c1369-92a5-5ff3-9d83-859d6a7ccc8d"},
		})
		if err != nil {
			t.Fatalf("runner %q: error = %v, want the message skipped", runner, err)
		}
	}
	if len(store.completed) != 0 {
		t.Fatalf("completed events = %#v, want none sent", store.completed)
	}
}

type concurrencyTracker struct {
	inFlight atomic.Int64
	peak     atomic.Int64
}

func (c *concurrencyTracker) enter() {
	cur := c.inFlight.Add(1)
	for {
		old := c.peak.Load()
		if cur <= old || c.peak.CompareAndSwap(old, cur) {
			return
		}
	}
}

func (c *concurrencyTracker) leave() {
	c.inFlight.Add(-1)
}

type concurrentStore struct {
	*fakeStore
	delay          time.Duration
	tracker        *concurrencyTracker
	cleanupsDone   atomic.Int64
	cleanupsWanted int64
	orderViolated  atomic.Bool
	failCreateName string
}

func (s *concurrentStore) CompleteRunnerCleanup(ctx context.Context, profile string, cleanup fleet.RunnerCleanup) error {
	s.tracker.enter()
	defer s.tracker.leave()
	time.Sleep(s.delay)
	err := s.fakeStore.CompleteRunnerCleanup(ctx, profile, cleanup)
	s.cleanupsDone.Add(1)
	return err
}

func (s *concurrentStore) ListActiveAttempts(ctx context.Context, profile string) ([]fleet.Attempt, error) {
	if s.cleanupsDone.Load() < s.cleanupsWanted {
		s.orderViolated.Store(true)
	}
	return s.fakeStore.ListActiveAttempts(ctx, profile)
}

func (s *concurrentStore) CreateAttempt(ctx context.Context, attempt fleet.NewAttempt) error {
	if s.cleanupsDone.Load() < s.cleanupsWanted {
		s.orderViolated.Store(true)
	}
	s.tracker.enter()
	defer s.tracker.leave()
	time.Sleep(s.delay)
	if s.failCreateName != "" && attempt.RunnerName == s.failCreateName {
		return errors.New("injected create failure")
	}
	return s.fakeStore.CreateAttempt(ctx, attempt)
}

func (s *concurrentStore) CancelAttempt(ctx context.Context, profile, runnerName, reason string) error {
	s.tracker.enter()
	defer s.tracker.leave()
	time.Sleep(s.delay)
	return s.fakeStore.CancelAttempt(ctx, profile, runnerName, reason)
}

type concurrentIssuer struct {
	*fakeIssuer
	delay   time.Duration
	tracker *concurrencyTracker
}

func (i *concurrentIssuer) GenerateJIT(ctx context.Context, runnerName string) (JITConfig, error) {
	i.tracker.enter()
	defer i.tracker.leave()
	time.Sleep(i.delay)
	return i.fakeIssuer.GenerateJIT(ctx, runnerName)
}

func (i *concurrentIssuer) RemoveRunner(ctx context.Context, runnerID int64) error {
	i.tracker.enter()
	defer i.tracker.leave()
	time.Sleep(i.delay)
	return i.fakeIssuer.RemoveRunner(ctx, runnerID)
}

func TestScalerConcurrentCleanupsFinishBeforeReplacingCapacity(t *testing.T) {
	cleanups := make([]fleet.RunnerCleanup, 4)
	for i := range cleanups {
		cleanups[i] = fleet.RunnerCleanup{RunnerName: fmt.Sprintf("abandoned-%d", i), RunnerID: int64(10 + i)}
	}
	storeTracker := &concurrencyTracker{}
	issuerTracker := &concurrencyTracker{}
	store := &concurrentStore{
		fakeStore:      &fakeStore{cleanups: cleanups},
		delay:          10 * time.Millisecond,
		tracker:        storeTracker,
		cleanupsWanted: int64(len(cleanups)),
	}
	issuer := &concurrentIssuer{
		fakeIssuer: &fakeIssuer{nextID: 100},
		delay:      10 * time.Millisecond,
		tracker:    issuerTracker,
	}
	var seq atomic.Int64
	scaler, err := NewScaler(validConfig("erainfra-4vcpu-ubuntu-2404", 16), store, issuer, func() (string, error) {
		return fmt.Sprintf("replacement-%d", seq.Add(1)), nil
	})
	if err != nil {
		t.Fatal(err)
	}

	actual, err := scaler.HandleDesiredRunnerCount(t.Context(), 4)
	if err != nil {
		t.Fatal(err)
	}
	if actual != 4 {
		t.Fatalf("actual = %d, want 4", actual)
	}
	if store.orderViolated.Load() {
		t.Fatal("ListActiveAttempts or CreateAttempt started before all cleanups completed")
	}
	if issuerTracker.peak.Load() < 2 {
		t.Fatalf("issuer peak concurrency = %d, want >= 2", issuerTracker.peak.Load())
	}
	if len(store.cleaned) != len(cleanups) || len(store.created) != 4 {
		t.Fatalf("cleaned = %d, created = %d; want 4 each", len(store.cleaned), len(store.created))
	}
}

func TestScalerBoundedConcurrencyScaleUpAndScaleDown(t *testing.T) {
	storeTracker := &concurrencyTracker{}
	issuerTracker := &concurrencyTracker{}
	store := &concurrentStore{
		fakeStore: &fakeStore{},
		delay:     10 * time.Millisecond,
		tracker:   storeTracker,
	}
	issuer := &concurrentIssuer{
		fakeIssuer: &fakeIssuer{nextID: 1},
		delay:      10 * time.Millisecond,
		tracker:    issuerTracker,
	}
	var seq atomic.Int64
	scaler, err := NewScaler(validConfig("erainfra-4vcpu-ubuntu-2404", 32), store, issuer, func() (string, error) {
		return fmt.Sprintf("rc-%d", seq.Add(1)), nil
	})
	if err != nil {
		t.Fatal(err)
	}

	actual, err := scaler.HandleDesiredRunnerCount(t.Context(), 12)
	if err != nil {
		t.Fatal(err)
	}
	if actual != 12 {
		t.Fatalf("scale-up actual = %d, want 12", actual)
	}
	if peak := issuerTracker.peak.Load(); peak < 2 || peak > maxDispatchConcurrency {
		t.Fatalf("scale-up issuer peak concurrency = %d, want in [2, %d]", peak, maxDispatchConcurrency)
	}

	// Scale down from 1 running + 14 idle to target 3 (keeping running + 2 oldest idle).
	base := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	active := make([]fleet.Attempt, 0, 15)
	active = append(active, fleet.Attempt{
		RunnerName: "running-0", RunnerID: 1000, State: fleet.AttemptRunning, CreatedAt: base,
	})
	for i := range 14 {
		active = append(active, fleet.Attempt{
			RunnerName: fmt.Sprintf("idle-%02d", i),
			RunnerID:   int64(2000 + i),
			State:      fleet.AttemptReady,
			CreatedAt:  base.Add(time.Duration(i+1) * time.Minute),
		})
	}
	store.active = active
	storeTracker.peak.Store(0)
	issuerTracker.peak.Store(0)

	actual, err = scaler.HandleDesiredRunnerCount(t.Context(), 3)
	if err != nil {
		t.Fatal(err)
	}
	if actual != 3 {
		t.Fatalf("scale-down actual = %d, want 3", actual)
	}
	if peak := storeTracker.peak.Load(); peak < 2 || peak > maxDispatchConcurrency {
		t.Fatalf("scale-down store peak concurrency = %d, want in [2, %d]", peak, maxDispatchConcurrency)
	}
	cancelled := slices.Clone(store.cancelled)
	slices.Sort(cancelled)
	wantCancelled := make([]string, 12)
	for i := range 12 {
		wantCancelled[i] = fmt.Sprintf("idle-%02d", i+2)
	}
	if !reflect.DeepEqual(cancelled, wantCancelled) {
		t.Fatalf("cancelled = %v, want newest 12 idle %v", cancelled, wantCancelled)
	}
}

func TestScalerConcurrentCreateFailureCompensatesOrphan(t *testing.T) {
	tracker := &concurrencyTracker{}
	store := &concurrentStore{
		fakeStore:      &fakeStore{},
		delay:          5 * time.Millisecond,
		tracker:        tracker,
		failCreateName: "rc-fail",
	}
	issuer := &fakeIssuer{nextID: 50}
	scaler, err := NewScaler(
		validConfig("erainfra-4vcpu-ubuntu-2404", 4),
		store,
		issuer,
		names("rc-ok-1", "rc-fail", "rc-ok-2", "rc-ok-3"),
	)
	if err != nil {
		t.Fatal(err)
	}

	actual, err := scaler.HandleDesiredRunnerCount(t.Context(), 4)
	if err == nil || !strings.Contains(err.Error(), "create attempt") {
		t.Fatalf("err = %v, want create attempt error", err)
	}
	if actual != len(store.created) {
		t.Fatalf("actual = %d, store.created = %d", actual, len(store.created))
	}
	if len(issuer.removed) != 1 {
		t.Fatalf("removed = %v, want exactly 1 orphaned runner removed", issuer.removed)
	}
	if strings.Contains(err.Error(), "secret-for") {
		t.Fatal("error leaked JIT configuration")
	}
}
