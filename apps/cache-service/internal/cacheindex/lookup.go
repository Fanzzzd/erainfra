package cacheindex

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Fanzzzd/erainfra/apps/cache-service/internal/objectstore"
	"github.com/Fanzzzd/erainfra/internal/cachetoken"
)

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
		// The cached entry's blob disappeared; servable already invalidated
		// i.exact. Return a cache miss so the caller re-lists and falls back
		// cleanly to remaining scopes or a newer commit.
		return nil, false, nil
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
// prefix-matched (L072 answers a request for `index-D1-1-f921bd05` with
// `index-D1-1-f921bd05#1`) and contains no multi-entry restore_keys case and
// no ref other than refs/heads/main (ADR 0007, "What this did not measure").
// So:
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
	if truncated && len(objects) > 0 {
		// Names sort by key, not by age, so the newest match can be on any page.
		// A failure here costs only the pages it hid: an older match beats a miss.
		// Half the lookup's time stays for reading the entry the first page names.
		listing, cancel := ctx, context.CancelFunc(func() {})
		if deadline, ok := ctx.Deadline(); ok {
			listing, cancel = context.WithTimeout(ctx, time.Until(deadline)/2)
		}
		rest, err := i.listAfter(listing, prefix, objects[len(objects)-1].Key)
		cancel()
		if err != nil {
			i.logger.Warn("list the rest of a cache key prefix; choosing from its first page",
				"repository", repository, "ref", ref, "error", err)
		}
		objects = append(objects, rest...)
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
				served, err := i.servable(ctx, entry, repository)
				if err != nil || served != nil {
					return served, err
				}
			} else {
				i.logger.Info("cache lookup read past an entry another repository saved, or one without a repository ID",
					"repository", repository, "repositoryId", claims.RepositoryID,
					"savedBy", entry.RepositoryID, "ref", ref, "key", entry.Key)
			}
		}
		// The newest candidate is the answer almost every time. A lookup reads
		// past it only for one that raced an eviction, one that does not parse,
		// one whose blob is gone, or one another repository saved before the
		// name changed hands, and the first save under the new ID removes those.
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
// per hit makes a lookup read past every one of those.
func (i *Index) servable(ctx context.Context, entry *Entry, repository string) (*Entry, error) {
	if _, err := i.store.Stat(ctx, entry.Blob); err != nil {
		if errors.Is(err, objectstore.ErrNotFound) {
			i.logger.Warn("cache entry names a blob that is gone; reading past it",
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
