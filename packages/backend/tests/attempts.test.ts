import { readFileSync, readdirSync } from "node:fs";

import { convexTest, type TestConvex } from "convex-test";
import { describe, expect, it, vi } from "vitest";

import { api, internal } from "../convex/_generated/api";
import {
  ATTEMPT_COUNT_BACKFILL_BATCH,
  ATTEMPT_COUNT_BACKFILL_WINDOW_MS,
  ATTEMPT_COUNT_BUCKET_MS,
  ATTEMPT_COUNT_BUCKET_RETENTION_MS,
  attemptBucketStart,
  countAttemptsSince,
  firstFullAttemptBucket,
} from "../convex/attemptCounts";
import { ATTEMPT_LIST_LIMIT, queueWaitMs, workflowRunUrl } from "../convex/attempts";
import schema from "../convex/schema";

const modules = import.meta.glob("../convex/**/*.ts");
const OPERATOR = { subject: "operator", issuer: "https://example.test" };
type Harness = TestConvex<typeof schema>;

const CONTRACT = {
  profile: "erainfra-4vcpu-ubuntu-2404",
  executor: "firecracker" as const,
  imageRelease: `ghcr.io/fanzzzd/runner@sha256:${"a".repeat(64)}`,
  vcpus: 2,
  memoryMiB: 4096,
};

async function registerProfile(t: Harness) {
  await t.mutation(internal.controllerApi.registerProfile, {
    name: CONTRACT.profile,
    scaleSetName: CONTRACT.profile,
    executor: CONTRACT.executor,
    imageRelease: CONTRACT.imageRelease,
    vcpus: CONTRACT.vcpus,
    memoryMiB: CONTRACT.memoryMiB,
    warmPool: 0,
    minRunners: 0,
    maxRunners: 4,
  });
}

async function createAttempt(t: Harness, runnerName: string, runnerId: number) {
  await t.mutation(internal.controllerApi.createAttempt, {
    ...CONTRACT,
    runnerName,
    runnerId,
    encodedJITConfig: `secret-${runnerName}`,
  });
}

describe("attempts.list", () => {
  it("requires a dashboard session", async () => {
    const t = convexTest(schema, modules);
    await expect(t.query(api.attempts.list, {})).rejects.toThrow();
  });

  it("returns the newest Attempts first, capped at the page limit", async () => {
    const t = convexTest(schema, modules);
    await registerProfile(t);
    const total = ATTEMPT_LIST_LIMIT + 3;
    await t.run(async (ctx) => {
      for (let index = 0; index < total; index += 1) {
        await ctx.db.insert("attempts", {
          ...CONTRACT,
          runnerName: `runner-${index}`,
          runnerId: index + 1,
          state: "completed",
          createdAt: 1_000 + index,
        });
      }
    });

    const rows = await t.withIdentity(OPERATOR).query(api.attempts.list, {});
    expect(rows).toHaveLength(ATTEMPT_LIST_LIMIT);
    expect(rows[0]?.runnerName).toBe(`runner-${total - 1}`);
    expect(rows.at(-1)?.runnerName).toBe(`runner-${total - ATTEMPT_LIST_LIMIT}`);
    const created = rows.map((row) => row.createdAt);
    expect(created).toEqual(created.toSorted((left, right) => right - left));
  });

  it("reports the Worker, the GitHub run link and the queue wait GitHub reported at job start", async () => {
    const t = convexTest(schema, modules);
    await registerProfile(t);
    const machineId = await t.run((ctx) =>
      ctx.db.insert("machines", {
        name: "worker-a",
        os: "linux",
        labels: [],
        maxSlots: 1,
        usedSlots: 0,
        lastSeen: Date.now(),
        token: "token-a",
      }),
    );
    await createAttempt(t, "runner-started", 1);
    await createAttempt(t, "runner-waiting", 2);
    await t.run(async (ctx) => {
      const started = await ctx.db
        .query("attempts")
        .withIndex("by_runnerName", (query) => query.eq("runnerName", "runner-started"))
        .unique();
      if (started !== null) await ctx.db.patch(started._id, { machineId });
    });
    const queueTime = Date.UTC(2026, 10, 5, 12, 0, 0);
    await t.mutation(internal.controllerApi.markJobStarted, {
      profile: CONTRACT.profile,
      runnerName: "runner-started",
      repository: "octo-repo",
      owner: "octo-org",
      displayName: "test / unit",
      workflowRunId: 19_876_543_210,
      queueTime,
      assignedAt: queueTime + 2_000,
      runnerAssignedAt: queueTime + 47_000,
    });

    const rows = await t.withIdentity(OPERATOR).query(api.attempts.list, {});
    const started = rows.find((row) => row.runnerName === "runner-started");
    expect(started).toMatchObject({
      profile: CONTRACT.profile,
      executor: "firecracker",
      state: "running",
      machineName: "worker-a",
      repo: "octo-repo",
      owner: "octo-org",
      displayName: "test / unit",
      workflowRunId: 19_876_543_210,
      workflowRunUrl: "https://github.com/octo-org/octo-repo/actions/runs/19876543210",
      queueTime,
      queueWaitMs: 47_000,
    });
    expect(started?.startedAt).toBeTypeOf("number");
    // Credentials never leave the control plane through the dashboard.
    expect(Object.keys(started ?? {})).not.toContain("jitConfig");

    const waiting = rows.find((row) => row.runnerName === "runner-waiting");
    expect(waiting).toMatchObject({ state: "pending", queueWaitMs: null });
    expect(waiting?.workflowRunUrl).toBeUndefined();
    expect(waiting?.machineName).toBeUndefined();
  });
});

