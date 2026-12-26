import { convexTest, type TestConvex } from "convex-test";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { internal } from "../convex/_generated/api";
import type { Id } from "../convex/_generated/dataModel";
import schema from "../convex/schema";
import {
  CONTRACT,
  insertAttempt,
  insertMachine,
  insertProfile,
  insertReadiness,
  MINUTE,
  NOW,
} from "./support/fleetFixture";

const modules = import.meta.glob("../convex/**/*.ts");
type Harness = TestConvex<typeof schema>;

beforeEach(() => {
  vi.useFakeTimers();
  vi.setSystemTime(NOW);
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllEnvs();
});

/** One ready Worker with free slots, and a controller that listens for the Profile. */
async function fleet(minRunners = 0) {
  const t = convexTest(schema, modules);
  await insertProfile(t, { minRunners });
  const worker = await insertMachine(t, "worker-a", { maxSlots: 8, usedSlots: 0 });
  await insertReadiness(t, worker);
  await t.run((ctx) =>
    ctx.db.insert("controllerLeases", {
      profile: CONTRACT.profile,
      epoch: 1,
      holder: { credential: "controllerToken", hostname: "controller-host", instance: "one" },
      acquiredAt: NOW - MINUTE,
      renewedAt: NOW,
      expiresAt: NOW + 30_000,
    }),
  );
  return { t, worker };
}

const reconcile = (t: Harness) => t.mutation(internal.reconcile.run, {});
const route = (t: Harness) => t.query(internal.routing.profileRoute, { profile: CONTRACT.profile });
/** An Attempt the Worker claimed so many minutes ago. */
const placed = (worker: Id<"machines">, minutesAgo: number) => ({
  machineId: worker,
  createdAt: NOW - minutesAgo * MINUTE,
  claimedAt: NOW - minutesAgo * MINUTE,
});

const NOT_READY = { route: "fallback", reason: "no-ready-worker" };
const READY = { route: "profile", executor: "firecracker" };

