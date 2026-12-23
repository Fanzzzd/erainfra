package cacheindex

import (
	"hash/fnv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultExactCacheTTL is how long a positive exact-key index resolution is
// retained in memory before re-listing the store. A short TTL bounds
// multi-replica staleness while eliminating repeated S3 metadata listings on
// hot build-cache and actions/cache lookups. Set ExactCacheTTL <= 0 to disable.
const DefaultExactCacheTTL = 5 * time.Second

const (
	// maxExactCacheEntries bounds distinct (repository, version, key) slots.
	maxExactCacheEntries = 16384
	// maxExactScopeBindings bounds distinct (read-scopes, repositoryID)
	// bindings stored under one (repository, version, key) slot.
	maxExactScopeBindings = 8
	exactGenStripes       = 64
)

type exactCacheKey struct {
	repo    string
	version string
	key     string
}

type exactScopeBinding struct {
	scopes    string
	repoID    int64
	object    string
	blob      string
	cachedAt  time.Time
	expiresAt time.Time
}

// exactIndexCache is a bounded SIEVE-backed positive cache mapping an exact
// lookup (repository, read-scopes, repositoryID, version, key) to the winning
// metadata object key for a short TTL.
//
// Striped per-repository invalidation generations prevent a concurrent in-flight
// S3 listing from repopulating an entry after Commit, Remove, MarkDirty, or
// OpenBlob ErrNotFound invalidated it.
type exactIndexCache struct {
	once      sync.Once
	cache     *sieveCache[exactCacheKey, []exactScopeBinding]
	globalGen atomic.Uint64
	repoGens  [exactGenStripes]atomic.Uint64
}

func (c *exactIndexCache) ensure() *sieveCache[exactCacheKey, []exactScopeBinding] {
	c.once.Do(func() {
		c.cache = newSieveCache[exactCacheKey, []exactScopeBinding](maxExactCacheEntries)
	})
	return c.cache
}

func exactGenStripe(repoSeg string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(repoSeg))
	return h.Sum64() & (exactGenStripes - 1)
}

func (c *exactIndexCache) generation(repoSeg string) uint64 {
	return c.globalGen.Load() + c.repoGens[exactGenStripe(repoSeg)].Load()
}

func (c *exactIndexCache) bumpRepo(repoSeg string) {
	c.repoGens[exactGenStripe(repoSeg)].Add(1)
}

func (c *exactIndexCache) get(repoSeg, verSeg, key, scopesKey string, repoID int64, now time.Time) (string, bool) {
	bindings, ok := c.ensure().Get(exactCacheKey{repo: repoSeg, version: verSeg, key: key})
	if !ok {
		return "", false
	}
	for _, b := range bindings {
		if b.scopes == scopesKey && b.repoID == repoID && !now.Before(b.cachedAt) && now.Before(b.expiresAt) {
			return b.object, true
		}
	}
	return "", false
}

func (c *exactIndexCache) putIfUnchanged(
	expectedGen uint64,
	repoSeg, verSeg, key, scopesKey string,
	repoID int64,
	object, blob string,
	now time.Time,
	ttl time.Duration,
) {
	if ttl <= 0 || object == "" || repoID <= 0 {
		return
	}
	expires := now.Add(ttl)
	k := exactCacheKey{repo: repoSeg, version: verSeg, key: key}
	c.ensure().Upsert(k, func(cur []exactScopeBinding, exists bool) ([]exactScopeBinding, bool) {
		if c.generation(repoSeg) != expectedGen {
			return cur, exists
		}
		next := make([]exactScopeBinding, 0, min(len(cur)+1, maxExactScopeBindings))
		for _, b := range cur {
			if now.Before(b.cachedAt) || !now.Before(b.expiresAt) {
				continue
			}
			if b.scopes == scopesKey && b.repoID == repoID {
				continue
			}
			next = append(next, b)
		}
		if len(next) >= maxExactScopeBindings {
			next = next[len(next)-(maxExactScopeBindings-1):]
		}
		next = append(next, exactScopeBinding{
			scopes:    scopesKey,
			repoID:    repoID,
			object:    object,
			blob:      blob,
			cachedAt:  now,
			expiresAt: expires,
		})
		return next, true
	})
}

func (c *exactIndexCache) deleteKey(repository, version, key string) {
	repoSeg := repositorySegment(repository)
	c.bumpRepo(repoSeg)
	c.ensure().Delete(exactCacheKey{
		repo:    repoSeg,
		version: versionSegment(version),
		key:     strings.TrimSpace(key),
	})
}

func (c *exactIndexCache) deleteRepo(repository string) {
	repoSeg := repositorySegment(repository)
	c.bumpRepo(repoSeg)
	c.ensure().DeleteFunc(func(k exactCacheKey, _ []exactScopeBinding) bool {
		return k.repo == repoSeg
	})
}

func (c *exactIndexCache) deleteBlob(blob string) {
	if blob == "" {
		return
	}
	if repo, ok := repositoryOf(blob, blobsRoot); ok {
		c.bumpRepo(repo)
	} else {
		c.globalGen.Add(1)
	}
	c.ensure().DeleteFunc(func(_ exactCacheKey, bindings []exactScopeBinding) bool {
		for _, b := range bindings {
			if b.blob == blob {
				return true
			}
		}
		return false
	})
}

func (c *exactIndexCache) deleteMatch(repository string, match Match) {
	repoSeg := repositorySegment(repository)
	c.bumpRepo(repoSeg)
	verSeg := ""
	if match.Version != "" {
		verSeg = versionSegment(match.Version)
	}
	if match.Key != "" && match.Version != "" {
		c.ensure().Delete(exactCacheKey{repo: repoSeg, version: verSeg, key: match.Key})
		return
	}
	c.ensure().DeleteFunc(func(k exactCacheKey, bindings []exactScopeBinding) bool {
		if k.repo != repoSeg {
			return false
		}
		if verSeg != "" && k.version != verSeg {
			return false
		}
		if match.Key != "" && k.key != match.Key {
			return false
		}
		if match.Prefix != "" && !strings.HasPrefix(k.key, match.Prefix) {
			return false
		}
		if match.Search != "" && !strings.Contains(k.key, match.Search) {
			return false
		}
		if match.RepositoryID != 0 {
			matched := false
			for _, b := range bindings {
				if b.repoID == match.RepositoryID {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		}
		return true
	})
}

func (c *exactIndexCache) keepOnly(repository string, live map[string]bool) {
	repoSeg := ""
	if repository != "" {
		repoSeg = repositorySegment(repository)
		c.bumpRepo(repoSeg)
	} else {
		c.globalGen.Add(1)
	}
	c.ensure().DeleteFunc(func(k exactCacheKey, bindings []exactScopeBinding) bool {
		if repoSeg != "" && k.repo != repoSeg {
			return false
		}
		for _, b := range bindings {
			if !live[b.object] {
				return true
			}
		}
		return false
	})
}

func scopeListKey(scopes []string) string {
	if len(scopes) == 1 {
		return scopes[0]
	}
	return strings.Join(scopes, "\x00")
}
