import type { WithoutSystemFields } from "convex/server";

import type { Doc, Id } from "./_generated/dataModel";
import type { MutationCtx, QueryCtx } from "./_generated/server";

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
 * timestamp that is not aligned to `ATTEMPT_COUNT_BUCKET_MS`.
 */
export const ATTEMPT_COUNT_BOUNDARY_CAP = 1_000;

/** Keep bucket rows for 45 days so `attemptCountBuckets` stays bounded. */
export const ATTEMPT_COUNT_BUCKET_RETENTION_MS = 45 * 24 * 60 * 60_000;

/** Maximum expired bucket rows deleted in one `reconcile.run` transaction. */
export const ATTEMPT_COUNT_PRUNE_BATCH = 200;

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

/**
 * Atomically increments the 15-minute bucket covering `timestampMs`.
 */
export async function incrementAttemptCountBucket(
  ctx: MutationCtx,
  timestampMs: number,
): Promise<void> {
  const bucketStartMs = attemptBucketStart(timestampMs);
  const existing = await ctx.db
    .query("attemptCountBuckets")
    .withIndex("by_bucket_start", (query) => query.eq("bucketStartMs", bucketStartMs))
    .unique();
  if (existing === null) {
    await ctx.db.insert("attemptCountBuckets", { bucketStartMs, count: 1 });
    return;
  }
  await ctx.db.patch(existing._id, { count: existing.count + 1 });
}

/**
 * Single owner of Attempt creation writes: inserts the `attempts` row and
 * increments its `attemptCountBuckets` counter in the same mutation using the
 * assigned `_creationTime` so buckets stay exact against `by_creation_time`.
 */
export async function insertAttempt(
  ctx: MutationCtx,
  attempt: WithoutSystemFields<Doc<"attempts">>,
): Promise<Id<"attempts">> {
  const attemptId = await ctx.db.insert("attempts", attempt);
  const inserted = await ctx.db.get(attemptId);
  await incrementAttemptCountBucket(ctx, inserted?._creationTime ?? attempt.createdAt);
  return attemptId;
}

/**
 * Counts Attempts created at or after `since` (epoch ms) with bounded database
 * reads: sums maintained buckets at or after `firstFullAttemptBucket(since)`
 * and adds a bounded `attempts` scan only for an unaligned leading fraction.
 */
export async function countAttemptsSince(
  ctx: Pick<QueryCtx, "db">,
  since: number,
  options?: { maxBuckets?: number; boundaryCap?: number },
): Promise<number> {
  if (Number.isNaN(since) || since === Number.POSITIVE_INFINITY) return 0;
  const effectiveSince = since === Number.NEGATIVE_INFINITY ? 0 : since;
  const maxBuckets = options?.maxBuckets ?? ATTEMPT_COUNT_MAX_BUCKETS;
  const boundaryCap = options?.boundaryCap ?? ATTEMPT_COUNT_BOUNDARY_CAP;

  const firstFullBucket = firstFullAttemptBucket(effectiveSince);
  const needsBoundary = effectiveSince < firstFullBucket && boundaryCap > 0;

  const [buckets, boundaryRows] = await Promise.all([
    maxBuckets > 0
      ? ctx.db
          .query("attemptCountBuckets")
          .withIndex("by_bucket_start", (query) => query.gte("bucketStartMs", firstFullBucket))
          .order("desc")
          .take(maxBuckets)
      : Promise.resolve([]),
    needsBoundary
      ? ctx.db
          .query("attempts")
          .withIndex("by_creation_time", (query) =>
            query.gte("_creationTime", effectiveSince).lt("_creationTime", firstFullBucket),
          )
          .take(boundaryCap)
      : Promise.resolve([]),
  ]);

  let count = boundaryRows.length;
  for (const bucket of buckets) {
    count += bucket.count;
  }
  return count;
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
