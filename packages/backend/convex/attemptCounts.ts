import type { WithoutSystemFields } from "convex/server";
import { v } from "convex/values";

import type { Doc, Id } from "./_generated/dataModel";
import { internalMutation, type MutationCtx, type QueryCtx } from "./_generated/server";

/**
 * Width of one `attemptCountBuckets` slot. 15 minutes matches every modern IANA
 * timezone offset (including +05:30 and +05:45), so local-midnight queries land
 * on an exact bucket boundary with zero reads from `attempts` and at most 96
 * bucket reads for a 24-hour day (100 on a 25-hour DST fallback day).
 */
export const ATTEMPT_COUNT_BUCKET_MS = 15 * 60_000;

/**
 * Maximum number of 15-minute buckets summed by one `runsToday` query. 256
 * buckets cover 64 hours of non-empty traffic while bounding reads even when a
 * caller passes a far-past timestamp.
 */
export const ATTEMPT_COUNT_MAX_BUCKETS = 256;

/**
 * Maximum number of `attempts` rows read for the partial leading bucket
 * `[since, firstFullAttemptBucket(since))` when a caller passes a `since`
 * timestamp that is not aligned to `ATTEMPT_COUNT_BUCKET_MS`, or for the direct
 * fallback read before `attemptCountState` is initialized.
 */
export const ATTEMPT_COUNT_BOUNDARY_CAP = 1_000;

/** Keep bucket rows for 45 days so `attemptCountBuckets` stays bounded. */
export const ATTEMPT_COUNT_BUCKET_RETENTION_MS = 45 * 24 * 60 * 60_000;

/** Maximum expired bucket rows deleted in one `reconcile.run` transaction. */
export const ATTEMPT_COUNT_PRUNE_BATCH = 200;

/**
 * Lookback window backfilled for pre-deploy Attempts on upgrade (64 hours,
 * matching the full `runsToday` bucket window).
 */
export const ATTEMPT_COUNT_BACKFILL_WINDOW_MS = ATTEMPT_COUNT_MAX_BUCKETS * ATTEMPT_COUNT_BUCKET_MS;

/** Maximum pre-deploy `attempts` rows processed in one backfill mutation. */
export const ATTEMPT_COUNT_BACKFILL_BATCH = 200;

/** Singleton key for `attemptCountState`. */
export const ATTEMPT_COUNT_STATE_KEY = "singleton";

export const attemptCountResultValidator = v.object({
  count: v.number(),
  truncated: v.boolean(),
});

export type AttemptCountResult = {
  count: number;
  truncated: boolean;
};

export type AttemptCountBackfillResult = {
  processed: number;
  done: boolean;
};

/** Start of the 15-minute bucket containing `timestampMs` (epoch ms). */
export function attemptBucketStart(timestampMs: number): number {
  const start = Math.floor(timestampMs / ATTEMPT_COUNT_BUCKET_MS) * ATTEMPT_COUNT_BUCKET_MS;
  return start === 0 ? 0 : start;
}

/**
 * First 15-minute bucket boundary at or after `sinceMs`. Every Attempt with
 * `_creationTime >= firstFullAttemptBucket(sinceMs)` is covered by
 * `attemptCountBuckets`; only `[sinceMs, firstFullAttemptBucket(sinceMs))`
 * requires a bounded boundary read on `attempts`.
 */
export function firstFullAttemptBucket(sinceMs: number): number {
  const start = Math.ceil(sinceMs / ATTEMPT_COUNT_BUCKET_MS) * ATTEMPT_COUNT_BUCKET_MS;
  return start === 0 ? 0 : start;
}

async function addAttemptCountBucketDelta(
  ctx: MutationCtx,
  bucketStartMs: number,
  delta: number,
): Promise<void> {
  if (delta <= 0) return;
  const existing = await ctx.db
    .query("attemptCountBuckets")
    .withIndex("by_bucket_start", (query) => query.eq("bucketStartMs", bucketStartMs))
    .unique();
  if (existing === null) {
    await ctx.db.insert("attemptCountBuckets", { bucketStartMs, count: delta });
    return;
  }
  await ctx.db.patch(existing._id, { count: existing.count + delta });
}

/**
 * Atomically increments the 15-minute bucket covering `timestampMs`.
 */
export async function incrementAttemptCountBucket(
  ctx: MutationCtx,
  timestampMs: number,
): Promise<void> {
  await addAttemptCountBucketDelta(ctx, attemptBucketStart(timestampMs), 1);
}

/**
 * Single owner of Attempt creation writes: inserts the `attempts` row,
 * initializes `attemptCountState` on first live write if absent, and increments
 * its `attemptCountBuckets` counter in the same mutation using the assigned
 * `_creationTime` so buckets stay exact against `by_creation_time`.
 */