describe("a Worker that takes Attempts without starting them", () => {
  // 2026-12-26: containerd hung, and the Worker kept reporting ready while jobs waited on it.
  it("is not ready once an Attempt it claimed waited 7 minutes", async () => {
    const { t, worker } = await fleet();
    await insertAttempt(t, { ...placed(worker, 8), state: "preparing" });
    expect(await route(t)).toEqual(READY);

    await reconcile(t);

    expect(await route(t)).toMatchObject(NOT_READY);
    // The scheduler follows the same rule: a new Attempt is not placed on the Worker either.
    const next = await insertAttempt(t, { createdAt: NOW });
    await t.mutation(internal.attemptScheduler.tryAssign, {});
    expect((await t.run((ctx) => ctx.db.get(next)))?.machineId).toBeUndefined();
  });

  it("is ready again once an Attempt starts, and takes the waiting work", async () => {
    const { t, worker } = await fleet();
    const stuck = await insertAttempt(t, { ...placed(worker, 8), state: "preparing" });
    await reconcile(t);
    const next = await insertAttempt(t, { createdAt: NOW });

    await t.run((ctx) => ctx.db.patch(stuck, { state: "running", startedAt: NOW }));
    await reconcile(t);
    await t.finishAllScheduledFunctions(vi.runAllTimers);

    expect(await t.run((ctx) => ctx.db.get(worker))).not.toHaveProperty("startStalledSince");
    expect((await t.run((ctx) => ctx.db.get(next)))?.machineId).toBe(worker);
  });

  it("is ready again 7 minutes after the last Attempt failed, even with no slot in use", async () => {
    const { t, worker } = await fleet();
    const stuck = await insertAttempt(t, { ...placed(worker, 8), state: "preparing" });
    await reconcile(t);
    await t.run(async (ctx) => {
      await ctx.db.patch(stuck, { state: "failed", finishedAt: NOW });
      await ctx.db.patch(worker, { usedSlots: 0 });
    });
    await reconcile(t);
    expect(await route(t)).toMatchObject(NOT_READY);

    vi.setSystemTime(NOW + 8 * MINUTE);
    await t.run(async (ctx) => {
      await ctx.db.patch(worker, { lastSeen: NOW + 8 * MINUTE });
      const lease = await ctx.db.query("controllerLeases").first();
      if (lease !== null) await ctx.db.patch(lease._id, { expiresAt: NOW + 9 * MINUTE });
    });
    await reconcile(t);
    expect(await route(t)).toEqual(READY);
  });

  // The runtime ends a hung boot within its 300-second boot timeout and the controller replaces
  // the Attempt at once, so no single Attempt waits long enough to give the Worker away.
  it("is not ready while each boot times out and is replaced", async () => {
    const { t, worker } = await fleet();
    const boot = { machineId: worker, state: "failed" as const };
    await insertAttempt(t, { ...boot, ...placed(worker, 8), finishedAt: NOW - 5 * MINUTE });
    await insertAttempt(t, { ...boot, ...placed(worker, 5), finishedAt: NOW });
    await insertAttempt(t, { ...placed(worker, 0), state: "preparing" });
    await reconcile(t);
    expect(await route(t)).toMatchObject(NOT_READY);
  });

  it("is not ready while each boot of a warm Runner times out and is replaced", async () => {
    const { t, worker } = await fleet(1);
    const boot = { machineId: worker, state: "failed" as const };
    await insertAttempt(t, { ...boot, ...placed(worker, 10), finishedAt: NOW - 5 * MINUTE });
    await insertAttempt(t, { ...boot, ...placed(worker, 5), finishedAt: NOW });
    await insertAttempt(t, { ...placed(worker, 0), state: "preparing" });
    await reconcile(t);
    expect(await route(t)).toMatchObject(NOT_READY);
  });

  it("breaches the no-ready-worker alert rule", async () => {
    const { t, worker } = await fleet();
    await insertAttempt(t, { ...placed(worker, 8), state: "preparing" });
    await t.run((ctx) =>
      ctx.db.insert("alertRules", {
        name: "No ready Worker",
        condition: { kind: "profile-no-ready-worker" },
        forMinutes: 0,
        cooldownMinutes: 60,
        destinationIds: [],
        enabled: true,
        createdAt: NOW,
        updatedAt: NOW,
      }),
    );
    await reconcile(t);
    const { rules } = await t.query(internal.alerts.computeBreaches, {});
    expect(rules[0].breaches).toMatchObject([{ subject: CONTRACT.profile }]);
  });

  it("strands its waiting jobs, so recovery acts on them", async () => {
    vi.stubEnv("ERAINFRA_STRANDED_JOB_ACTION", "cancel");
    const { t, worker } = await fleet();
    await insertAttempt(t, { ...placed(worker, 8), state: "preparing" });
    const job = await t.run((ctx) =>
      ctx.db.insert("scaleSetJobs", {
        profile: CONTRACT.profile,
        runnerRequestId: "1",
        owner: "acme",
        repository: "app",
        workflowRunId: 7,
        acquiredAt: NOW - 30 * MINUTE,
        state: "waiting",
      }),
    );
    await reconcile(t);
    const stranded = async () => {
      await t.mutation(internal.strandedJobs.scan, {});
      return (await t.run((ctx) => ctx.db.get(job)))?.stranded;
    };
    // Dropped only just now: the job waits the usual threshold first.
    expect(await stranded()).toBeUndefined();

    vi.setSystemTime(NOW + 6 * MINUTE);
    await t.run((ctx) => ctx.db.patch(worker, { lastSeen: NOW + 6 * MINUTE }));
    expect(await stranded()).toBeDefined();
  });
});

