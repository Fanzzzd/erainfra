// Package cacheindex owns what a cache key means in a bucket: how an entry is
// named, which entries a token may see, and in what order a restore matches
// them.
//
// It is separate from the protocol handlers because both generations ask the
// same three questions — does this key match anything I may read, where are its
// bytes, and may I write this key — and neither generation may be able to
// answer them differently.
package cacheindex

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Fanzzzd/erainfra/apps/cache-service/internal/objectstore"
	"github.com/Fanzzzd/erainfra/internal/cachetoken"
)

// maxEntryMetadataBytes bounds what a metadata read will pull into memory. The
// documents this package writes are a few hundred bytes.
const maxEntryMetadataBytes = 64 << 10

// defaultMaxCandidates bounds a prefix listing. A prefix match is already
// narrowed to one repository, one ref and one version, so a page this size
// being full means something pathological is happening and the log line below
// says so rather than the newest match silently coming out of the wrong set.
const defaultMaxCandidates = 256

// Entry is one cache entry's metadata, stored as a small JSON object next to
// the blob it names.
type Entry struct {
	Key        string `json:"key"`
	Version    string `json:"version"`
	Repository string `json:"repository"`
	// RepositoryID is GitHub's ID for the repository that saved the entry,
	// from the job's facts. Commit refuses an entry without one. An entry
	// stored before the ID was recorded has none, and no token reads it
	// (ownership.go); the sweep removes it.
	RepositoryID int64  `json:"repositoryId,omitempty"`
	Ref          string `json:"ref"`
	Blob         string `json:"blob"`
	Size         int64  `json:"size"`
	// CreatedAt is unix milliseconds. It is also encoded into the metadata
	// object's own name, inverted, so a listing sorts newest-first without a
	// read per candidate.
	CreatedAt int64 `json:"createdAt"`
	// Attributes are what a protocol has to hand back with a hit besides the
	// bytes: the Go build cache's output ID, Turborepo's task duration and
	// signature tag. The actions/cache protocols store none, and an entry they
	// wrote decodes with this empty.
	Attributes map[string]string `json:"attributes,omitempty"`
	// Object is the name of the metadata object this entry was read from. It
	// is not stored: it is where the entry was found, which is what an access
	// marker and an eviction are keyed by.
	Object string `json:"-"`
}

// Index answers key questions against a bucket.
type Index struct {
	store  objectstore.Store
	logger *slog.Logger
	// Now is the clock. Tests replace it so "newest wins" is decidable rather
	// than a race with the wall clock.
	Now           func() time.Time
	MaxCandidates int
	// ExactCacheTTL bounds how long a positive exact-key index resolution is
	// kept before re-listing the store. Zero or negative disables it.
	ExactCacheTTL time.Duration
	// Retention is the eviction policy. A zero field takes its default.
	Retention Retention

	access       accessLog
	memo         metadataMemo
	exact        exactIndexCache
	entryFlights flightGroup[string, entryLoadResult]
	exactFlights flightGroup[exactFlightKey, exactFlightResult]
	names        nameMemo
	nameLocks    nameLocks
	// staleSaves counts saves refused because the name belongs to a newer
	// repository (see claimName).
	staleSaves atomic.Int64

	dirtyMu sync.Mutex
	dirty   map[string]struct{}
	sweepMu sync.Mutex
}

func New(store objectstore.Store, logger *slog.Logger) *Index {
	if logger == nil {
		logger = slog.Default()
	}
	return &Index{
		store:         store,
		logger:        logger,
		MaxCandidates: defaultMaxCandidates,
		ExactCacheTTL: DefaultExactCacheTTL,
	}
}

func (i *Index) now() time.Time {
	if i.Now != nil {
		return i.Now()
	}
	return time.Now()
}

func (i *Index) maxCandidates() int {
	if i.MaxCandidates > 0 {
		return i.MaxCandidates
	}
	return defaultMaxCandidates
}

// maxLookupConcurrency bounds parallel scope/key probes within one lookup.
const maxLookupConcurrency = 16

type entryLoadResult struct {
	entry Entry
	found bool
}

type exactFlightKey struct {
	repo       string
	repoID     int64
	scopes     string
	multiScope bool
	verSeg     string
	key        string
	verifyBlob bool
}

type exactFlightResult struct {
	entry Entry
	found bool
}