export async function insertAttempt(
  ctx: MutationCtx,
  attempt: WithoutSystemFields<Doc<"attempts">>,
): Promise<Id<"attempts">> {
  const attemptId = await ctx.db.insert("attempts", attempt);
  const inserted = await ctx.db.get(attemptId);
  const creationTime = inserted?._creationTime ?? attempt.createdAt;
  const state = await ctx.db
    .query("attemptCountState")
    .withIndex("by_key", (query) => query.eq("key", ATTEMPT_COUNT_STATE_KEY))
    .unique();
  if (state === null) {
    const olderAttempt = await ctx.db
      .query("attempts")
      .withIndex("by_creation_time", (query) => query.lt("_creationTime", creationTime))
      .order("desc")
      .first();
    await ctx.db.insert("attemptCountState", {
      key: ATTEMPT_COUNT_STATE_KEY,
      liveFromMs: creationTime,
      backfillCursor: null,
      backfillFloorMs: olderAttempt === null ? 0 : creationTime,
      backfillDone: olderAttempt === null,
    });
  }
  await incrementAttemptCountBucket(ctx, creationTime);
  return attemptId;
}

/**
 * Backfills one bounded batch of pre-deploy Attempts (`_creationTime < liveFromMs`)
 * within `[targetFloorMs, liveFromMs)` into `attemptCountBuckets`. Strictly disjoint
 * from live `insertAttempt` writes (`_creationTime >= liveFromMs`), so it is
 * idempotent and never double-counts.
 */
export async function backfillAttemptCountBucketsBatch(
  ctx: MutationCtx,
  now: number,
): Promise<AttemptCountBackfillResult> {
  const existingState = await ctx.db
    .query("attemptCountState")
    .withIndex("by_key", (query) => query.eq("key", ATTEMPT_COUNT_STATE_KEY))
    .unique();

  if (existingState !== null && existingState.backfillDone) {
    return { processed: 0, done: true };
  }

  let stateId: Id<"attemptCountState">;
  let liveFromMs: number;
  let cursor: string | null;
  let currentFloorMs: number;

  if (existingState === null) {
    const latestAttempt = await ctx.db
      .query("attempts")
      .withIndex("by_creation_time")
      .order("desc")
      .first();
    if (latestAttempt === null) {
      await ctx.db.insert("attemptCountState", {
        key: ATTEMPT_COUNT_STATE_KEY,
        liveFromMs: now,
        backfillCursor: null,
        backfillFloorMs: 0,
        backfillDone: true,
      });
      return { processed: 0, done: true };
    }
    stateId = await ctx.db.insert("attemptCountState", {
      key: ATTEMPT_COUNT_STATE_KEY,
      liveFromMs: now,
      backfillCursor: null,
      backfillFloorMs: now,
      backfillDone: false,
    });
    const insertedState = await ctx.db.get(stateId);
    // Use the state row's monotonic `_creationTime` so `liveFromMs` stays strictly
    // above every pre-existing Attempt and strictly below every future `insertAttempt`,
    // even when multiple rows are created within the same millisecond.
    liveFromMs =
      insertedState !== null && insertedState._creationTime > latestAttempt._creationTime
        ? insertedState._creationTime
        : Math.max(now, latestAttempt._creationTime + 0.0005);
    cursor = null;
    currentFloorMs = liveFromMs;
  } else {
    stateId = existingState._id;
    liveFromMs = existingState.liveFromMs;
    cursor = existingState.backfillCursor;
    currentFloorMs = existingState.backfillFloorMs;
  }

  const targetFloorMs = attemptBucketStart(
    Math.max(0, liveFromMs - ATTEMPT_COUNT_BACKFILL_WINDOW_MS),
  );
  const page = await ctx.db
    .query("attempts")
    .withIndex("by_creation_time", (query) =>
      query.gte("_creationTime", targetFloorMs).lt("_creationTime", liveFromMs),
    )
    .order("desc")
    .paginate({ numItems: ATTEMPT_COUNT_BACKFILL_BATCH, cursor });

  const deltasByBucket = new Map<number, number>();
  for (const attempt of page.page) {
    const bucketStartMs = attemptBucketStart(attempt._creationTime);
    deltasByBucket.set(bucketStartMs, (deltasByBucket.get(bucketStartMs) ?? 0) + 1);
  }
  for (const [bucketStartMs, delta] of deltasByBucket) {
    await addAttemptCountBucketDelta(ctx, bucketStartMs, delta);
  }

  if (page.isDone) {
    await ctx.db.patch(stateId, {
      liveFromMs,
      backfillCursor: null,
      backfillFloorMs: targetFloorMs,
      backfillDone: true,
    });
    return { processed: page.page.length, done: true };
  }

  const oldestRow = page.page.at(-1);
  const nextFloorMs =
    oldestRow === undefined ? currentFloorMs : Math.min(currentFloorMs, oldestRow._creationTime);
  await ctx.db.patch(stateId, {
    liveFromMs,
    backfillCursor: page.continueCursor,
    backfillFloorMs: nextFloorMs,
    backfillDone: false,
  });
  return { processed: page.page.length, done: false };
}

