import { convexTest } from "convex-test";
import { describe, expect, it, vi } from "vitest";

import { api, internal } from "../convex/_generated/api";
import {
  ATTEMPT_COUNT_BACKFILL_BATCH,
  ATTEMPT_COUNT_BUCKET_MS,
  ATTEMPT_COUNT_BUCKET_RETENTION_MS,
  ATTEMPT_COUNT_STATE_KEY,
  attemptBucketStart,
} from "../convex/attemptCounts";
import { TERMINAL_WORK_RETENTION_MS } from "../convex/reconcile";
import schema from "../convex/schema";

const modules = import.meta.glob("../convex/**/*.ts");
const IMAGE = `ghcr.io/fanzzzd/runner@sha256:${"a".repeat(64)}`;
const OPERATOR = { subject: "operator", issuer: "https://example.test" };

describe("Attempt and Experiment retention", () => {
  it("removes 30-day terminal history while preserving recent rows and cleanup tombstones", async () => {
    const t = convexTest(schema, modules);
    const now = Date.now();
    const staleAt = now - TERMINAL_WORK_RETENTION_MS - 1;
    const ids = await t.run(async (ctx) => {
      const attempt = {
        profile: "erainfra-4vcpu-ubuntu-2404",
        executor: "firecracker" as const,
        imageRelease: IMAGE,
        vcpus: 2,
        memoryMiB: 4096,
        runnerId: 1,
        state: "completed" as const,
        createdAt: staleAt,
      };
      const staleAttempt = await ctx.db.insert("attempts", {
        ...attempt,
        runnerName: "stale-attempt",
        finishedAt: staleAt,
      });
      await ctx.db.insert("attemptSecrets", {
        attemptId: staleAttempt,
        jitConfig: "legacy-secret",
        createdAt: staleAt,
      });
      const legacyAttempt = await ctx.db.insert("attempts", {
        ...attempt,
        runnerName: "legacy-attempt",
        runnerId: 2,
      });
      const recentAttempt = await ctx.db.insert("attempts", {
        ...attempt,
        runnerName: "recent-attempt",
        runnerId: 3,
        createdAt: now,
        finishedAt: now,
      });
      const cleanupAttempt = await ctx.db.insert("attempts", {
        ...attempt,
        runnerName: "cleanup-attempt",
        runnerId: 4,
        finishedAt: staleAt,
        runnerCleanupPending: true,
      });

      const experiment = {
        profile: "erainfra-4vcpu-ubuntu-2404",
        executor: "firecracker" as const,
        imageRelease: IMAGE,
        vcpus: 2,
        memoryMiB: 4096,
        command: ["true"],
        timeoutSeconds: 60,
        state: "completed" as const,
        createdBy: "operator",
        createdAt: staleAt,
      };
      const staleExperiment = await ctx.db.insert("experiments", {
        ...experiment,
        name: "stale-experiment",
        finishedAt: staleAt,
      });
      const legacyExperiment = await ctx.db.insert("experiments", {
        ...experiment,
        name: "legacy-experiment",
      });
      const recentExperiment = await ctx.db.insert("experiments", {
        ...experiment,
        name: "recent-experiment",
        createdAt: now,
        finishedAt: now,
      });
      return {
        staleAttempt,
        legacyAttempt,
        recentAttempt,
        cleanupAttempt,
        staleExperiment,
        legacyExperiment,
        recentExperiment,
      };
    });

    await t.mutation(internal.reconcile.run, {});

    const rows = await t.run(async (ctx) => ({
      staleAttempt: await ctx.db.get(ids.staleAttempt),
      legacyAttempt: await ctx.db.get(ids.legacyAttempt),
      recentAttempt: await ctx.db.get(ids.recentAttempt),
      cleanupAttempt: await ctx.db.get(ids.cleanupAttempt),
      staleExperiment: await ctx.db.get(ids.staleExperiment),
      legacyExperiment: await ctx.db.get(ids.legacyExperiment),
      recentExperiment: await ctx.db.get(ids.recentExperiment),
    }));
    expect(rows.staleAttempt).toBeNull();
    expect(rows.legacyAttempt).toBeNull();
    expect(rows.recentAttempt).not.toBeNull();
    expect(rows.cleanupAttempt).not.toBeNull();
    expect(rows.staleExperiment).toBeNull();
    expect(rows.legacyExperiment).toBeNull();
    expect(rows.recentExperiment).not.toBeNull();
    expect(await t.run((ctx) => ctx.db.query("attemptSecrets").take(10))).toEqual([]);
  });

  it("prunes attemptCountBuckets older than 45 days while preserving recent buckets", async () => {
    const t = convexTest(schema, modules);
    const now = Date.now();
    const expiredBucketStart =
      attemptBucketStart(now - ATTEMPT_COUNT_BUCKET_RETENTION_MS) - ATTEMPT_COUNT_BUCKET_MS;
    const recentBucketStart = attemptBucketStart(now);

    const ids = await t.run(async (ctx) => ({
      expired: await ctx.db.insert("attemptCountBuckets", {
        bucketStartMs: expiredBucketStart,
        count: 42,
      }),
      recent: await ctx.db.insert("attemptCountBuckets", {
        bucketStartMs: recentBucketStart,
        count: 7,
      }),
    }));

    await t.mutation(internal.reconcile.run, {});

    const rows = await t.run(async (ctx) => ({
      expired: await ctx.db.get(ids.expired),
      recent: await ctx.db.get(ids.recent),
    }));
    expect(rows.expired).toBeNull();
    expect(rows.recent).toMatchObject({ bucketStartMs: recentBucketStart, count: 7 });
  });

  it("initializes and completes attemptCountBuckets backfill via reconcile.run even before any live insert", async () => {
    const bucket0 = Date.UTC(2026, 10, 8, 0, 0, 0);
    const totalPreDeploy = ATTEMPT_COUNT_BACKFILL_BATCH + 35;

    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      vi.setSystemTime(bucket0 + 60_000);
      const t = convexTest(schema, modules);
      await t.mutation(internal.controllerApi.registerProfile, {
        name: "erainfra-4vcpu-ubuntu-2404",
        scaleSetName: "erainfra-4vcpu-ubuntu-2404",
        executor: "firecracker",
        imageRelease: IMAGE,
        vcpus: 2,
        memoryMiB: 4096,
        warmPool: 0,
        minRunners: 0,
        maxRunners: 4,
      });

      // Seed >200 pre-deploy Attempts under a frozen clock so `_creationTime` advances by sub-ms ticks.
      await t.run(async (ctx) => {
        for (let i = 0; i < totalPreDeploy; i += 1) {
          await ctx.db.insert("attempts", {
            profile: "erainfra-4vcpu-ubuntu-2404",
            executor: "firecracker",
            imageRelease: IMAGE,
            vcpus: 2,
            memoryMiB: 4096,
            runnerName: `pre-deploy-${i}`,
            runnerId: i + 1,
            state: "completed",
            createdAt: bucket0 + 60_000,
          });
        }
      });

      // First reconcile tick initializes state and processes the first 200 rows.
      await t.mutation(internal.reconcile.run, {});
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: bucket0 }),
      ).toEqual({ count: ATTEMPT_COUNT_BACKFILL_BATCH, truncated: true });

      // A live insert arriving mid-backfill is counted live and never double-counted by remaining pages.
      await t.mutation(internal.controllerApi.createAttempt, {
        profile: "erainfra-4vcpu-ubuntu-2404",
        executor: "firecracker",
        imageRelease: IMAGE,
        vcpus: 2,
        memoryMiB: 4096,
        runnerName: "live-during-backfill",
        runnerId: totalPreDeploy + 1,
        encodedJITConfig: "secret-live",
      });

      // Second reconcile tick finishes the remaining 35 pre-deploy rows.
      await t.mutation(internal.reconcile.run, {});
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: bucket0 }),
      ).toEqual({ count: totalPreDeploy + 1, truncated: false });

      const state = await t.run((ctx) =>
        ctx.db
          .query("attemptCountState")
          .withIndex("by_key", (q) => q.eq("key", ATTEMPT_COUNT_STATE_KEY))
          .unique(),
      );
      expect(state).toMatchObject({
        key: ATTEMPT_COUNT_STATE_KEY,
        backfillCursor: null,
        backfillDone: true,
      });

      // Third reconcile tick is a steady-state no-op for backfill.
      await t.mutation(internal.reconcile.run, {});
      expect(
        await t.withIdentity(OPERATOR).query(api.attempts.runsToday, { since: bucket0 }),
      ).toEqual({ count: totalPreDeploy + 1, truncated: false });
    } finally {
      vi.useRealTimers();
    }
  });
});
