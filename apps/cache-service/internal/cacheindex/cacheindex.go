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

// MarkDirty schedules repository for the next quota/dangling-entry sweep and
// invalidates its cached exact-key index entries.
func (i *Index) MarkDirty(repository string) {
	i.exact.deleteRepo(repository)
	i.scheduleDirty(repository)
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
