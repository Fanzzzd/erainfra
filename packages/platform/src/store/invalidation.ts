// Scoped read/write tracking and inverted subscription indexing for live-query invalidation.
//
// Each query transaction records the document IDs it fetched via `get()` and the index key ranges
// `[lo, hi)` it scanned. Each commit emits the IDs it wrote and all affected index keys (both old
// and new keys for updates, old keys for deletes, new keys for inserts). A live query only re-runs
// when its read set overlaps the commit's changes.
//
// SubscriptionIndex indexes active subscriptions by document ID, exact equality-prefix key,
// bounded index range (further bucketed by leading equality fields), and full table scan, so
// matching a commit touches only the affected candidate set instead of scanning every session.

import { commonEncodedFieldPrefix, encodedFieldDepth, encodedFieldEndOffsets } from "./keys.ts";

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

type RangeEntry<T> = {
  entry: T;
  lo: string;
  hi: string;
};

type ExactRegistration = {
  tableIndex: string;
  prefix: string;
  depth: number;
};

type RangeRegistration<T> = {
  tableIndex: string;
  prefix: string;
  depth: number;
  rangeEntry: RangeEntry<T>;
};

type Registration<T> = {
  docIds: string[];
  tableScans: string[];
  exactKeys: ExactRegistration[];
  ranges: RangeRegistration<T>[];
};

type IndexBucketMeta = {
  table: string;
  exactDepthCounts: Map<number, number>;
  rangeDepthCounts: Map<number, number>;
  /** Unique positive depths present across exact and range buckets, for allocation-free matching. */
  depths: number[];
  exactDepthMask: number;
  rangeDepthMask: number;
  hasUnscopedRanges: boolean;
  maxDepth: number;
};

export type SubscriptionIndexStats = {
  entries: number;
  docIds: number;
  exactIndexKeys: number;
  indexRanges: number;
  tableScans: number;
  trackedIndexes: number;
};

function addToBucket<K, V>(map: Map<K, Set<V>>, key: K, value: V): boolean {
  let set = map.get(key);
  if (!set) {
    set = new Set();
    map.set(key, set);
  }
  if (set.has(value)) return false;
  set.add(value);
  return true;
}

function removeFromBucket<K, V>(map: Map<K, Set<V>>, key: K, value: V): void {
  const set = map.get(key);
  if (!set) return;
  set.delete(value);
  if (set.size === 0) map.delete(key);
}

function addToNestedBucket<V>(
  outer: Map<string, Map<string, Set<V>>>,
  outerKey: string,
  innerKey: string,
  value: V,
): boolean {
  let inner = outer.get(outerKey);
  if (!inner) {
    inner = new Map();
    outer.set(outerKey, inner);
  }
  return addToBucket(inner, innerKey, value);
}

function removeFromNestedBucket<V>(
  outer: Map<string, Map<string, Set<V>>>,
  outerKey: string,
  innerKey: string,
  value: V,
): void {
  const inner = outer.get(outerKey);
  if (!inner) return;
  removeFromBucket(inner, innerKey, value);
  if (inner.size === 0) outer.delete(outerKey);
}

function rebuildMetaCache(meta: IndexBucketMeta): void {
  meta.depths.length = 0;
  meta.exactDepthMask = 0;
  meta.rangeDepthMask = 0;
  meta.hasUnscopedRanges = meta.rangeDepthCounts.has(0);
  let maxDepth = 0;
  const seen = new Set<number>();
  for (const depth of meta.exactDepthCounts.keys()) {
    seen.add(depth);
    if (depth < 31) meta.exactDepthMask |= 1 << depth;
    if (depth > maxDepth) maxDepth = depth;
  }
  for (const depth of meta.rangeDepthCounts.keys()) {
    if (depth === 0) continue;
    seen.add(depth);
    if (depth < 31) meta.rangeDepthMask |= 1 << depth;
    if (depth > maxDepth) maxDepth = depth;
  }
  for (const depth of seen) meta.depths.push(depth);
  meta.maxDepth = maxDepth;
}

/**
 * Inverted index over live-query subscriptions for O(1) point-get and equality-prefix matching.
 *
 * Subscriptions are classified across four buckets:
 * - `byDocId`: point `db.get(id)` reads -> O(1) lookup by mutated document ID.
 * - `byExactIndexKey`: equality index ranges (`[prefix, prefix + "g")`, such as `by_token` or
 *   `(machineId, state)` prefix lookups) -> O(1) lookup by `table\0index` then `prefix`.
 * - `byIndexRange`: bounded ranges `[lo, hi)`, bucketed by `table\0index` then `commonPrefix`
 *   when `lo` and `hi` share leading equality fields, or `""` otherwise.
 * - `byTableScan`: unbounded table scans (`lo === "" && hi === "g"`), bucketed by `table`.
 */
