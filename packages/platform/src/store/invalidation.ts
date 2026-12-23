// Scoped read/write tracking for live-query invalidation.
//
// Each query transaction records the document IDs it fetched via `get()` and the index key ranges
// `[lo, hi)` it scanned. Each commit emits the IDs it wrote and all affected index keys (both old
// and new keys for updates, old keys for deletes, new keys for inserts). A live query only re-runs
// when its read set overlaps the commit's changes.

export type ReadRange = {
  table: string;
  index: string;
  tableIndex: string;
  lo: string;
  hi: string;
};

export type ReadSet = {
  /** Tables touched by scan ranges or get() of known-table IDs. */
  tables: Set<string>;
  /** Document IDs read via get(). */
  ids: Set<string>;
  /** Index key ranges [lo, hi) read via scan(). */
  ranges: ReadRange[];
};

export type CommitChange = {
  tables: ReadonlySet<string>;
  ids: ReadonlySet<string>;
  /** Map from `${table}\0${index}` to all affected keys (old and new). */
  indexKeys: ReadonlyMap<string, readonly string[]>;
};

export type MutableCommitChange = {
  tables: Set<string>;
  ids: Set<string>;
  indexKeys: Map<string, string[]>;
};

export const EMPTY_COMMIT_CHANGE: CommitChange = {
  tables: new Set<string>(),
  ids: new Set<string>(),
  indexKeys: new Map<string, readonly string[]>(),
};

export function createReadSet(): ReadSet {
  return { tables: new Set<string>(), ids: new Set<string>(), ranges: [] };
}

export function cloneCommitChange(change: CommitChange): MutableCommitChange {
  const indexKeys = new Map<string, string[]>();
  for (const [k, v] of change.indexKeys) indexKeys.set(k, [...v]);
  return {
    tables: new Set(change.tables),
    ids: new Set(change.ids),
    indexKeys,
  };
}

export function mergeCommitChange(target: MutableCommitChange, change: CommitChange): void {
  for (const t of change.tables) target.tables.add(t);
  for (const id of change.ids) target.ids.add(id);
  for (const [k, keys] of change.indexKeys) {
    const existing = target.indexKeys.get(k);
    if (existing) {
      for (let i = 0; i < keys.length; i++) existing.push(keys[i]);
    } else {
      target.indexKeys.set(k, [...keys]);
    }
  }
}

export function readSetOverlaps(reads: ReadSet, change: CommitChange): boolean {
  if (reads.ids.size > 0 && change.ids.size > 0) {
    if (reads.ids.size <= change.ids.size) {
      for (const id of reads.ids) if (change.ids.has(id)) return true;
    } else {
      for (const id of change.ids) if (reads.ids.has(id)) return true;
    }
  }
  if (reads.ranges.length === 0 || change.tables.size === 0) return false;
  let tableHit = false;
  if (reads.tables.size <= change.tables.size) {
    for (const t of reads.tables) {
      if (change.tables.has(t)) {
        tableHit = true;
        break;
      }
    }
  } else {
    for (const t of change.tables) {
      if (reads.tables.has(t)) {
        tableHit = true;
        break;
      }
    }
  }
  if (!tableHit) return false;
  for (let i = 0; i < reads.ranges.length; i++) {
    const r = reads.ranges[i];
    if (!change.tables.has(r.table)) continue;
    if (r.lo === "" && r.hi === "g") return true;
    const keys = change.indexKeys.get(r.tableIndex);
    if (!keys) continue;
    for (let j = 0; j < keys.length; j++) {
      const k = keys[j];
      if (k >= r.lo && k < r.hi) return true;
    }
  }
  return false;
}