export const backfillBatch = internalMutation({
  args: {},
  returns: v.object({
    processed: v.number(),
    done: v.boolean(),
  }),
  handler: async (ctx) => backfillAttemptCountBucketsBatch(ctx, Date.now()),
});

/**
 * Counts Attempts created at or after `since` (epoch ms) with bounded database
 * reads: sums maintained buckets at or after `firstFullAttemptBucket(since)`
 * and adds a bounded `attempts` scan only for an unaligned leading fraction (or
 * directly when `attemptCountState` has not been initialized yet). Reports
 * `truncated: true` whenever a read cap, pending/partial backfill, retention
 * floor, or `-Infinity` makes the returned count a lower bound.
 */
export async function countAttemptsSince(
  ctx: Pick<QueryCtx, "db">,
  since: number,
  options?: { maxBuckets?: number; boundaryCap?: number; now?: number },
): Promise<AttemptCountResult> {
  if (Number.isNaN(since) || since === Number.POSITIVE_INFINITY) {
    return { count: 0, truncated: false };
  }
  const isNegativeInfinity = since === Number.NEGATIVE_INFINITY;
  const effectiveSince = isNegativeInfinity ? 0 : since;
  const now = options?.now ?? Date.now();
  const maxBuckets = Math.max(0, Math.floor(options?.maxBuckets ?? ATTEMPT_COUNT_MAX_BUCKETS));
  const boundaryCap = Math.max(0, Math.floor(options?.boundaryCap ?? ATTEMPT_COUNT_BOUNDARY_CAP));
  const retentionFloorMs = now - ATTEMPT_COUNT_BUCKET_RETENTION_MS;

  const state = await ctx.db
    .query("attemptCountState")
    .withIndex("by_key", (query) => query.eq("key", ATTEMPT_COUNT_STATE_KEY))
    .unique();

  if (state === null) {
    const rows = await ctx.db
      .query("attempts")
      .withIndex("by_creation_time", (query) => query.gte("_creationTime", effectiveSince))
      .take(boundaryCap + 1);
    return {
      count: Math.min(rows.length, boundaryCap),
      truncated:
        rows.length > boundaryCap || isNegativeInfinity || effectiveSince < retentionFloorMs,
    };
  }

  const firstFullBucket = firstFullAttemptBucket(effectiveSince);
  const needsBoundary = effectiveSince < firstFullBucket;

  const [buckets, boundaryRows] = await Promise.all([
    ctx.db
      .query("attemptCountBuckets")
      .withIndex("by_bucket_start", (query) => query.gte("bucketStartMs", firstFullBucket))
      .order("desc")
      .take(maxBuckets + 1),
    needsBoundary
      ? ctx.db
          .query("attempts")
          .withIndex("by_creation_time", (query) =>
            query.gte("_creationTime", effectiveSince).lt("_creationTime", firstFullBucket),
          )
          .take(boundaryCap + 1)
      : Promise.resolve([]),
  ]);

  const bucketsTruncated = buckets.length > maxBuckets;
  const boundaryTruncated = needsBoundary && boundaryRows.length > boundaryCap;
  const unbackfilled =
    (!state.backfillDone && effectiveSince < state.liveFromMs) ||
    (state.backfillDone && effectiveSince < state.backfillFloorMs);
  const olderThanRetention = effectiveSince < retentionFloorMs;

  let count = Math.min(boundaryRows.length, boundaryCap);
  const includedBuckets = bucketsTruncated ? buckets.slice(0, maxBuckets) : buckets;
  for (const bucket of includedBuckets) {
    count += bucket.count;
  }

  return {
    count,
    truncated:
      bucketsTruncated ||
      boundaryTruncated ||
      unbackfilled ||
      olderThanRetention ||
      isNegativeInfinity,
  };
}

/**
 * Bounded retention query for `attemptCountBuckets` rows older than
 * `ATTEMPT_COUNT_BUCKET_RETENTION_MS`, called by `reconcile.run`.
 */
export function queryExpiredAttemptCountBuckets(
  ctx: Pick<QueryCtx, "db">,
  now: number,
): Promise<Doc<"attemptCountBuckets">[]> {
  return ctx.db
    .query("attemptCountBuckets")
    .withIndex("by_bucket_start", (query) =>
      query.lt("bucketStartMs", now - ATTEMPT_COUNT_BUCKET_RETENTION_MS),
    )
    .order("asc")
    .take(ATTEMPT_COUNT_PRUNE_BATCH);
}