export class SubscriptionIndex<T> {
  private readonly byDocId = new Map<string, Set<T>>();
  private readonly byExactIndexKey = new Map<string, Map<string, Set<T>>>();
  private readonly byIndexRange = new Map<string, Map<string, Set<RangeEntry<T>>>>();
  private readonly byTableScan = new Map<string, Set<T>>();
  private readonly indexMeta = new Map<string, IndexBucketMeta>();
  private readonly entries = new Map<T, Registration<T>>();
  private readonly offsetScratch: number[] = [];

  private getOrCreateMeta(tableIndex: string, table: string): IndexBucketMeta {
    let meta = this.indexMeta.get(tableIndex);
    if (!meta) {
      meta = {
        table,
        exactDepthCounts: new Map(),
        rangeDepthCounts: new Map(),
        depths: [],
        exactDepthMask: 0,
        rangeDepthMask: 0,
        hasUnscopedRanges: false,
        maxDepth: 0,
      };
      this.indexMeta.set(tableIndex, meta);
    }
    return meta;
  }

  private bumpDepth(
    meta: IndexBucketMeta,
    counts: Map<number, number>,
    depth: number,
    delta: 1 | -1,
    tableIndex: string,
  ): void {
    const next = (counts.get(depth) ?? 0) + delta;
    if (next <= 0) {
      counts.delete(depth);
      if (meta.exactDepthCounts.size === 0 && meta.rangeDepthCounts.size === 0) {
        this.indexMeta.delete(tableIndex);
        return;
      }
      rebuildMetaCache(meta);
    } else {
      const added = !counts.has(depth);
      counts.set(depth, next);
      if (added) rebuildMetaCache(meta);
    }
  }

  /** Registers or replaces the read set tracked for `entry`. */
  update(entry: T, reads: ReadSet): void {
    if (this.entries.has(entry)) this.delete(entry);
    if (reads.ids.size === 0 && reads.ranges.length === 0) return;

    const reg: Registration<T> = {
      docIds: [],
      tableScans: [],
      exactKeys: [],
      ranges: [],
    };

    for (const id of reads.ids) {
      if (addToBucket(this.byDocId, id, entry)) reg.docIds.push(id);
    }

    for (let i = 0; i < reads.ranges.length; i++) {
      const r = reads.ranges[i];
      if (r.lo === "" && r.hi === "g") {
        if (addToBucket(this.byTableScan, r.table, entry)) reg.tableScans.push(r.table);
        continue;
      }
      // Half-open [lo, hi) with lo >= hi matches no key.
      if (r.lo >= r.hi) continue;

      if (r.lo.length > 0 && r.hi === `${r.lo}g`) {
        const depth = encodedFieldDepth(r.lo);
        if (depth > 0) {
          if (addToNestedBucket(this.byExactIndexKey, r.tableIndex, r.lo, entry)) {
            const meta = this.getOrCreateMeta(r.tableIndex, r.table);
            this.bumpDepth(meta, meta.exactDepthCounts, depth, 1, r.tableIndex);
            reg.exactKeys.push({ tableIndex: r.tableIndex, prefix: r.lo, depth });
          }
          continue;
        }
      }

      const common = commonEncodedFieldPrefix(r.lo, r.hi);
      const rangeEntry: RangeEntry<T> = { entry, lo: r.lo, hi: r.hi };
      addToNestedBucket(this.byIndexRange, r.tableIndex, common.prefix, rangeEntry);
      const meta = this.getOrCreateMeta(r.tableIndex, r.table);
      this.bumpDepth(meta, meta.rangeDepthCounts, common.depth, 1, r.tableIndex);
      reg.ranges.push({
        tableIndex: r.tableIndex,
        prefix: common.prefix,
        depth: common.depth,
        rangeEntry,
      });
    }

    if (
      reg.docIds.length > 0 ||
      reg.tableScans.length > 0 ||
      reg.exactKeys.length > 0 ||
      reg.ranges.length > 0
    ) {
      this.entries.set(entry, reg);
    }
  }

