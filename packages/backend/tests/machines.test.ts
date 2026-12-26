import { convexTest, type TestConvex } from "convex-test";
import { describe, expect, it } from "vitest";

import { api, internal } from "../convex/_generated/api";
import schema from "../convex/schema";

const modules = import.meta.glob("../convex/**/*.ts");
const OPERATOR = { subject: "operator", issuer: "https://example.test" };
const IMAGE = `ghcr.io/fanzzzd/runner@sha256:${"a".repeat(64)}`;
type Harness = TestConvex<typeof schema>;

function seedMachine(t: Harness, name: string, token: string, lastSeen = Date.now()) {
  return t.run((ctx) =>
    ctx.db.insert("machines", {
      name,
      os: "linux",
      labels: [],
      cpus: 16,
      memoryMiB: 32_768,
      maxSlots: 4,
      usedSlots: 0,
      lastSeen,
      token,
    }),
  );
}

describe("machines.list", () => {
  it("joins only active Attempt and Experiment state ranges", async () => {
    const t = convexTest(schema, modules);
    const machineId = await seedMachine(t, "worker-a", "token-a");
    const baseAttempt = {
      profile: "erainfra-4vcpu-ubuntu-2404",
      executor: "firecracker" as const,
      imageRelease: IMAGE,
      vcpus: 2,
      memoryMiB: 4096,
      runnerId: 1,
      machineId,
      createdAt: Date.now(),
    };
    const baseExperiment = {
      name: "smoke",
      profile: "erainfra-4vcpu-ubuntu-2404",
      executor: "firecracker" as const,
      imageRelease: IMAGE,
      vcpus: 2,
      memoryMiB: 4096,
      command: ["true"],
      timeoutSeconds: 60,
      machineId,
      createdBy: "operator",
      createdAt: Date.now(),
    };
    await t.run(async (ctx) => {
      await ctx.db.insert("attempts", {
        ...baseAttempt,
        runnerName: "active-attempt",
        state: "ready",
      });
      await ctx.db.insert("attempts", {
        ...baseAttempt,
        runnerName: "finished-attempt",
        runnerId: 2,
        state: "completed",
        finishedAt: Date.now(),
      });
      await ctx.db.insert("experiments", { ...baseExperiment, state: "running" });
      await ctx.db.insert("experiments", {
        ...baseExperiment,
        name: "finished-smoke",
        state: "failed",
        finishedAt: Date.now(),
      });
    });

    const [machine] = await t.withIdentity(OPERATOR).query(api.machines.list, {});
    expect(machine?.currentAttempts).toEqual([
      expect.objectContaining({ profile: "erainfra-4vcpu-ubuntu-2404", state: "ready" }),
    ]);
    expect(machine?.currentExperiments).toEqual([
      expect.objectContaining({ name: "smoke", state: "running" }),
    ]);
  });

  it("lists a Worker that reported a start budget, without its token", async () => {
    const t = convexTest(schema, modules);
    await seedMachine(t, "worker-a", "token-a");
    const startBudget = {
      maxStarting: 16,
      startWindowSeconds: 10,
      ioPressureLimit: 30,
      maxHoldSeconds: 20,
      starting: 0,
      held: 0,
      ioSomeAvg10: 0,
      pressureKnown: true,
      overBudget: false,
    };
    await t.mutation(api.agentApi.heartbeat, { token: "token-a", startBudget });

    const [machine] = await t.withIdentity(OPERATOR).query(api.machines.list, {});
    expect(machine?.startBudget).toMatchObject(startBudget);
    expect(machine).not.toHaveProperty("token");
  });
});

describe("machine indexed policies", () => {
  it("allocates duplicate names and legacy no-memory slots without scanning the fleet", async () => {
    const t = convexTest(schema, modules).withIdentity(OPERATOR);
    const firstToken = await t.mutation(api.machines.createRegistrationToken, {});
    const secondToken = await t.mutation(api.machines.createRegistrationToken, {});

    for (const registrationToken of [firstToken.token, secondToken.token]) {
      expect(
        await t.mutation(internal.machines.registerAgent, {
          registrationToken,
          name: "worker",
          os: "linux",
          arch: "x64",
          cpus: 32,
        }),
      ).toMatchObject({ ok: true });
    }

    const machines = await t.run((ctx) => ctx.db.query("machines").order("asc").take(10));
    expect(machines.map(({ name, maxSlots }) => ({ name, maxSlots }))).toEqual([
      { name: "worker", maxSlots: 8 },
      { name: "worker-2", maxSlots: 8 },
    ]);
  });
});
