package cacheindex

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Fanzzzd/erainfra/apps/cache-service/internal/objectstore"
	"github.com/Fanzzzd/erainfra/apps/cache-service/internal/objectstore/fakes3"
	"github.com/Fanzzzd/erainfra/internal/cachetoken"
)

// countingStore wraps an objectstore.Store to count S3 metadata/blob RPCs and
// optionally block a List or GetBytes call for deterministic coalescing tests.
type countingStore struct {
	objectstore.Store

	listCalls atomic.Int64
	getCalls  atomic.Int64
	statCalls atomic.Int64
	openCalls atomic.Int64

	onList func(ctx context.Context, prefix string)
	onGet  func(ctx context.Context, key string)
}

func (s *countingStore) List(ctx context.Context, prefix string, limit int) ([]objectstore.Object, bool, error) {
	s.listCalls.Add(1)
	if s.onList != nil {
		s.onList(ctx, prefix)
	}
	return s.Store.List(ctx, prefix, limit)
}

func (s *countingStore) GetBytes(ctx context.Context, key string, limit int64) ([]byte, error) {
	s.getCalls.Add(1)
	if s.onGet != nil {
		s.onGet(ctx, key)
	}
	return s.Store.GetBytes(ctx, key, limit)
}

func (s *countingStore) Stat(ctx context.Context, key string) (objectstore.Object, error) {
	s.statCalls.Add(1)
	return s.Store.Stat(ctx, key)
}

func (s *countingStore) Open(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	s.openCalls.Add(1)
	return s.Store.Open(ctx, key)
}

func (s *countingStore) resetCounts() {
	s.listCalls.Store(0)
	s.getCalls.Store(0)
	s.statCalls.Store(0)
	s.openCalls.Store(0)
}