type lookupProbe struct {
	ref        string
	encodedKey string
	// exactKey is non-empty for single-scope exact probes that may use the
	// short-TTL exact-key cache and coalesce concurrent listings.
	exactKey string
	matches  func(savedKey string) bool
}

// runProbes evaluates probes concurrently while returning the exact same result
// as checking them sequentially in slice order: the first probe with a hit wins
// (even if a lower-priority probe errored), and an error is returned only once
// every higher-priority probe has missed.
func (i *Index) runProbes(
	ctx context.Context,
	claims cachetoken.Claims,
	versionSeg, version string,
	verifyBlob bool,
	probes []lookupProbe,
) (*Entry, error) {
	if len(probes) == 0 || claims.RepositoryID <= 0 {
		return nil, nil
	}
	if len(probes) == 1 {
		return i.probeScope(ctx, claims, probes[0], versionSeg, version, verifyBlob)
	}

	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type probeResult struct {
		idx   int
		entry *Entry
		err   error
	}
	jobs := make(chan int, len(probes))
	for idx := range probes {
		jobs <- idx
	}
	close(jobs)

	ch := make(chan probeResult, len(probes))
	workers := min(len(probes), maxLookupConcurrency)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if err := probeCtx.Err(); err != nil {
					ch <- probeResult{idx: idx, err: err}
					continue
				}
				entry, err := i.probeScope(probeCtx, claims, probes[idx], versionSeg, version, verifyBlob)
				ch <- probeResult{idx: idx, entry: entry, err: err}
			}
		}()
	}

	type probeOutcome struct {
		done  bool
		entry *Entry
		err   error
	}
	outcomes := make([]probeOutcome, len(probes))
	next := 0
	for range len(probes) {
		res := <-ch
		outcomes[res.idx] = probeOutcome{done: true, entry: res.entry, err: res.err}
		for next < len(probes) && outcomes[next].done {
			if outcomes[next].err != nil {
				cancel()
				wg.Wait()
				return nil, outcomes[next].err
			}
			if outcomes[next].entry != nil {
				winner := outcomes[next].entry
				cancel()
				wg.Wait()
				return winner, nil
			}
			next++
		}
	}
	wg.Wait()
	return nil, nil
}

func (i *Index) lookupExactCached(
	ctx context.Context,
	claims cachetoken.Claims,
	scopes []string,
	repoSeg, verSeg, key, version, scopesKey string,
	verifyBlob bool,
) (*Entry, bool, error) {
	if i.ExactCacheTTL <= 0 {
		return nil, false, nil
	}
	object, ok := i.exact.get(repoSeg, verSeg, key, scopesKey, claims.RepositoryID, i.now())
	if !ok {
		return nil, false, nil
	}
	entry, ok := i.memo.get(object)
	if !ok {
		return nil, false, nil
	}
	if !ownedBy(claims, &entry) || !strings.EqualFold(entry.Repository, claims.Repository) ||
		entry.Key != key || entry.Version != version || !slices.Contains(scopes, entry.Ref) {
		return nil, false, nil
	}
	if !verifyBlob {
		return &entry, true, nil
	}
	verified, err := i.servable(ctx, &entry, claims.Repository)
	if err != nil {
		return nil, false, err
	}
	if verified == nil {
		return nil, true, nil
	}
	return verified, true, nil
}

