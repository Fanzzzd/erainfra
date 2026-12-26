import assert from "node:assert/strict";
import { availableParallelism } from "node:os";
import { describe, it, type TestContext } from "node:test";

import type { ProfileSpec } from "../readiness.ts";
import {
  FakeControlPlane,
  holdProbe,
  holdPrune,
  probeStarted,
  pruneStarted,
} from "./helpers/agentDaemon.ts";
import { waitFor } from "./helpers/harness.ts";

const HOST_CORES = availableParallelism();
let images = 0;

/** A Docker Profile whose Image Release no other test uses. */
function dockerProfile(name: string, vcpus = 1): ProfileSpec {
  images += 1;
  return {
    profile: name,
    executor: "docker",
    imageRelease: `ghcr.io/fanzzzd/runner@sha256:${images.toString(16).padStart(64, "0")}`,
    vcpus,
    memoryMiB: 2048,
  };
}

async function start(t: TestContext, plane: FakeControlPlane) {
  t.after(await plane.startAgent());
}

const readyCount = (plane: FakeControlPlane, profile: ProfileSpec) =>
  plane.statesOf(profile).filter((state) => state === "ready").length;

describe("the readiness pass", () => {
  it("keeps an unchanged ready Profile ready while it is checked again", async (t) => {
    const profile = dockerProfile("p");
    const plane = new FakeControlPlane([profile]);
    await start(t, plane);
    await waitFor(() => readyCount(plane, profile) === 1);
    plane.publish();
    await waitFor(() => readyCount(plane, profile) === 2);
    assert.deepEqual(plane.statesOf(profile), ["preparing", "ready", "ready"]);
  });

  it("reports preparing again for a changed contract", async (t) => {
    const profile = dockerProfile("p");
    const plane = new FakeControlPlane([profile]);
    await start(t, plane);
    await waitFor(() => readyCount(plane, profile) === 1);
    plane.publish([{ ...profile, memoryMiB: 4096 }]);
    await waitFor(() => readyCount(plane, profile) === 2);
    assert.deepEqual(plane.statesOf(profile), ["preparing", "ready", "preparing", "ready"]);
  });

  // The old result is no proof once the control plane refused the new one.
  it("takes a ready Profile back to preparing when its next result is refused", async (t) => {
    const profile = dockerProfile("p");
    const plane = new FakeControlPlane([profile]);
    await start(t, plane);
    await waitFor(() => readyCount(plane, profile) === 1);
    plane.refuse = (report) => report.state === "ready";
    plane.publish();
    await waitFor(() => plane.statesOf(profile).length === 3);
    assert.deepEqual(plane.statesOf(profile), ["preparing", "ready", "preparing"]);
  });

  it("prepares an Image Release pinned during a pass at once", async (t) => {
    const old = dockerProfile("p");
    const release = holdProbe(old);
    t.after(release);
    const plane = new FakeControlPlane([old]);
    await start(t, plane);
    await waitFor(() => probeStarted(old));
    const repinned = dockerProfile("p");
    plane.publish([repinned]);
    release();
    await waitFor(() => readyCount(plane, repinned) === 1);
  });

  it("prepares a Profile that arrives while images are pruned at once", async (t) => {
    const firecracker: ProfileSpec = { ...dockerProfile("fc"), executor: "firecracker" };
    const release = holdPrune();
    t.after(release);
    const plane = new FakeControlPlane([firecracker]);
    await start(t, plane);
    await waitFor(pruneStarted);
    const added = dockerProfile("p");
    plane.publish([firecracker, added]);
    release();
    await waitFor(() => readyCount(plane, added) === 1);
  });
});

describe("claims during a readiness probe", () => {
  for (const [name, probeVcpus] of [
    ["every core", HOST_CORES],
    ["some cores", Math.max(1, Math.floor(HOST_CORES / 2))],
  ] as const) {
    it(`runs an Attempt as wide as the Worker while a probe uses ${name}`, async (t) => {
      const probed = dockerProfile("probed", probeVcpus);
      t.after(holdProbe(probed));
      const plane = new FakeControlPlane([probed]);
      await start(t, plane);
      await waitFor(() => probeStarted(probed));
      plane.assign("wide", dockerProfile("wide", HOST_CORES));
      await waitFor(() => plane.exits.has("wide"));
      assert.equal(plane.exits.get("wide"), 0);
    });
  }
});
