package cacheindex

import (
	"context"
	"strings"

	"github.com/Fanzzzd/erainfra/apps/cache-service/internal/objectstore"
)

// Match selects entries for the admin API. Every field narrows; an empty field
// matches anything. Exactly one of Key, Prefix and All is set for a delete.
type Match struct {
	// Key matches the cache key exactly.
	Key string
	// Prefix matches cache keys that start with it.
	Prefix string
	// Search matches cache keys that contain it.
	Search string
	// Version matches the client's version string exactly.
	Version string
	// Ref matches the scope an entry was saved under, such as refs/heads/main.
	Ref string
	// RepositoryID matches entries saved by that GitHub repository ID. Zero
	// matches any.
	RepositoryID int64
	// All is the explicit "every entry", for clearing a repository.
	All bool
}

// Matches reports whether a record is selected.
func (m Match) Matches(record Record) bool {
	if m.Key != "" && record.Key != m.Key {
		return false
	}
	if m.Prefix != "" && !strings.HasPrefix(record.Key, m.Prefix) {
		return false
	}
	if m.Search != "" && !strings.Contains(record.Key, m.Search) {
		return false
	}
	if m.Version != "" && record.Version != m.Version {
		return false
	}
	if m.Ref != "" && record.Ref != m.Ref {
		return false
	}
	if m.RepositoryID != 0 && record.RepositoryID != m.RepositoryID {
		return false
	}
	return true
}

// matchEntryPrefix narrows an S3 entry listing to the deepest path prefix that
// match fixes structurally (repository, ref, version, key/prefix).
func matchEntryPrefix(repository string, match Match) string {
	prefix := entriesRoot + repositorySegment(repository) + "/"
	if match.Ref == "" {
		return prefix
	}
	prefix += refSegment(match.Ref) + "/"
	if match.Version == "" {
		return prefix
	}
	prefix += versionSegment(match.Version) + "/"
	if match.Key != "" {
		return prefix + keyName(match.Key) + "."
	}
	if match.Prefix != "" {
		return prefix + keyPrefixName(match.Prefix)
	}
	return prefix
}

// matchObjectKey reports whether an entry object key can satisfy match's
// structural fields (Ref, Version, Key, Prefix), so non-matching entries are
// skipped before fetching their metadata documents from the store.
func matchObjectKey(object, repoSeg string, match Match) bool {
	rest, ok := strings.CutPrefix(object, entriesRoot+repoSeg+"/")
	if !ok {
		return false
	}
	refSeg, rest, ok := strings.Cut(rest, "/")
	if !ok {
		return false
	}
	if match.Ref != "" && refSeg != refSegment(match.Ref) {
		return false
	}
	verSeg, keyRest, ok := strings.Cut(rest, "/")
	if !ok {
		return false
	}
	if match.Version != "" && verSeg != versionSegment(match.Version) {
		return false
	}
	if match.Key != "" && !strings.HasPrefix(keyRest, keyName(match.Key)+".") {
		return false
	}
	if match.Prefix != "" && !strings.HasPrefix(keyRest, keyPrefixName(match.Prefix)) {
		return false
	}
	return true
}

func (i *Index) entriesForMatch(ctx context.Context, repository string, match Match, withAccess bool) ([]Record, error) {
	repoSeg := repositorySegment(repository)
	entryPrefix := matchEntryPrefix(repository, match)
	listed, err := i.listAll(ctx, entryPrefix)
	if err != nil {
		return nil, err
	}
	snap := &snapshot{
		repository: repoSeg,
		markers:    map[string]objectstore.Object{},
		adopted:    map[string]objectstore.Object{},
	}
	for _, object := range listed {
		if matchObjectKey(object.Key, repoSeg, match) {
			snap.entries = append(snap.entries, object.Key)
		}
	}
	if len(snap.entries) == 0 {
		return []Record{}, nil
	}
	if withAccess {
		markers, err := i.listAll(ctx, accessRoot+entryPrefix)
		if err != nil {
			return nil, err
		}
		for _, object := range markers {
			entryObject := strings.TrimPrefix(object.Key, accessRoot)
			if adoptedOf, isAdoption := strings.CutSuffix(entryObject, adoptedSuffix); isAdoption {
				snap.adopted[adoptedOf] = object
				continue
			}
			snap.markers[entryObject] = object
		}
	}
	records, err := i.records(ctx, snap)
	if err != nil {
		return nil, err
	}
	selected := make([]Record, 0, len(records))
	for _, record := range records {
		if match.Matches(record) {
			selected = append(selected, record)
		}
	}
	return selected, nil
}

// Entries lists one repository's entries that match. The repository is always
// explicit: there is no call that reaches across repositories.
func (i *Index) Entries(ctx context.Context, repository string, match Match) ([]Record, error) {
	return i.entriesForMatch(ctx, repository, match, true)
}

// Remove deletes one repository's entries that match, through the same path
// eviction takes: a restore after this returns is a miss, and the bytes go once
// nothing can still be downloading them.
func (i *Index) Remove(ctx context.Context, repository string, match Match) ([]Record, error) {
	selected, err := i.Entries(ctx, repository, match)
	if err != nil {
		return nil, err
	}
	removed := make([]Record, 0, len(selected))
	for _, record := range selected {
		if err := i.evict(ctx, record); err != nil {
			i.exact.deleteMatch(repository, match)
			return removed, err
		}
		removed = append(removed, record)
	}
	i.exact.deleteMatch(repository, match)
	if len(removed) > 0 {
		i.scheduleDirty(repository)
	}
	return removed, nil
}

// RemoveMatching lists matching entries in a single narrowed pass without
// reading access markers, filters them with keep (when non-nil), and evicts
// each accepted record directly.
func (i *Index) RemoveMatching(ctx context.Context, repository string, match Match, keep func(Record) bool) ([]Record, error) {
	selected, err := i.entriesForMatch(ctx, repository, match, false)
	if err != nil {
		return nil, err
	}
	removed := make([]Record, 0, len(selected))
	for _, record := range selected {
		if keep != nil && !keep(record) {
			continue
		}
		if err := i.evict(ctx, record); err != nil {
			i.exact.deleteMatch(repository, match)
			return removed, err
		}
		removed = append(removed, record)
	}
	i.exact.deleteMatch(repository, match)
	if len(removed) > 0 {
		i.scheduleDirty(repository)
	}
	return removed, nil
}