func (i *Index) probeScope(
	ctx context.Context,
	claims cachetoken.Claims,
	p lookupProbe,
	versionSeg, version string,
	verifyBlob bool,
) (*Entry, error) {
	if p.exactKey == "" {
		return i.newest(ctx, claims, p.ref, versionSeg, p.encodedKey, version, p.matches, verifyBlob)
	}
	repoSeg := repositorySegment(claims.Repository)
	singleScope := []string{p.ref}
	if entry, hit, err := i.lookupExactCached(ctx, claims, singleScope, repoSeg, versionSeg, p.exactKey, version, p.ref, verifyBlob); hit || err != nil {
		return entry, err
	}
	fk := exactFlightKey{
		repo:       repoSeg,
		repoID:     claims.RepositoryID,
		scopes:     p.ref,
		multiScope: false,
		verSeg:     versionSeg,
		key:        p.exactKey,
		verifyBlob: verifyBlob,
	}
	res, err := i.exactFlights.Do(ctx, fk, func(flightCtx context.Context) (exactFlightResult, error) {
		if entry, hit, err := i.lookupExactCached(flightCtx, claims, singleScope, repoSeg, versionSeg, p.exactKey, version, p.ref, verifyBlob); hit || err != nil {
			if err != nil {
				return exactFlightResult{}, err
			}
			if entry == nil {
				return exactFlightResult{}, nil
			}
			return exactFlightResult{entry: *entry, found: true}, nil
		}
		gen := i.exact.generation(repoSeg)
		entry, err := i.newest(flightCtx, claims, p.ref, versionSeg, p.encodedKey, version, p.matches, verifyBlob)
		if err != nil || entry == nil {
			return exactFlightResult{}, err
		}
		if i.ExactCacheTTL > 0 {
			i.exact.putIfUnchanged(gen, repoSeg, versionSeg, p.exactKey, p.ref, claims.RepositoryID, entry.Object, entry.Blob, i.now(), i.ExactCacheTTL)
		}
		return exactFlightResult{entry: *entry, found: true}, nil
	})
	if err != nil || !res.found {
		return nil, err
	}
	entry := res.entry
	if !ownedBy(claims, &entry) || !strings.EqualFold(entry.Repository, claims.Repository) {
		return nil, nil
	}
	return &entry, nil
}

func (i *Index) resolveExact(
	ctx context.Context,
	claims cachetoken.Claims,
	scopes []string,
	verSeg, key, version string,
	verifyBlob bool,
) (*Entry, error) {
	if key == "" || len(scopes) == 0 || claims.RepositoryID <= 0 {
		return nil, nil
	}
	exact := func(saved string) bool { return saved == key }
	encoded := keyName(key) + "."
	if len(scopes) == 1 {
		return i.probeScope(ctx, claims, lookupProbe{
			ref:        scopes[0],
			encodedKey: encoded,
			exactKey:   key,
			matches:    exact,
		}, verSeg, version, verifyBlob)
	}

	repoSeg := repositorySegment(claims.Repository)
	scopesKey := scopeListKey(scopes)
	if entry, hit, err := i.lookupExactCached(ctx, claims, scopes, repoSeg, verSeg, key, version, scopesKey, verifyBlob); hit || err != nil {
		return entry, err
	}

	fk := exactFlightKey{
		repo:       repoSeg,
		repoID:     claims.RepositoryID,
		scopes:     scopesKey,
		multiScope: true,
		verSeg:     verSeg,
		key:        key,
		verifyBlob: verifyBlob,
	}
	res, err := i.exactFlights.Do(ctx, fk, func(flightCtx context.Context) (exactFlightResult, error) {
		if entry, hit, err := i.lookupExactCached(flightCtx, claims, scopes, repoSeg, verSeg, key, version, scopesKey, verifyBlob); hit || err != nil {
			if err != nil {
				return exactFlightResult{}, err
			}
			if entry == nil {
				return exactFlightResult{}, nil
			}
			return exactFlightResult{entry: *entry, found: true}, nil
		}
		gen := i.exact.generation(repoSeg)
		probes := make([]lookupProbe, len(scopes))
		for idx, ref := range scopes {
			probes[idx] = lookupProbe{
				ref:        ref,
				encodedKey: encoded,
				exactKey:   key,
				matches:    exact,
			}
		}
		entry, err := i.runProbes(flightCtx, claims, verSeg, version, verifyBlob, probes)
		if err != nil || entry == nil {
			return exactFlightResult{}, err
		}
		if i.ExactCacheTTL > 0 {
			i.exact.putIfUnchanged(gen, repoSeg, verSeg, key, scopesKey, claims.RepositoryID, entry.Object, entry.Blob, i.now(), i.ExactCacheTTL)
		}
		return exactFlightResult{entry: *entry, found: true}, nil
	})
	if err != nil || !res.found {
		return nil, err
	}
	entry := res.entry
	if !ownedBy(claims, &entry) || !strings.EqualFold(entry.Repository, claims.Repository) {
		return nil, nil
	}
	return &entry, nil
}