describe("a Worker that starts its Attempts stays ready", () => {
  it("when the Attempt waited less than 7 minutes on it", async () => {
    const { t, worker } = await fleet();
    // It waited 20 minutes for a free slot first; only the wait on the Worker counts.
    await insertAttempt(t, {
      ...placed(worker, 6),
      createdAt: NOW - 26 * MINUTE,
      state: "preparing",
    });
    await reconcile(t);
    expect(await route(t)).toEqual(READY);
  });

  it("when the Attempt waited for a free slot and is not claimed yet", async () => {
    const { t, worker } = await fleet();
    await insertAttempt(t, { machineId: worker, createdAt: NOW - 20 * MINUTE });
    await reconcile(t);
    expect(await route(t)).toEqual(READY);
  });

  it.each([
    ["one stuck Attempt, which looks the same", 1, false],
    ["more stuck Attempts than minRunners", 2, true],
  ])("when it holds the idle Runner and another Worker has %s", async (_name, stuck, marked) => {
    const { t, worker } = await fleet(1);
    const other = await insertMachine(t, "worker-b", { maxSlots: 8, usedSlots: 0 });
    await insertReadiness(t, other);
    await insertAttempt(t, { ...placed(worker, 30), state: "preparing" });
    for (let count = 0; count < stuck; count += 1) {
      await insertAttempt(t, { ...placed(other, 8), state: "preparing" });
    }
    await reconcile(t);
    const stalled = (id: Id<"machines">) =>
      t.run(async (ctx) => (await ctx.db.get(id))?.startStalledSince !== undefined);
    expect(await stalled(worker)).toBe(false);
    expect(await stalled(other)).toBe(marked);
  });

  it.each([
    ["runs", { state: "running" as const }],
    ["already finished", { state: "completed" as const, finishedAt: NOW - MINUTE }],
  ])("when another Attempt started 2 minutes ago and %s", async (_name, fields) => {
    const { t, worker } = await fleet();
    await insertAttempt(t, { ...placed(worker, 8), state: "preparing" });
    await insertAttempt(t, { ...placed(worker, 3), startedAt: NOW - 2 * MINUTE, ...fields });
    await reconcile(t);
    expect(await route(t)).toEqual(READY);
  });

  it("when the claimed Attempt is one of the Profile's idle minRunners", async () => {
    const { t, worker } = await fleet(1);
    await insertAttempt(t, { ...placed(worker, 30), state: "preparing" });
    await reconcile(t);
    expect(await route(t)).toEqual(READY);
  });

  // reconcile.ts retires an Attempt that has not started after 45 minutes, idle or not.
  it.each([
    ["was retired after 45 minutes", 45, 0],
    ["was retired and its replacement is idle too", 50, 5],
    ["failed to boot and its replacement is idle", 8, 6],
  ])("when the idle Runner %s", async (_name, claimed, replaced) => {
    const { t, worker } = await fleet(1);
    await insertAttempt(t, {
      ...placed(worker, claimed),
      state: "failed",
      finishedAt: NOW - replaced * MINUTE,
    });
    await insertAttempt(t, { ...placed(worker, replaced), state: "preparing" });
    await reconcile(t);
    expect(await route(t)).toEqual(READY);
  });

  it("when a new Attempt boots beside that idle Runner", async () => {
    const { t, worker } = await fleet(1);
    await insertAttempt(t, { ...placed(worker, 30), state: "preparing" });
    await insertAttempt(t, { ...placed(worker, 0), state: "preparing" });
    await reconcile(t);
    expect(await route(t)).toEqual(READY);
  });

  it("when an Attempt failed minutes ago and a new one only just arrived", async () => {
    const { t, worker } = await fleet();
    await insertAttempt(t, {
      ...placed(worker, 8),
      state: "failed",
      finishedAt: NOW - 5 * MINUTE,
    });
    await insertAttempt(t, { ...placed(worker, 0), state: "preparing" });
    await reconcile(t);
    expect(await route(t)).toEqual(READY);
  });

  it("when the start is unreported because no controller holds the Profile's lease", async () => {
    const { t, worker } = await fleet();
    await insertAttempt(t, { ...placed(worker, 30), state: "preparing" });
    await t.run(async (ctx) => {
      const lease = await ctx.db.query("controllerLeases").first();
      if (lease !== null) await ctx.db.patch(lease._id, { expiresAt: NOW - 1 });
    });
    await reconcile(t);
    expect(await t.run((ctx) => ctx.db.get(worker))).not.toHaveProperty("startStalledSince");
  });

  it("when the slow Attempt is a Docker one, whose image pull may take longer", async () => {
    const { t, worker } = await fleet();
    await insertAttempt(t, { ...placed(worker, 10), executor: "docker", state: "preparing" });
    await reconcile(t);
    expect(await route(t)).toEqual(READY);
  });
});