function convexModules(directory: URL, prefix = ""): Array<{ name: string; url: URL }> {
  return readdirSync(directory, { withFileTypes: true }).flatMap((entry) => {
    const name = `${prefix}${entry.name}`;
    if (entry.isDirectory()) {
      return entry.name === "_generated"
        ? []
        : convexModules(new URL(`${entry.name}/`, directory), `${name}/`);
    }
    return entry.isFile() && entry.name.endsWith(".ts")
      ? [{ name, url: new URL(entry.name, directory) }]
      : [];
  });
}

describe("attempts.runsToday", () => {
  it("requires a dashboard session", async () => {
    const t = convexTest(schema, modules);
    await expect(t.query(api.attempts.runsToday, { since: 0 })).rejects.toThrow();
  });

  it("maintains 15-minute buckets on Attempt creation across aligned and unaligned boundaries", async () => {
    const bucket0 = Date.UTC(2026, 10, 5, 0, 0, 0);
    const bucket1 = bucket0 + ATTEMPT_COUNT_BUCKET_MS;
    const bucket2 = bucket1 + ATTEMPT_COUNT_BUCKET_MS;

    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      vi.setSystemTime(bucket0);
      const t = convexTest(schema, modules);
      await registerProfile(t);

      vi.setSystemTime(bucket0 + 60_000);
      await createAttempt(t, "runner-b0-1", 1);
      // Idempotent controller retry must not increment the bucket a second time.
      await createAttempt(t, "runner-b0-1", 1);

      vi.setSystemTime(bucket0 + 300_000);
      await createAttempt(t, "runner-b0-2", 2);

      vi.setSystemTime(bucket1 + 10_000);
      await createAttempt(t, "runner-b1-1", 3);
      vi.setSystemTime(bucket1 + 20_000);
      await createAttempt(t, "runner-b1-2", 4);
      vi.setSystemTime(bucket1 + 30_000);
      await createAttempt(t, "runner-b1-3", 5);

      vi.setSystemTime(bucket2 + 5_000);
      await createAttempt(t, "runner-b2-1", 6);

      const buckets = await t.run((ctx) =>
        ctx.db.query("attemptCountBuckets").withIndex("by_bucket_start").order("asc").collect(),
      );
      expect(buckets.map(({ bucketStartMs, count }) => ({ bucketStartMs, count }))).toEqual([
        { bucketStartMs: bucket0, count: 2 },
        { bucketStartMs: bucket1, count: 3 },
        { bucketStartMs: bucket2, count: 1 },
      ]);

      // Aligned boundaries sum buckets directly.
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: bucket0 }),
      ).toEqual({ count: 6, truncated: false });
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: bucket1 }),
      ).toEqual({ count: 4, truncated: false });
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: bucket2 }),
      ).toEqual({ count: 1, truncated: false });

      // Unaligned timestamp inside bucket0 counts only the second Attempt in bucket0 plus bucket1 and bucket2.
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: bucket0 + 120_000 }),
      ).toEqual({ count: 5, truncated: false });
      // Unaligned timestamp inside bucket1 counts only Attempts created at or after that ms plus bucket2.
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: bucket1 + 20_000 }),
      ).toEqual({ count: 3, truncated: false });

      // Future and non-finite boundaries exclude existing Attempts without reporting truncation.
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: bucket2 + 60_000 }),
      ).toEqual({ count: 0, truncated: false });
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: Number.NaN }),
      ).toEqual({ count: 0, truncated: false });
      expect(
        await t
          .withIdentity(OPERATOR)
          .query(api.attempts.runsToday, { since: Number.POSITIVE_INFINITY }),
      ).toEqual({ count: 0, truncated: false });

      // -Infinity and timestamps older than bucket retention report truncation explicitly.
      expect(
        await t
          .withIdentity(OPERATOR)
          .query(api.attempts.runsToday, { since: Number.NEGATIVE_INFINITY }),
      ).toEqual({ count: 6, truncated: true });
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, {
          since: bucket2 + 5_000 - ATTEMPT_COUNT_BUCKET_RETENTION_MS - 1,
        }),
      ).toEqual({ count: 6, truncated: true });
    } finally {
      vi.useRealTimers();
    }
  });

  it("keeps database reads bounded across hundreds of Attempts and respects bucket and boundary caps", async () => {
    const bucket0 = Date.UTC(2026, 10, 6, 0, 0, 0);
    const bucket1 = bucket0 + ATTEMPT_COUNT_BUCKET_MS;
    const bucket2 = bucket1 + ATTEMPT_COUNT_BUCKET_MS;
    const distribution = [
      { start: bucket0, count: 90 },
      { start: bucket1, count: 80 },
      { start: bucket2, count: 50 },
    ];
    const total = distribution.reduce((sum, entry) => sum + entry.count, 0);

    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      vi.setSystemTime(bucket0);
      const t = convexTest(schema, modules);
      await registerProfile(t);

      let id = 1;
      for (const { start, count } of distribution) {
        for (let offset = 0; offset < count; offset += 1) {
          vi.setSystemTime(start + (offset + 1) * 1_000);
          await createAttempt(t, `runner-bulk-${id}`, id);
          id += 1;
        }
      }

      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: bucket0 }),
      ).toEqual({ count: total, truncated: false });

      // Measure exact rows read from each table by wrapping ctx.db.query.
      const measured = await t.run(async (ctx) => {
        function spyDb() {
          const reads: Record<string, number> = {};
          const db = {
            query(table: string) {
              const inner = (ctx.db.query as (t: string) => unknown)(table) as Record<
                string,
                unknown
              >;
              const wrap = (target: Record<string, unknown>): unknown =>
                new Proxy(target, {
                  get(obj, prop, receiver) {
                    const value = Reflect.get(obj, prop, receiver);
                    if (typeof value !== "function") return value;
                    if (prop === "take") {
                      return async (n: number) => {
                        const rows = (await value.call(obj, n)) as unknown[];
                        reads[table] = (reads[table] ?? 0) + rows.length;
                        return rows;
                      };
                    }
                    if (prop === "unique" || prop === "first") {
                      return async () => {
                        const row = (await value.call(obj)) as unknown;
                        if (row !== null) reads[table] = (reads[table] ?? 0) + 1;
                        return row;
                      };
                    }
                    return (...callArgs: unknown[]) => {
                      const next = value.apply(obj, callArgs);
                      return next !== null && typeof next === "object" && !(next instanceof Promise)
                        ? wrap(next as Record<string, unknown>)
                        : next;
                    };
                  },
                });
              return wrap(inner);
            },
          } as unknown as typeof ctx.db;
          return { db, reads };
        }

        // Aligned query reads 0 rows from `attempts` and only the 3 bucket rows.
        const aligned = spyDb();
        const alignedResult = await countAttemptsSince({ db: aligned.db }, bucket0);

        // Exact boundaryCap match (`count == cap`) must NOT report truncation.
        const exactBoundary = spyDb();
        const exactBoundaryResult = await countAttemptsSince(
          { db: exactBoundary.db },
          bucket0 + 500,
          { boundaryCap: 90 },
        );

        // Exceeding boundaryCap by 1 reports truncation and caps the boundary contribution.
        const boundaryPlusOne = spyDb();
        const boundaryPlusOneResult = await countAttemptsSince(
          { db: boundaryPlusOne.db },
          bucket0 + 500,
          { boundaryCap: 89 },
        );

        // Unaligned query with a small boundaryCap reads at most boundaryCap + 1 `attempts`.
        const unalignedCapped = spyDb();
        const unalignedCappedResult = await countAttemptsSince(
          { db: unalignedCapped.db },
          bucket0 + 500,
          { boundaryCap: 10 },
        );

        // Exact maxBuckets match (`count == cap`) must NOT report truncation.
        const exactBuckets = spyDb();
        const exactBucketsResult = await countAttemptsSince({ db: exactBuckets.db }, bucket0, {
          maxBuckets: 3,
        });

        // Bucket cap limits how many bucket rows are summed, taking the newest buckets and flagging truncation.
        const bucketCapped = spyDb();
        const bucketCappedResult = await countAttemptsSince({ db: bucketCapped.db }, bucket0, {
          maxBuckets: 2,
        });

        return {
          alignedResult,
          alignedReads: aligned.reads,
          exactBoundaryResult,
          exactBoundaryReads: exactBoundary.reads,
          boundaryPlusOneResult,
          boundaryPlusOneReads: boundaryPlusOne.reads,
          unalignedCappedResult,
          unalignedCappedReads: unalignedCapped.reads,
          exactBucketsResult,
          exactBucketsReads: exactBuckets.reads,
          bucketCappedResult,
          bucketCappedReads: bucketCapped.reads,
        };
      });

      expect(measured.alignedResult).toEqual({ count: total, truncated: false });
      expect(measured.alignedReads.attempts ?? 0).toBe(0);
      expect(measured.alignedReads.attemptCountBuckets).toBe(3);

      expect(measured.exactBoundaryResult).toEqual({ count: 90 + 80 + 50, truncated: false });
      expect(measured.exactBoundaryReads.attempts).toBe(90);
      expect(measured.exactBoundaryReads.attemptCountBuckets).toBe(2);

      expect(measured.boundaryPlusOneResult).toEqual({ count: 89 + 80 + 50, truncated: true });
      expect(measured.boundaryPlusOneReads.attempts).toBe(90);
      expect(measured.boundaryPlusOneReads.attemptCountBuckets).toBe(2);

      expect(measured.unalignedCappedResult).toEqual({ count: 10 + 80 + 50, truncated: true });
      expect(measured.unalignedCappedReads.attempts).toBe(11);
      expect(measured.unalignedCappedReads.attemptCountBuckets).toBe(2);

      expect(measured.exactBucketsResult).toEqual({ count: total, truncated: false });
      expect(measured.exactBucketsReads.attempts ?? 0).toBe(0);
      expect(measured.exactBucketsReads.attemptCountBuckets).toBe(3);

      expect(measured.bucketCappedResult).toEqual({ count: 80 + 50, truncated: true });
      expect(measured.bucketCappedReads.attempts ?? 0).toBe(0);
      expect(measured.bucketCappedReads.attemptCountBuckets).toBe(3);
    } finally {
      vi.useRealTimers();
    }
  });

  it("backfills pre-deploy morning Attempts idempotently across multiple pages without midday undercount", async () => {
    const bucket0 = Date.UTC(2026, 10, 7, 0, 0, 0);
    const bucket1 = bucket0 + ATTEMPT_COUNT_BUCKET_MS;
    const bucket2 = bucket1 + ATTEMPT_COUNT_BUCKET_MS;
    const bucket3 = bucket2 + ATTEMPT_COUNT_BUCKET_MS;
    const morningCounts = [
      { start: bucket0, count: 100 },
      { start: bucket1, count: 100 },
      { start: bucket2, count: 50 },
    ];
    const morningTotal = morningCounts.reduce((sum, entry) => sum + entry.count, 0);
    expect(morningTotal).toBeGreaterThan(ATTEMPT_COUNT_BACKFILL_BATCH);

    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      vi.setSystemTime(bucket0);
      const t = convexTest(schema, modules);
      await registerProfile(t);

      // Simulate pre-deploy morning Attempts inserted directly without bucket maintenance.
      let id = 1;
      for (const { start, count } of morningCounts) {
        for (let offset = 0; offset < count; offset += 1) {
          vi.setSystemTime(start + (offset + 1) * 1_000);
          const runnerId = id;
          await t.run(async (ctx) => {
            await ctx.db.insert("attempts", {
              ...CONTRACT,
              runnerName: `morning-${runnerId}`,
              runnerId,
              state: "completed",
              createdAt: Date.now(),
            });
          });
          id += 1;
        }
      }

      // Immediately after midday deploy (before any insertAttempt or reconcile.run),
      // runsToday reads pre-deploy rows directly with zero undercount.
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: bucket0 }),
      ).toEqual({ count: morningTotal, truncated: false });

      // Direct fallback before state initialization honors exact vs exceeded boundaryCap.
      const preInitCaps = await t.run(async (ctx) => ({
        exact: await countAttemptsSince(ctx, bucket0, { boundaryCap: morningTotal }),
        exceeded: await countAttemptsSince(ctx, bucket0, { boundaryCap: morningTotal - 1 }),
      }));
      expect(preInitCaps.exact).toEqual({ count: morningTotal, truncated: false });
      expect(preInitCaps.exceeded).toEqual({ count: morningTotal - 1, truncated: true });

      // Afternoon: live inserts start in the same bucket as bucket2 and spill into bucket3.
      const firstAfternoonMs = bucket2 + 120_000;
      vi.setSystemTime(firstAfternoonMs);
      await createAttempt(t, "afternoon-1", id++);
      vi.setSystemTime(firstAfternoonMs + 10_000);
      await createAttempt(t, "afternoon-2", id++);
      vi.setSystemTime(bucket3 + 1_000);
      await createAttempt(t, "afternoon-3", id++);
      vi.setSystemTime(bucket3 + 2_000);
      await createAttempt(t, "afternoon-4", id++);
      vi.setSystemTime(bucket3 + 3_000);
      await createAttempt(t, "afternoon-5", id++);

      // While backfill is pending, querying before liveFromMs reports truncated: true,
      // while querying at or after liveFromMs is already exact.
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: bucket0 }),
      ).toEqual({ count: 5, truncated: true });
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: firstAfternoonMs }),
      ).toEqual({ count: 5, truncated: false });

      // First backfill page processes 200 pre-deploy rows; still in progress.
      const batch1 = await t.mutation(internal.attemptCounts.backfillBatch, {});
      expect(batch1).toEqual({ processed: ATTEMPT_COUNT_BACKFILL_BATCH, done: false });
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: bucket0 }),
      ).toEqual({ count: ATTEMPT_COUNT_BACKFILL_BATCH + 5, truncated: true });

      // Second backfill page via reconcile.run completes the remaining 50 rows.
      await t.mutation(internal.reconcile.run, {});

      // Now morning + afternoon total is exact and not truncated, including same-bucket merge in bucket2.
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: bucket0 }),
      ).toEqual({ count: morningTotal + 5, truncated: false });
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: bucket2 }),
      ).toEqual({ count: 50 + 5, truncated: false });
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: bucket0 + 50_500 }),
      ).toEqual({ count: 50 + 100 + 50 + 5, truncated: false });

      // Re-running backfillBatch or reconcile.run after completion is a no-op with zero double-counting.
      expect(await t.mutation(internal.attemptCounts.backfillBatch, {})).toEqual({
        processed: 0,
        done: true,
      });
      await t.mutation(internal.reconcile.run, {});
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: bucket0 }),
      ).toEqual({ count: morningTotal + 5, truncated: false });

      // Querying older than the 64-hour backfill floor reports truncation explicitly.
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, {
          since: bucket0 - ATTEMPT_COUNT_BACKFILL_WINDOW_MS - ATTEMPT_COUNT_BUCKET_MS,
        }),
      ).toEqual({ count: morningTotal + 5, truncated: true });
    } finally {
      vi.useRealTimers();
    }
  });

  it("aligns local midnight to a 15-minute bucket boundary for every IANA timezone offset", () => {
    const baseUtcMidnight = Date.UTC(2026, 10, 5, 0, 0, 0);
    // Representative offsets: UTC, +05:30 (India), +05:45 (Nepal), -03:30 (Newfoundland), +12:45 (Chatham).
    for (const offsetMinutes of [0, 330, 345, -210, 765, -480, 540]) {
      const localMidnightMs = baseUtcMidnight - offsetMinutes * 60_000;
      expect(firstFullAttemptBucket(localMidnightMs)).toBe(localMidnightMs);
      expect(attemptBucketStart(localMidnightMs)).toBe(localMidnightMs);
    }
  });

  it("keeps attemptCounts.ts as the only backend module inserting into attempts", () => {
    const directInserts = convexModules(new URL("../convex/", import.meta.url))
      .filter(({ name }) => name !== "attemptCounts.ts")
      .filter(({ url }) => /\.insert\(\s*["']attempts["']/.test(readFileSync(url, "utf8")))
      .map(({ name }) => name);
    expect(directInserts).toEqual([]);
  });
});

describe("queueWaitMs", () => {
  it("is null until GitHub has said when the job was queued or handed to the scale set", () => {
    expect(queueWaitMs({})).toBeNull();
    expect(queueWaitMs({ runnerAssignedAt: 5_000, startedAt: 6_000 })).toBeNull();
    expect(queueWaitMs({ queueTime: 1_000 })).toBeNull();
    expect(queueWaitMs({ assignedAt: 1_000 })).toBeNull();
  });

  it("measures queue to Runner assignment on GitHub's clock when it can", () => {
    expect(
      queueWaitMs({
        queueTime: 1_000,
        assignedAt: 2_000,
        runnerAssignedAt: 4_000,
        startedAt: 9_000,
      }),
    ).toBe(3_000);
  });

  // GitHub's scale-set JobStarted carries queueTime as zero, which the controller drops, but
  // scaleSetAssignTime and runnerAssignTime set.
  it("starts at the scale-set assignment when GitHub sent no queue time", () => {
    expect(queueWaitMs({ assignedAt: 2_000, runnerAssignedAt: 4_000, startedAt: 9_000 })).toBe(
      2_000,
    );
  });

  it("falls back to the control plane's start time and never reports a negative wait", () => {
    expect(queueWaitMs({ queueTime: 1_000, startedAt: 2_500 })).toBe(1_500);
    expect(queueWaitMs({ queueTime: 5_000, startedAt: 4_000 })).toBe(0);
  });
});

describe("workflowRunUrl", () => {
  it("needs the owner, the repository and the run id", () => {
    expect(workflowRunUrl({ owner: "o", repo: "r", workflowRunId: 7 })).toBe(
      "https://github.com/o/r/actions/runs/7",
    );
    expect(workflowRunUrl({ repo: "o/r", workflowRunId: 7 })).toBe(
      "https://github.com/o/r/actions/runs/7",
    );
    expect(workflowRunUrl({ repo: "r", workflowRunId: 7 })).toBeUndefined();
    expect(workflowRunUrl({ owner: "o", repo: "r" })).toBeUndefined();
    expect(workflowRunUrl({ owner: "o", repo: "a/b/c", workflowRunId: 7 })).toBeUndefined();
  });
});