// Lookup resolves a restore. keys arrive in the client's order: v1 sends them
// comma-separated in `keys`, v2 sends `key` followed by `restore_keys`.
//
// The ordering is key-major and scope-minor, and both halves are decisions
// rather than measurements. The capture establishes only that a key is
// prefix-matched — L072 answers a request for `index-D1-1-f921bd05` with
// `index-D1-1-f921bd05#1` — and it contains no multi-entry restore_keys case
// and no ref other than refs/heads/main (ADR 0007, "What this did not
// measure"). So:
//
//   - key-major: a more specific key wins over a nearer scope, because the
//     client ordered the keys and did not order the scopes. A restore that
//     preferred a stale own-branch prefix match over an exact match on the
//     default branch would restore the wrong lockfile's store.
//   - exact before prefix, within a key.
//   - scopes in the order the token fixes: own ref, base ref, default branch.
//     A sibling branch is not in that list, so no request can reach one.
//
// A miss is (nil, nil): every caller turns it into the protocol's own miss
// shape, which is never a 404 (capture L001, L007).
func (i *Index) Lookup(ctx context.Context, claims cachetoken.Claims, keys []string, version string) (*Entry, error) {
	scopes := claims.ReadScopes()
	if len(scopes) == 0 || claims.RepositoryID <= 0 {
		return nil, nil
	}
	cleanKeys := make([]string, 0, len(keys))
	for _, key := range keys {
		if key = strings.TrimSpace(key); key != "" {
			cleanKeys = append(cleanKeys, key)
		}
	}
	if len(cleanKeys) == 0 {
		return nil, nil
	}
	verSeg := versionSegment(version)

	// Fast path: resolve the primary key's exact match across all scopes first
	// so warm primary-key hits reuse the exact-key cache and coalesce
	// concurrent lookups without fanning out over every restore key.
	firstKey := cleanKeys[0]
	entry, err := i.resolveExact(ctx, claims, scopes, verSeg, firstKey, version, true)
	if err != nil {
		return nil, err
	}
	if entry != nil {
		i.recordAccess(entry.Object)
		return entry, nil
	}

	// Primary exact missed: evaluate the primary prefix and all fallback keys in
	// parallel while keeping strict key-major, exact-before-prefix, scope-minor
	// precedence.
	fallbackProbes := make([]lookupProbe, 0, (len(cleanKeys)*2-1)*len(scopes))
	firstPrefix := func(saved string) bool { return strings.HasPrefix(saved, firstKey) }
	firstPrefixName := keyPrefixName(firstKey)
	for _, ref := range scopes {
		fallbackProbes = append(fallbackProbes, lookupProbe{ref: ref, encodedKey: firstPrefixName, matches: firstPrefix})
	}
	for _, key := range cleanKeys[1:] {
		k := key
		exact := func(saved string) bool { return saved == k }
		exactName := keyName(k) + "."
		for _, ref := range scopes {
			fallbackProbes = append(fallbackProbes, lookupProbe{ref: ref, encodedKey: exactName, exactKey: k, matches: exact})
		}
		startsWith := func(saved string) bool { return strings.HasPrefix(saved, k) }
		prefixName := keyPrefixName(k)
		for _, ref := range scopes {
			fallbackProbes = append(fallbackProbes, lookupProbe{ref: ref, encodedKey: prefixName, matches: startsWith})
		}
	}
	entry, err = i.runProbes(ctx, claims, verSeg, version, true, fallbackProbes)
	if err != nil {
		return nil, err
	}
	if entry != nil {
		i.recordAccess(entry.Object)
		return entry, nil
	}
	return nil, nil
}

// LookupExact resolves one key with no prefix match, in the same scope order as
// Lookup: own ref, base ref, default branch. The build-system caches use it
// because their keys are content hashes, and a hash that merely starts with
// the one asked for names a different build's output.
func (i *Index) LookupExact(ctx context.Context, claims cachetoken.Claims, key, version string) (*Entry, error) {
	return i.lookupExact(ctx, claims, key, version, true)
}

// LookupExactUnchecked resolves one key with no prefix match and skips the
// extra blob HEAD check. Callers must immediately open the blob and call
// MarkDirty if OpenBlob returns objectstore.ErrNotFound.
func (i *Index) LookupExactUnchecked(ctx context.Context, claims cachetoken.Claims, key, version string) (*Entry, error) {
	return i.lookupExact(ctx, claims, key, version, false)
}