  /** Removes `entry` from every bucket and releases empty buckets immediately. */
  delete(entry: T): void {
    const reg = this.entries.get(entry);
    if (!reg) return;
    this.entries.delete(entry);

    for (let i = 0; i < reg.docIds.length; i++) {
      removeFromBucket(this.byDocId, reg.docIds[i], entry);
    }
    for (let i = 0; i < reg.tableScans.length; i++) {
      removeFromBucket(this.byTableScan, reg.tableScans[i], entry);
    }
    for (let i = 0; i < reg.exactKeys.length; i++) {
      const ex = reg.exactKeys[i];
      removeFromNestedBucket(this.byExactIndexKey, ex.tableIndex, ex.prefix, entry);
      const meta = this.indexMeta.get(ex.tableIndex);
      if (meta) this.bumpDepth(meta, meta.exactDepthCounts, ex.depth, -1, ex.tableIndex);
    }
    for (let i = 0; i < reg.ranges.length; i++) {
      const rg = reg.ranges[i];
      removeFromNestedBucket(this.byIndexRange, rg.tableIndex, rg.prefix, rg.rangeEntry);
      const meta = this.indexMeta.get(rg.tableIndex);
      if (meta) this.bumpDepth(meta, meta.rangeDepthCounts, rg.depth, -1, rg.tableIndex);
    }
  }

  /** Returns every registered entry whose read set overlaps `change`. */
  match(change: CommitChange, out: Set<T> = new Set<T>()): Set<T> {
    if (this.byDocId.size > 0 && change.ids.size > 0) {
      for (const id of change.ids) {
        const subs = this.byDocId.get(id);
        if (subs) {
          for (const entry of subs) out.add(entry);
        }
      }
    }

    if (change.tables.size === 0) return out;

    if (this.byTableScan.size > 0) {
      for (const table of change.tables) {
        const subs = this.byTableScan.get(table);
        if (subs) {
          for (const entry of subs) out.add(entry);
        }
      }
    }

    if (this.indexMeta.size === 0 || change.indexKeys.size === 0) return out;

    const offsets = this.offsetScratch;
    for (const [tableIndex, keys] of change.indexKeys) {
      if (keys.length === 0) continue;
      const meta = this.indexMeta.get(tableIndex);
      if (!meta || !change.tables.has(meta.table)) continue;

      const exactMap = this.byExactIndexKey.get(tableIndex);
      const rangeMap = this.byIndexRange.get(tableIndex);

      if (meta.hasUnscopedRanges && rangeMap) {
        const bucket = rangeMap.get("");
        if (bucket) {
          for (const re of bucket) {
            if (out.has(re.entry)) continue;
            for (let i = 0; i < keys.length; i++) {
              const k = keys[i];
              if (k >= re.lo && k < re.hi) {
                out.add(re.entry);
                break;
              }
            }
          }
        }
      }

      if (meta.maxDepth === 0) continue;

      const depths = meta.depths;
      const exactMask = meta.exactDepthMask;
      const rangeMask = meta.rangeDepthMask;
      for (let i = 0; i < keys.length; i++) {
        const k = keys[i];
        const count = encodedFieldEndOffsets(k, meta.maxDepth, offsets);

        for (let di = 0; di < depths.length; di++) {
          const d = depths[di];
          if (d > count) continue;
          const end = offsets[d - 1];
          const prefix = k.slice(0, end);

          if (exactMap && (d < 31 ? (exactMask & (1 << d)) !== 0 : meta.exactDepthCounts.has(d))) {
            // Guarantee k < prefix + "g" even for synthetic non-hex keys.
            if (k.length === end || k.charCodeAt(end) < 0x67) {
              const subs = exactMap.get(prefix);
              if (subs) {
                for (const entry of subs) out.add(entry);
              }
            }
          }

          if (rangeMap && (d < 31 ? (rangeMask & (1 << d)) !== 0 : meta.rangeDepthCounts.has(d))) {
            const bucket = rangeMap.get(prefix);
            if (bucket) {
              for (const re of bucket) {
                if (!out.has(re.entry) && k >= re.lo && k < re.hi) out.add(re.entry);
              }
            }
          }
        }
      }
    }

    return out;
  }

  /** Bucket counts for diagnostics and leak checks. */
  stats(): SubscriptionIndexStats {
    let exactIndexKeys = 0;
    for (const inner of this.byExactIndexKey.values()) exactIndexKeys += inner.size;
    let indexRanges = 0;
    for (const inner of this.byIndexRange.values()) indexRanges += inner.size;
    return {
      entries: this.entries.size,
      docIds: this.byDocId.size,
      exactIndexKeys,
      indexRanges,
      tableScans: this.byTableScan.size,
      trackedIndexes: this.indexMeta.size,
    };
  }
}