func newCountingTestIndex(t *testing.T) (*Index, *countingStore, *fakes3.Server, func(time.Duration)) {
	t.Helper()
	fake := fakes3.New()
	t.Cleanup(fake.Close)
	backing, err := objectstore.NewS3(objectstore.S3Config{
		Endpoint: fake.URL, Bucket: fake.Bucket, AccessKey: fake.AccessKey,
		Secret: fake.Secret, Region: "us-east-1", PathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	clock := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clock
	}
	fake.SetNow(now)
	cs := &countingStore{Store: backing}
	idx := New(cs, slog.New(slog.NewTextHandler(io.Discard, nil)))
	idx.Now = now
	advance := func(d time.Duration) {
		mu.Lock()
		clock = clock.Add(d)
		mu.Unlock()
	}
	return idx, cs, fake, advance
}

func TestExactCacheHitTTLAndDisable(t *testing.T) {
	idx, cs, fake, advance := newCountingTestIndex(t)
	ctx := context.Background()
	pr := cachetoken.Claims{
		Repository:    "acme/app",
		RepositoryID:  1001,
		Ref:           "refs/pull/42/merge",
		BaseRef:       "refs/heads/release",
		DefaultBranch: "refs/heads/main",
	}
	fake.Overwrite("blobs/acme/app/b1", []byte("artifact"))
	if err := idx.Commit(ctx, Entry{
		Key: "go/hash1", Version: "erainfra-build:go:arm64",
		Repository: "acme/app", RepositoryID: 1001,
		Ref: "refs/heads/main", Blob: "blobs/acme/app/b1", Size: 8,
	}); err != nil {
		t.Fatal(err)
	}

	// First lookup populates both SIEVE metadata memo and exact-key cache.
	cs.resetCounts()
	got, err := idx.LookupExactUnchecked(ctx, pr, "go/hash1", "erainfra-build:go:arm64")
	if err != nil || got == nil || got.Blob != "blobs/acme/app/b1" {
		t.Fatalf("cold lookup = %+v, %v", got, err)
	}
	if cs.listCalls.Load() != 3 || cs.getCalls.Load() != 1 {
		t.Fatalf("cold lookup RPCs: list=%d get=%d, want 3/1", cs.listCalls.Load(), cs.getCalls.Load())
	}

	// Second lookup within 5s TTL serves with 0 S3 metadata RPCs.
	advance(4 * time.Second)
	cs.resetCounts()
	got, err = idx.LookupExactUnchecked(ctx, pr, "go/hash1", "erainfra-build:go:arm64")
	if err != nil || got == nil || got.Blob != "blobs/acme/app/b1" {
		t.Fatalf("warm lookup = %+v, %v", got, err)
	}
	if cs.listCalls.Load() != 0 || cs.getCalls.Load() != 0 || cs.statCalls.Load() != 0 {
		t.Fatalf("warm lookup RPCs: list=%d get=%d stat=%d, want 0/0/0",
			cs.listCalls.Load(), cs.getCalls.Load(), cs.statCalls.Load())
	}

	// Single-scope main token also hits the exact cache populated on main.
	mainClaims := cachetoken.Claims{Repository: "acme/app", RepositoryID: 1001, Ref: "refs/heads/main"}
	cs.resetCounts()
	got, err = idx.LookupExactUnchecked(ctx, mainClaims, "go/hash1", "erainfra-build:go:arm64")
	if err != nil || got == nil || got.Blob != "blobs/acme/app/b1" {
		t.Fatalf("main warm lookup = %+v, %v", got, err)
	}
	if cs.listCalls.Load() != 0 || cs.getCalls.Load() != 0 {
		t.Fatalf("main warm lookup RPCs: list=%d get=%d, want 0/0", cs.listCalls.Load(), cs.getCalls.Load())
	}

	// Past TTL (5s), the index re-lists S3.
	advance(2 * time.Second)
	cs.resetCounts()
	got, err = idx.LookupExactUnchecked(ctx, pr, "go/hash1", "erainfra-build:go:arm64")
	if err != nil || got == nil {
		t.Fatalf("expired lookup = %+v, %v", got, err)
	}
	if cs.listCalls.Load() == 0 {
		t.Fatal("expired exact cache did not re-list S3")
	}

	// Disabled when ExactCacheTTL <= 0.
	idx.ExactCacheTTL = 0
	cs.resetCounts()
	got, err = idx.LookupExactUnchecked(ctx, pr, "go/hash1", "erainfra-build:go:arm64")
	if err != nil || got == nil {
		t.Fatalf("disabled lookup = %+v, %v", got, err)
	}
	if cs.listCalls.Load() != 3 {
		t.Fatalf("disabled exact cache listCalls = %d, want 3", cs.listCalls.Load())
	}
}

func TestExactCacheInvalidationPaths(t *testing.T) {
	ctx := context.Background()
	pr := cachetoken.Claims{
		Repository:    "acme/app",
		RepositoryID:  1001,
		Ref:           "refs/pull/42/merge",
		DefaultBranch: "refs/heads/main",
	}

	t.Run("CommitInvalidatesCachedFallback", func(t *testing.T) {
		idx, cs, fake, advance := newCountingTestIndex(t)
		fake.Overwrite("blobs/acme/app/main", []byte("main"))
		fake.Overwrite("blobs/acme/app/pr", []byte("pr"))
		if err := idx.Commit(ctx, Entry{
			Key: "k", Version: "v1", Repository: "acme/app", RepositoryID: 1001,
			Ref: "refs/heads/main", Blob: "blobs/acme/app/main", Size: 4,
		}); err != nil {
			t.Fatal(err)
		}
		// Warm exact cache on PR -> resolves to main.
		got, err := idx.LookupExactUnchecked(ctx, pr, "k", "v1")
		if err != nil || got == nil || got.Blob != "blobs/acme/app/main" {
			t.Fatalf("initial = %+v, %v", got, err)
		}
		// Commit on PR's own branch must immediately invalidate cached fallback.
		advance(time.Second)
		if err := idx.Commit(ctx, Entry{
			Key: "k", Version: "v1", Repository: "acme/app", RepositoryID: 1001,
			Ref: "refs/pull/42/merge", Blob: "blobs/acme/app/pr", Size: 2,
		}); err != nil {
			t.Fatal(err)
		}
		cs.resetCounts()
		got, err = idx.LookupExactUnchecked(ctx, pr, "k", "v1")
		if err != nil || got == nil || got.Blob != "blobs/acme/app/pr" {
			t.Fatalf("after commit = %+v, %v; want blobs/acme/app/pr", got, err)
		}
		if cs.listCalls.Load() == 0 {
			t.Fatal("Commit did not invalidate exact cache")
		}
	})

	t.Run("RemoveAndRemoveMatchingInvalidate", func(t *testing.T) {
		idx, _, fake, _ := newCountingTestIndex(t)
		fake.Overwrite("blobs/acme/app/a", []byte("a"))
		fake.Overwrite("blobs/acme/app/b", []byte("b"))
		for _, kv := range [][2]string{{"k1", "blobs/acme/app/a"}, {"k2", "blobs/acme/app/b"}} {
			if err := idx.Commit(ctx, Entry{
				Key: kv[0], Version: "v1", Repository: "acme/app", RepositoryID: 1001,
				Ref: "refs/heads/main", Blob: kv[1], Size: 1,
			}); err != nil {
				t.Fatal(err)
			}
		}
		// Warm both keys.
		if got, err := idx.LookupExactUnchecked(ctx, pr, "k1", "v1"); err != nil || got == nil {
			t.Fatalf("warm k1 = %+v, %v", got, err)
		}
		if got, err := idx.LookupExactUnchecked(ctx, pr, "k2", "v1"); err != nil || got == nil {
			t.Fatalf("warm k2 = %+v, %v", got, err)
		}
		// Remove k1.
		if _, err := idx.Remove(ctx, "acme/app", Match{Key: "k1"}); err != nil {
			t.Fatal(err)
		}
		if got, err := idx.LookupExactUnchecked(ctx, pr, "k1", "v1"); err != nil || got != nil {
			t.Fatalf("after Remove k1 = %+v, %v; want miss", got, err)
		}
		// RemoveMatching k2.
		if _, err := idx.RemoveMatching(ctx, "acme/app", Match{Prefix: "k"}, nil); err != nil {
			t.Fatal(err)
		}
		if got, err := idx.LookupExactUnchecked(ctx, pr, "k2", "v1"); err != nil || got != nil {
			t.Fatalf("after RemoveMatching k2 = %+v, %v; want miss", got, err)
		}
	})

	t.Run("MarkDirtyAndOpenBlobNotFoundInvalidate", func(t *testing.T) {
		idx, cs, fake, _ := newCountingTestIndex(t)
		fake.Overwrite("blobs/acme/app/x", []byte("x"))
		if err := idx.Commit(ctx, Entry{
			Key: "kx", Version: "v1", Repository: "acme/app", RepositoryID: 1001,
			Ref: "refs/heads/main", Blob: "blobs/acme/app/x", Size: 1,
		}); err != nil {
			t.Fatal(err)
		}
		if got, err := idx.LookupExactUnchecked(ctx, pr, "kx", "v1"); err != nil || got == nil {
			t.Fatalf("warm kx = %+v, %v", got, err)
		}

		// MarkDirty forces next lookup back to S3.
		idx.MarkDirty("acme/app")
		cs.resetCounts()
		if got, err := idx.LookupExactUnchecked(ctx, pr, "kx", "v1"); err != nil || got == nil {
			t.Fatalf("after MarkDirty = %+v, %v", got, err)
		}
		if cs.listCalls.Load() == 0 {
			t.Fatal("MarkDirty did not invalidate exact cache")
		}

		// OpenBlob returning ErrNotFound invalidates exact cache for that blob.
		fake.Remove("blobs/acme/app/x")
		if _, _, err := idx.OpenBlob(ctx, "blobs/acme/app/x"); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("OpenBlob err = %v, want ErrNotFound", err)
		}
		cs.resetCounts()
		if got, err := idx.LookupExact(ctx, pr, "kx", "v1"); err != nil || got != nil {
			t.Fatalf("LookupExact after missing blob = %+v, %v; want miss", got, err)
		}
		if cs.listCalls.Load() == 0 {
			t.Fatal("OpenBlob ErrNotFound did not invalidate exact cache")
		}
	})
}