func (i *Index) lookupExact(ctx context.Context, claims cachetoken.Claims, key, version string, verifyBlob bool) (*Entry, error) {
	key = strings.TrimSpace(key)
	scopes := claims.ReadScopes()
	if key == "" || len(scopes) == 0 || claims.RepositoryID <= 0 {
		return nil, nil
	}
	verSeg := versionSegment(version)
	entry, err := i.resolveExact(ctx, claims, scopes, verSeg, key, version, verifyBlob)
	if err != nil {
		return nil, err
	}
	if entry != nil {
		i.recordAccess(entry.Object)
		return entry, nil
	}
	return nil, nil
}

// LookupPrefixUnchecked resolves the newest entry whose key starts with prefix
// across the token's read scopes without issuing impossible exact-match
// listings or a separate blob HEAD. Callers must immediately open the blob and
// call MarkDirty if OpenBlob returns objectstore.ErrNotFound.
func (i *Index) LookupPrefixUnchecked(ctx context.Context, claims cachetoken.Claims, prefix, version string) (*Entry, error) {
	prefix = strings.TrimSpace(prefix)
	scopes := claims.ReadScopes()
	if prefix == "" || len(scopes) == 0 || claims.RepositoryID <= 0 {
		return nil, nil
	}
	verSeg := versionSegment(version)
	startsWith := func(saved string) bool { return strings.HasPrefix(saved, prefix) }
	encoded := keyPrefixName(prefix)
	probes := make([]lookupProbe, len(scopes))
	for idx, ref := range scopes {
		probes[idx] = lookupProbe{ref: ref, encodedKey: encoded, matches: startsWith}
	}
	entry, err := i.runProbes(ctx, claims, verSeg, version, false, probes)
	if err != nil {
		return nil, err
	}
	if entry != nil {
		i.recordAccess(entry.Object)
		return entry, nil
	}
	return nil, nil
}

// MarkDirty schedules repository for the next quota/dangling-entry sweep and
// invalidates its cached exact-key index entries.
func (i *Index) MarkDirty(repository string) {
	i.exact.deleteRepo(repository)
	i.scheduleDirty(repository)
}

// newest lists one scope and returns the most recently created match that the
// token's repository saved. Another repository's entry under the same name is
// read past, as if it were not there: a token never restores an entry saved
// under a different GitHub repository ID, or without one. A token without an
// ID restores nothing.
func (i *Index) newest(ctx context.Context, claims cachetoken.Claims, ref, versionSegment, encodedKey, version string, matches func(savedKey string) bool, verifyBlob bool) (*Entry, error) {
	if claims.RepositoryID <= 0 {
		return nil, nil
	}
	repository := claims.Repository
	prefix := scopePrefix(repository, ref, versionSegment) + encodedKey
	objects, truncated, err := i.store.List(ctx, prefix, i.maxCandidates())
	if err != nil {
		return nil, err
	}
	if truncated {
		i.logger.Warn("cache key prefix has more entries than one listing page",
			"repository", repository, "ref", ref, "candidates", len(objects))
	}

	// The stamp is the creation time subtracted from the largest int64 and
	// printed at a fixed width, so the smallest stamp is the newest entry and a
	// plain string comparison orders them.
	candidates := make([]string, 0, len(objects))
	for _, object := range objects {
		if recencyStamp(object.Key) != "" {
			candidates = append(candidates, object.Key)
		}
	}
	sort.Slice(candidates, func(a, b int) bool {
		return recencyStamp(candidates[a]) < recencyStamp(candidates[b])
	})

	passed := 0
	for _, object := range candidates {
		entry, err := i.candidate(ctx, object, repository, ref, version)
		if err != nil {
			return nil, err
		}
		if entry != nil && !matches(entry.Key) {
			entry = nil // a longer key that shares the listed name; not this lookup's
		}
		if entry != nil {
			if ownedBy(claims, entry) {
				if !verifyBlob {
					return entry, nil
				}
				return i.servable(ctx, entry, repository)
			}
			i.logger.Info("cache lookup read past an entry another repository saved, or one without a repository ID",
				"repository", repository, "repositoryId", claims.RepositoryID,
				"savedBy", entry.RepositoryID, "ref", ref, "key", entry.Key)
		}
		// The newest candidate is the answer almost every time. A lookup reads
		// past it only for one that raced an eviction, one that does not parse,
		// or one another repository saved before the name changed hands, and
		// the first save under the new ID removes those.
		passed++
		if passed >= maxPassedCandidates {
			break
		}
	}
	return nil, nil
}

