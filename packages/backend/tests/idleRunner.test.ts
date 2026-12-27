import { convexTest, type TestConvex } from "convex-test";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { api, internal } from "../convex/_generated/api";
import type { Doc } from "../convex/_generated/dataModel";
import schema from "../convex/schema";
import {
  CONTRACT,
  insertAttempt,
  insertMachine,
  insertProfile,
  MINUTE,
  NOW,
} from "./support/fleetFixture";

const modules = import.meta.glob("../convex/**/*.ts");
type Harness = TestConvex<typeof schema>;

const HOUR = 60 * MINUTE;
const NOT_USABLE = {
  outcome: "failed",
  reason: "Executor did not become usable within 45 minutes",
};
const REPLACED = { outcome: "cancelled", reason: "Idle Runner replaced after 2 hours" };

beforeEach(() => {
  vi.useFakeTimers();
  vi.setSystemTime(NOW);
});
afterEach(() => {
  vi.useRealTimers();
});

/** Reconciles one claimed Attempt without a job and returns its retirement, if it got one. */
async function retirementOf(options: {
  heldFor: number;
  /** How long ago the Worker uploaded a resource sample; undefined means never. */
  sampledAgo?: number;
  /** What the guest sent over the network; a booted runner's traffic by default. */
  sentBytes?: number;
  attempt?: Partial<Doc<"attempts">>;
  minRunners?: number;
}) {
  const t: Harness = convexTest(schema, modules);
  await insertProfile(t, { minRunners: options.minRunners ?? 1 });
  const machineId = await insertMachine(t, "worker-a", { maxSlots: 8 });
  const attemptId = await insertAttempt(t, {
    machineId,
    state: "preparing",
    createdAt: NOW - options.heldFor,
    claimedAt: NOW - options.heldFor,
    ...options.attempt,
  });
  if (options.sampledAgo !== undefined) {
    const accepted = await t.mutation(api.workerApi.reportAttemptMetrics, {
      token: "token-worker-a",
      attemptId,
      final: false,
      snapshot: {
        version: 1,
        source: "cgroup-v2",
        startedAt: NOW - options.heldFor,
        sampleSeconds: 5,
        bucketSeconds: 5,
        samples: 2,
        errors: 0,
        memoryPeakBytes: 4096,
        oomKills: 0,
        points: {
          offset: [0],
          ms: [5000],
          cpuMs: [100],
          cpuMaxMilli: [20],
          memBytes: [4096],
          netRxBytes: [0],
          netTxBytes: [options.sentBytes ?? 60_000],
          diskReadBytes: [0],
          diskWriteBytes: [0],
        },
      },
    });
    expect(accepted).toBe(true);
    // convex-test's clock never goes back, so the upload's age is set on the row.
    const updatedAt = NOW - options.sampledAgo;
    await t.run(async (ctx) => {
      const rows = await ctx.db.query("attemptMetricSummaries").collect();
      for (const row of rows) await ctx.db.patch(row._id, { updatedAt });
    });
  }
  await t.mutation(internal.reconcile.run, {});
  const attempt = await t.run((ctx) => ctx.db.get(attemptId));
  expect(attempt?.state).toBe("preparing");
  return attempt?.retirement;
}

it("keeps an idle Runner whose booted guest still reports resource samples", async () => {
  expect(await retirementOf({ heldFor: 2 * HOUR - MINUTE, sampledAgo: 30_000 })).toBeUndefined();
});

it("replaces an idle Runner after 2 hours, not as a failure", async () => {
  expect(await retirementOf({ heldFor: 2 * HOUR + MINUTE, sampledAgo: 30_000 })).toMatchObject(
    REPLACED,
  );
});

it.each([
  ["never reported a sample", {}],
  ["is sampled but its guest never sent anything", { sampledAgo: 30_000, sentBytes: 0 }],
  ["stopped reporting samples", { sampledAgo: 10 * MINUTE }],
  [
    "runs an image its Profile no longer uses",
    { sampledAgo: 30_000, attempt: { imageRelease: CONTRACT.imageRelease.replace(/a/g, "c") } },
  ],
  ["belongs to a Profile without idle Runners", { sampledAgo: 30_000, minRunners: 0 }],
])("retires an Attempt after 45 minutes when it %s", async (_name, options) => {
  expect(await retirementOf({ heldFor: 44 * MINUTE, ...options })).toBeUndefined();
  expect(await retirementOf({ heldFor: 46 * MINUTE, ...options })).toMatchObject(NOT_USABLE);
});