func TestExactCacheADR0007Isolation(t *testing.T) {
	idx, _, fake, _ := newCountingTestIndex(t)
	ctx := context.Background()

	fake.Overwrite("blobs/org/a/b1", []byte("a"))
	fake.Overwrite("blobs/org/b/b2", []byte("b"))
	if err := idx.Commit(ctx, Entry{
		Key: "shared-key", Version: "v1", Repository: "org/a", RepositoryID: 101,
		Ref: "refs/heads/feature-1", Blob: "blobs/org/a/b1", Size: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Commit(ctx, Entry{
		Key: "shared-key", Version: "v1", Repository: "org/b", RepositoryID: 202,
		Ref: "refs/heads/feature-1", Blob: "blobs/org/b/b2", Size: 1,
	}); err != nil {
		t.Fatal(err)
	}

	// Warm cache for org/a (ID 101) on feature-1.
	claimsA := cachetoken.Claims{Repository: "org/a", RepositoryID: 101, Ref: "refs/heads/feature-1", DefaultBranch: "refs/heads/main"}
	got, err := idx.LookupExactUnchecked(ctx, claimsA, "shared-key", "v1")
	if err != nil || got == nil || got.Blob != "blobs/org/a/b1" {
		t.Fatalf("org/a hit = %+v, %v", got, err)
	}

	// Case-folded spelling of the same repo with same ID hits.
	claimsACase := cachetoken.Claims{Repository: "ORG/A", RepositoryID: 101, Ref: "refs/heads/feature-1", DefaultBranch: "refs/heads/main"}
	got, err = idx.LookupExactUnchecked(ctx, claimsACase, "shared-key", "v1")
	if err != nil || got == nil || got.Blob != "blobs/org/a/b1" {
		t.Fatalf("case-folded hit = %+v, %v", got, err)
	}

	// Same repository name with a different GitHub RepositoryID MUST miss.
	claimsRecreated := cachetoken.Claims{Repository: "org/a", RepositoryID: 999, Ref: "refs/heads/feature-1", DefaultBranch: "refs/heads/main"}
	if got, err := idx.LookupExactUnchecked(ctx, claimsRecreated, "shared-key", "v1"); err != nil || got != nil {
		t.Fatalf("different RepositoryID leaked entry: %+v, %v", got, err)
	}

	// Zero RepositoryID MUST miss.
	claimsNoID := cachetoken.Claims{Repository: "org/a", RepositoryID: 0, Ref: "refs/heads/feature-1", DefaultBranch: "refs/heads/main"}
	if got, err := idx.LookupExactUnchecked(ctx, claimsNoID, "shared-key", "v1"); err != nil || got != nil {
		t.Fatalf("zero RepositoryID leaked entry: %+v, %v", got, err)
	}

	// Sibling branch MUST NOT see feature-1's cached entry.
	claimsSibling := cachetoken.Claims{Repository: "org/a", RepositoryID: 101, Ref: "refs/heads/feature-2", DefaultBranch: "refs/heads/main"}
	if got, err := idx.LookupExactUnchecked(ctx, claimsSibling, "shared-key", "v1"); err != nil || got != nil {
		t.Fatalf("sibling branch leaked entry: %+v, %v", got, err)
	}

	// Different repository MUST resolve only its own entry.
	claimsB := cachetoken.Claims{Repository: "org/b", RepositoryID: 202, Ref: "refs/heads/feature-1", DefaultBranch: "refs/heads/main"}
	got, err = idx.LookupExactUnchecked(ctx, claimsB, "shared-key", "v1")
	if err != nil || got == nil || got.Blob != "blobs/org/b/b2" {
		t.Fatalf("org/b got = %+v, %v; want blobs/org/b/b2", got, err)
	}
}

func TestIndexCoalescesThunderingHerdExactLookups(t *testing.T) {
	idx, cs, fake, _ := newCountingTestIndex(t)
	ctx := context.Background()
	claims := cachetoken.Claims{Repository: "acme/app", RepositoryID: 1001, Ref: "refs/heads/main"}

	fake.Overwrite("blobs/acme/app/herd", []byte("herd-bytes"))
	if err := idx.Commit(ctx, Entry{
		Key: "go/herd", Version: "erainfra-build:go:amd64",
		Repository: "acme/app", RepositoryID: 1001,
		Ref: "refs/heads/main", Blob: "blobs/acme/app/herd", Size: 10,
	}); err != nil {
		t.Fatal(err)
	}

	// Pause the first S3 List until all 32 callers have entered LookupExactUnchecked.
	listEntered := make(chan struct{})
	releaseList := make(chan struct{})
	var listOnce sync.Once
	cs.onList = func(ctx context.Context, prefix string) {
		listOnce.Do(func() {
			close(listEntered)
			<-releaseList
		})
	}
	cs.resetCounts()

	const callers = 32
	entries := make([]*Entry, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup

	// Start caller 0 to enter S3 List first.
	wg.Add(1)
	go func() {
		defer wg.Done()
		entries[0], errs[0] = idx.LookupExactUnchecked(ctx, claims, "go/herd", "erainfra-build:go:amd64")
	}()
	<-listEntered

	for idxCaller := 1; idxCaller < callers; idxCaller++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			entries[n], errs[n] = idx.LookupExactUnchecked(ctx, claims, "go/herd", "erainfra-build:go:amd64")
		}(idxCaller)
	}

	// Wait until all 32 goroutines are coalesced on the single flight.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		idx.exactFlights.mu.Lock()
		waiters := 0
		for _, c := range idx.exactFlights.calls {
			waiters += c.waiters
		}
		idx.exactFlights.mu.Unlock()
		if waiters == callers {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(releaseList)
	wg.Wait()

	if got := cs.listCalls.Load(); got != 1 {
		t.Fatalf("S3 List calls = %d, want 1 across 32 concurrent callers", got)
	}
	if got := cs.getCalls.Load(); got != 1 {
		t.Fatalf("S3 GetBytes calls = %d, want 1 across 32 concurrent callers", got)
	}
	for i := range callers {
		if errs[i] != nil || entries[i] == nil || entries[i].Blob != "blobs/acme/app/herd" {
			t.Fatalf("caller %d = (%+v, %v)", i, entries[i], errs[i])
		}
	}
}

func TestIndexCoalescesColdCandidateMetadataReads(t *testing.T) {
	idx, cs, fake, _ := newCountingTestIndex(t)
	ctx := context.Background()
	fake.Overwrite("blobs/acme/app/meta", []byte("meta"))
	if err := idx.Commit(ctx, Entry{
		Key: "prefix-target", Version: "v1", Repository: "acme/app", RepositoryID: 1001,
		Ref: "refs/heads/main", Blob: "blobs/acme/app/meta", Size: 4,
	}); err != nil {
		t.Fatal(err)
	}
	var object string
	for _, k := range fake.Keys() {
		if len(k) > len(entriesRoot) && k[:len(entriesRoot)] == entriesRoot {
			object = k
			break
		}
	}
	if object == "" {
		t.Fatal("entry object not found in fake store")
	}

	getEntered := make(chan struct{})
	releaseGet := make(chan struct{})
	var getOnce sync.Once
	cs.onGet = func(ctx context.Context, key string) {
		if key == object {
			getOnce.Do(func() {
				close(getEntered)
				<-releaseGet
			})
		}
	}
	cs.resetCounts()

	const callers = 16
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if e, err := idx.candidate(ctx, object, "acme/app", "refs/heads/main", "v1"); err != nil || e == nil {
			t.Errorf("caller 0 candidate = %+v, %v", e, err)
		}
	}()
	<-getEntered

	for range callers - 1 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if e, err := idx.candidate(ctx, object, "acme/app", "refs/heads/main", "v1"); err != nil || e == nil {
				t.Errorf("follower candidate = %+v, %v", e, err)
			}
		}()
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		idx.entryFlights.mu.Lock()
		call := idx.entryFlights.calls[object]
		w := 0
		if call != nil {
			w = call.waiters
		}
		idx.entryFlights.mu.Unlock()
		if w == callers {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(releaseGet)
	wg.Wait()

	if got := cs.getCalls.Load(); got != 1 {
		t.Fatalf("S3 GetBytes calls = %d, want 1", got)
	}
}

func TestExactCacheGenerationGuardsAgainstStaleRepopulationOnCommit(t *testing.T) {
	idx, cs, fake, advance := newCountingTestIndex(t)
	ctx := context.Background()
	pr := cachetoken.Claims{
		Repository:    "acme/app",
		RepositoryID:  1001,
		Ref:           "refs/pull/42/merge",
		DefaultBranch: "refs/heads/main",
	}
	fake.Overwrite("blobs/acme/app/old", []byte("old"))
	fake.Overwrite("blobs/acme/app/new", []byte("new"))
	if err := idx.Commit(ctx, Entry{
		Key: "race-key", Version: "v1", Repository: "acme/app", RepositoryID: 1001,
		Ref: "refs/heads/main", Blob: "blobs/acme/app/old", Size: 3,
	}); err != nil {
		t.Fatal(err)
	}

	// Pause the in-flight lookup during its S3 List on main, then commit a
	// newer entry on PR before releasing the in-flight lookup.
	inList := make(chan struct{})
	releaseList := make(chan struct{})
	var once sync.Once
	cs.onList = func(ctx context.Context, prefix string) {
		once.Do(func() {
			close(inList)
			<-releaseList
		})
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = idx.LookupExactUnchecked(ctx, pr, "race-key", "v1")
	}()
	<-inList

	advance(time.Second)
	if err := idx.Commit(ctx, Entry{
		Key: "race-key", Version: "v1", Repository: "acme/app", RepositoryID: 1001,
		Ref: "refs/pull/42/merge", Blob: "blobs/acme/app/new", Size: 3,
	}); err != nil {
		t.Fatal(err)
	}
	close(releaseList)
	<-done

	// The next lookup MUST see the newly committed PR entry, not a stale cached
	// main entry repopulated by the racing lookup.
	cs.onList = nil
	got, err := idx.LookupExactUnchecked(ctx, pr, "race-key", "v1")
	if err != nil || got == nil || got.Blob != "blobs/acme/app/new" {
		t.Fatalf("post-race lookup = %+v, %v; want blobs/acme/app/new", got, err)
	}
}

func TestExactCacheDanglingOwnBranchBlobFallsBackToDefaultBranch(t *testing.T) {
	idx, _, fake, advance := newCountingTestIndex(t)
	ctx := context.Background()
	pr := cachetoken.Claims{
		Repository:    "acme/app",
		RepositoryID:  1001,
		Ref:           "refs/pull/42/merge",
		DefaultBranch: "refs/heads/main",
	}

	fake.Overwrite("blobs/acme/app/main-exact", []byte("main-exact"))
	fake.Overwrite("blobs/acme/app/pr-exact", []byte("pr-exact"))
	fake.Overwrite("blobs/acme/app/pr-prefix", []byte("pr-prefix"))

	if err := idx.Commit(ctx, Entry{
		Key: "deps", Version: "v1", Repository: "acme/app", RepositoryID: 1001,
		Ref: "refs/heads/main", Blob: "blobs/acme/app/main-exact", Size: 10,
	}); err != nil {
		t.Fatal(err)
	}
	advance(time.Second)
	if err := idx.Commit(ctx, Entry{
		Key: "deps", Version: "v1", Repository: "acme/app", RepositoryID: 1001,
		Ref: "refs/pull/42/merge", Blob: "blobs/acme/app/pr-exact", Size: 8,
	}); err != nil {
		t.Fatal(err)
	}
	if err := idx.Commit(ctx, Entry{
		Key: "deps-prefix", Version: "v1", Repository: "acme/app", RepositoryID: 1001,
		Ref: "refs/pull/42/merge", Blob: "blobs/acme/app/pr-prefix", Size: 9,
	}); err != nil {
		t.Fatal(err)
	}

	// Warm exact cache with the PR branch's own exact entry.
	got, err := idx.LookupExact(ctx, pr, "deps", "v1")
	if err != nil || got == nil || got.Blob != "blobs/acme/app/pr-exact" {
		t.Fatalf("warm LookupExact = %+v, %v; want blobs/acme/app/pr-exact", got, err)
	}

	// Remove the PR exact blob in S3 while keeping the main exact blob and
	// PR prefix blob healthy.
	fake.Remove("blobs/acme/app/pr-exact")

	// LookupExact must fall through to refs/heads/main's healthy exact match.
	got, err = idx.LookupExact(ctx, pr, "deps", "v1")
	if err != nil || got == nil || got.Blob != "blobs/acme/app/main-exact" {
		t.Fatalf("LookupExact after dangling own-branch blob = %+v, %v; want blobs/acme/app/main-exact", got, err)
	}

	// Re-warm PR exact entry with another dangling blob to verify Lookup
	// preserves exact-before-prefix precedence (main exact beats PR prefix).
	fake.Overwrite("blobs/acme/app/pr-exact-2", []byte("pr-exact-2"))
	advance(time.Second)
	if err := idx.Commit(ctx, Entry{
		Key: "deps", Version: "v1", Repository: "acme/app", RepositoryID: 1001,
		Ref: "refs/pull/42/merge", Blob: "blobs/acme/app/pr-exact-2", Size: 10,
	}); err != nil {
		t.Fatal(err)
	}
	got, err = idx.Lookup(ctx, pr, []string{"deps"}, "v1")
	if err != nil || got == nil || got.Blob != "blobs/acme/app/pr-exact-2" {
		t.Fatalf("warm Lookup = %+v, %v; want blobs/acme/app/pr-exact-2", got, err)
	}
	fake.Remove("blobs/acme/app/pr-exact-2")

	got, err = idx.Lookup(ctx, pr, []string{"deps"}, "v1")
	if err != nil || got == nil || got.Blob != "blobs/acme/app/main-exact" {
		t.Fatalf("Lookup after dangling own-branch blob = %+v, %v; want blobs/acme/app/main-exact (not pr-prefix)", got, err)
	}
}

func BenchmarkLookupExactWarmHit(b *testing.B) {
	fake := fakes3.New()
	defer fake.Close()
	backing, err := objectstore.NewS3(objectstore.S3Config{
		Endpoint: fake.URL, Bucket: fake.Bucket, AccessKey: fake.AccessKey,
		Secret: fake.Secret, Region: "us-east-1", PathStyle: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	idx := New(backing, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	pr := cachetoken.Claims{
		Repository:    "acme/app",
		RepositoryID:  1001,
		Ref:           "refs/pull/42/merge",
		BaseRef:       "refs/heads/release",
		DefaultBranch: "refs/heads/main",
	}
	fake.Overwrite("blobs/acme/app/hot", []byte("hot"))
	if err := idx.Commit(ctx, Entry{
		Key: "go/hot", Version: "erainfra-build:go:arm64",
		Repository: "acme/app", RepositoryID: 1001,
		Ref: "refs/heads/main", Blob: "blobs/acme/app/hot", Size: 3,
	}); err != nil {
		b.Fatal(err)
	}
	if _, err := idx.LookupExactUnchecked(ctx, pr, "go/hot", "erainfra-build:go:arm64"); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if e, err := idx.LookupExactUnchecked(ctx, pr, "go/hot", "erainfra-build:go:arm64"); err != nil || e == nil {
				b.Fatalf("unexpected miss: %+v, %v", e, err)
			}
		}
	})
}

// brokenPages answers the first listing page and hands every later one to rest.
type brokenPages struct {
	objectstore.Store

	rest func(context.Context) error
}

func (s brokenPages) ListAfter(ctx context.Context, _, _ string, _ int) ([]objectstore.Object, bool, error) {
	return nil, false, s.rest(ctx)
}

func TestABrokenLaterListingPageStillRestoresFromTheFirst(t *testing.T) {
	for name, rest := range map[string]func(context.Context) error{
		"fails": func(context.Context) error { return errors.New("slow down") },
		"hangs": func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, Retention{})
			f.index.MaxCandidates = 2
			for _, key := range []string{"k-a", "k-b", "k-c"} {
				f.save(repo, main, key, "v1", 1)
				f.advance(time.Second)
			}
			f.index.store = brokenPages{f.index.store, rest}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			claims := cachetoken.Claims{Repository: repo, RepositoryID: testRepositoryID, Ref: main}
			got, err := f.index.Lookup(ctx, claims, []string{"k-"}, "v1")
			if err != nil || got == nil || got.Key != "k-b" {
				t.Fatalf("restore = %+v, %v, want k-b, the newest on the first page", got, err)
			}
		})
	}
}