// loadEntry reads and parses one immutable metadata object, coalescing
// concurrent cold reads through entryFlights and storing valid entries in the
// SIEVE metadata memo.
func (i *Index) loadEntry(ctx context.Context, object string) (*Entry, error) {
	if cached, ok := i.memo.get(object); ok {
		return &cached, nil
	}
	res, err := i.entryFlights.Do(ctx, object, func(flightCtx context.Context) (entryLoadResult, error) {
		if cached, ok := i.memo.get(object); ok {
			return entryLoadResult{entry: cached, found: true}, nil
		}
		body, err := i.store.GetBytes(flightCtx, object, maxEntryMetadataBytes)
		if err != nil {
			if errors.Is(err, objectstore.ErrNotFound) {
				// Raced with an eviction.
				return entryLoadResult{}, nil
			}
			return entryLoadResult{}, err
		}
		var entry Entry
		if err := json.Unmarshal(body, &entry); err != nil {
			i.logger.Warn("cache entry metadata does not parse", "object", object, "error", err)
			return entryLoadResult{}, nil
		}
		entry.Object = object
		if repo, ok := repositoryOf(object, entriesRoot); !ok || strings.EqualFold(entry.Repository, repo) {
			i.memo.put(object, entry)
		}
		return entryLoadResult{entry: entry, found: true}, nil
	})
	if err != nil || !res.found {
		return nil, err
	}
	entry := res.entry
	return &entry, nil
}

// candidate reads one listed entry document, using the immutable metadata memo
// and coalescing concurrent cold fetches. One that has gone or cannot be
// trusted is nil with no error.
func (i *Index) candidate(ctx context.Context, object, repository, ref, version string) (*Entry, error) {
	entry, err := i.loadEntry(ctx, object)
	if err != nil || entry == nil {
		return nil, err
	}
	// Defence in depth: the listing already narrowed by repository, ref and
	// version, so a document that disagrees means the layout and the reader
	// have drifted apart. Refuse it rather than serve another scope's bytes.
	if !strings.EqualFold(entry.Repository, repository) || entry.Ref != ref || entry.Version != version {
		i.logger.Error("cache entry metadata contradicts its own location",
			"object", object, "repository", entry.Repository, "ref", entry.Ref)
		return nil, nil
	}
	return entry, nil
}

// servable answers an entry as a hit only if its bytes are there.
//
// Eviction deletes the metadata before the blob and keeps the blob readable for
// a grace period, so this service never produces a dangling entry; but the
// bucket's lifecycle rule, an operator with the store's own tools, or a store
// that lost an object can. Answering such an entry would hand the job a URL that
// 404s, which some clients survive as a warning and BuildKit does not. One HEAD
// per hit turns every one of those into a miss.
func (i *Index) servable(ctx context.Context, entry *Entry, repository string) (*Entry, error) {
	if _, err := i.store.Stat(ctx, entry.Blob); err != nil {
		if errors.Is(err, objectstore.ErrNotFound) {
			i.logger.Warn("cache entry names a blob that is gone; answering a miss",
				"object", entry.Object, "blob", entry.Blob)
			i.exact.deleteKey(entry.Repository, entry.Version, entry.Key)
			i.exact.deleteBlob(entry.Blob)
			// The next quota tick sweeps this repository, which removes the
			// entry so the key can be saved again.
			i.scheduleDirty(repository)
			return nil, nil
		}
		return nil, err
	}
	return entry, nil
}

// Exists reports whether the given key and version already have an entry in
// the token's write scope. GitHub's cache entries are immutable, and so are
// these: a second save of the same key is refused rather than allowed to
// replace bytes an earlier job already restored.
//
// Every save starts here, so this is also where a repository name changes
// hands: before it answers, the entries another repository saved under the name
// are removed (see claimName). Otherwise a key the earlier repository saved
// would refuse the new repository's save of it for as long as the old entry
// lived. A save the name refuses, from a job of a repository that gave the
// name up to a newer one, is answered as a key that exists: every caller
// already turns that into a skipped save the client does not retry.
//
// It is a check, not a lock. Two jobs reserving the same key at the same
// instant both pass it and both publish, and the newer one wins every later
// restore. That is a wasted upload rather than a security property: what stops
// an untrusted job from writing at all is the permission in its token, which is
// decided before this is ever called.
func (i *Index) Exists(ctx context.Context, claims cachetoken.Claims, key, version string) (bool, error) {
	if err := i.claimName(ctx, claims.Repository, claims.RepositoryID); err != nil {
		if errors.Is(err, ErrNameHeldByNewerRepository) {
			return true, nil
		}
		return false, err
	}
	prefix := scopePrefix(claims.Repository, claims.WriteScope(), versionSegment(version)) +
		keyName(key) + "."
	objects, _, err := i.store.List(ctx, prefix, 1)
	if err != nil {
		return false, err
	}
	return len(objects) > 0, nil
}

// NewBlob starts an upload of an entry's bytes and returns the object key it
// will land at. The blob is written before the metadata that names it, so a
// crash mid-save leaves an unreferenced object for the sweeper to remove (see
// Retention.OrphanGrace) rather than an entry pointing at bytes that are not
// there.
func (i *Index) NewBlob(ctx context.Context, repository string) (string, objectstore.Upload, error) {
	name := make([]byte, 16)
	if _, err := rand.Read(name); err != nil {
		return "", nil, err
	}
	key := "blobs/" + repositorySegment(repository) + "/" + hex.EncodeToString(name)
	upload, err := i.store.NewUpload(ctx, key)
	if err != nil {
		return "", nil, err
	}
	return key, upload, nil
}

// Commit publishes an entry. Everything it needs is already in the bucket; this
// is the write that makes it findable. The entry carries the saving
// repository's ID, and from then on only a token for that ID restores it.
func (i *Index) Commit(ctx context.Context, entry Entry) error {
	if err := cachetoken.ValidateRepository(entry.Repository); err != nil {
		return err
	}
	if entry.Ref == "" {
		return errors.New("a cache entry needs a ref to be scoped by")
	}
	if entry.RepositoryID <= 0 {
		return ErrNoRepositoryID
	}
	// A save that did not start at Exists takes the name here. For one that
	// did, the name is already this ID's and this is a memo read, unless a
	// newer repository took the name since. That save is dropped rather than
	// failed: it is refused for good, the job can do nothing about it, and a
	// failure would only make the client retry. claimName has logged and
	// counted it.
	if err := i.claimName(ctx, entry.Repository, entry.RepositoryID); err != nil {
		if errors.Is(err, ErrNameHeldByNewerRepository) {
			return nil
		}
		return err
	}
	entry.CreatedAt = i.now().UnixMilli()
	body, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	object := scopePrefix(entry.Repository, entry.Ref, versionSegment(entry.Version)) +
		keyName(entry.Key) + "." + recencySuffix(entry.CreatedAt)
	if err := i.store.PutBytes(ctx, object, "application/json", body); err != nil {
		return err
	}
	// Invalidate any cached exact-key resolution for this key so subsequent
	// lookups see the newly published entry immediately.
	i.exact.deleteKey(entry.Repository, entry.Version, entry.Key)
	// The repository just grew. The next quota pass looks at it rather than
	// waiting for the full sweep.
	i.scheduleDirty(entry.Repository)
	return nil
}

// PresignBlob mints the URL a job downloads an entry through. It is a GET for
// exactly one object and it expires (ADR 0007 rule 4).
func (i *Index) PresignBlob(ctx context.Context, blob string, ttl time.Duration) (string, error) {
	return i.store.PresignGet(ctx, blob, ttl)
}

// OpenBlob streams an entry's bytes through this service, for deployments
// whose store is not reachable from the jobs themselves.
func (i *Index) OpenBlob(ctx context.Context, blob string) (io.ReadCloser, int64, error) {
	body, size, err := i.store.Open(ctx, blob)
	if errors.Is(err, objectstore.ErrNotFound) {
		i.exact.deleteBlob(blob)
	}
	return body, size, err
}

// scopePrefix is where one repository's entries for one ref and one version
// live. Everything below is derived from token claims; nothing in it comes
// from a request body, which is what makes rule 1 hold.
func scopePrefix(repository, ref, versionSegment string) string {
	return "entries/" + repositorySegment(repository) + "/" + refSegment(ref) + "/" + versionSegment + "/"
}

// repositorySegment keeps "owner/name" readable in the bucket so an operator
// can write a lifecycle rule per repository. It is safe to interpolate because
// cachetoken.ValidateRepository has already refused anything outside
// [A-Za-z0-9._-], and it is lowercased so two spellings of the same repository
// cannot end up with two caches.
func repositorySegment(repository string) string {
	return strings.ToLower(repository)
}

// refSegment escapes a ref into one path segment. Anything outside the
// unreserved set becomes ~XX, which is reversible, injective, and leaves
// refs/heads/main legible as refs~2Fheads~2Fmain.
func refSegment(ref string) string {
	var out strings.Builder
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '-' {
			out.WriteByte(c)
			continue
		}
		out.WriteString("~")
		out.WriteString(strings.ToUpper(hex.EncodeToString([]byte{c})))
	}
	if out.Len() > 255 {
		// Too long for one segment. "~H" cannot start an escaped ref, whose
		// escapes are "~" and two hex digits, so a hashed ref never meets a
		// spelled-out one. Cutting it into segments instead would let a crafted
		// ref end where another ref's version segment begins.
		sum := sha256.Sum256([]byte(ref))
		return "~H" + hex.EncodeToString(sum[:])
	}
	return out.String()
}

// Object stores bound names: MinIO, which keeps every "/"-separated segment
// as a file or directory name, takes at most 255 bytes per segment and 1024 in
// all (fakes3.ValidObjectName). A key is the client's and runs to 512 bytes, so
// its name is cut to fit both.
const (
	// keySegmentHex is the longest run of a key's hex in one segment: 255 less
	// the dot and recency stamp (17) and the access marker's adoptedSuffix (8).
	keySegmentHex = 230
	// keyPrefixBytes is how much of a key its name spells out. A longer key's
	// name ends in a hash of the whole key instead, so the longest name fits
	// in 1024 bytes beside the longest repository, ref and version segments.
	keyPrefixBytes = 200
)

// keyName is a key's part of its entry's object name: the hex of the key, cut
// into keySegmentHex runs, then for a key longer than keyPrefixBytes a "~" and
// the SHA-256 of the whole key in place of the rest. A key short enough for one
// run (115 bytes) is named exactly as before the cut existed. Hex and "~" never
// contain a dot, so the dot before the recency stamp still ends the key.
func keyName(key string) string {
	if len(key) <= keyPrefixBytes {
		return cutHex(key)
	}
	sum := sha256.Sum256([]byte(key))
	return cutHex(key[:keyPrefixBytes]) + "/~" + hex.EncodeToString(sum[:])
}

// keyPrefixName is the listing prefix of every key name whose key starts with
// prefix. Up to keyPrefixBytes it is exact; past them it lists every key that
// shares those bytes and the lookup compares the saved key itself.
func keyPrefixName(prefix string) string {
	if len(prefix) <= keyPrefixBytes {
		return cutHex(prefix)
	}
	return cutHex(prefix[:keyPrefixBytes]) + "/~"
}

// cutHex hex-encodes s with a "/" after every keySegmentHex characters. The
// cuts sit at fixed offsets, so the cut hex of a prefix is a prefix of the cut
// hex of the whole.
func cutHex(s string) string {
	encoded := hex.EncodeToString([]byte(s))
	var out strings.Builder
	for len(encoded) > keySegmentHex {
		out.WriteString(encoded[:keySegmentHex])
		out.WriteByte('/')
		encoded = encoded[keySegmentHex:]
	}
	out.WriteString(encoded)
	return out.String()
}

// versionSegment hashes the client's version. The captured versions are all
// sha256 hex already (capture L001, L020), but the field is the client's to
// fill and this is an exact-match dimension, so hashing keeps it one safe
// fixed-width segment whatever arrives.
func versionSegment(version string) string {
	sum := sha256.Sum256([]byte(version))
	return hex.EncodeToString(sum[:])
}

// recencySuffix encodes creation time so that lexicographic order is
// newest-first. Listing gives back names, not timestamps, and an object store's
// own modification time is only second-granular; putting the millisecond in the
// name means "the newest match" is decided without a read per candidate and
// without depending on the store's clock.
func recencySuffix(createdAtMillis int64) string {
	return fmt.Sprintf("%016x", uint64(math.MaxInt64-createdAtMillis))
}

func recencyStamp(object string) string {
	dot := strings.LastIndex(object, ".")
	if dot < 0 {
		return ""
	}
	return object[dot+1:]
}
