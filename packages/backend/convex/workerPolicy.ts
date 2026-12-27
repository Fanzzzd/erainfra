import type { Doc } from "./_generated/dataModel";
import type { QueryCtx } from "./_generated/server";
import { carriesHostLabels } from "./hostLabels";

// Workers heartbeat well inside this window. Two missed minutes is the shared
// cutoff for availability, scheduling, and reconciliation decisions.
export const WORKER_OFFLINE_AFTER_MS = 2 * 60_000;

/**
 * How much of a Worker's measured CPUs or memory guests may reserve: 90%, rounded down, so the
 * host keeps room for its own processes. A guest that needs the whole host is measured against the
 * whole host, so a Worker sized exactly for one guest can still run it. `hostTotal` and
 * `guestSize` share a unit, vCPUs or MiB. The rule is owned by `testdata/host-envelope-cases.json`;
 * the Action Runner Agent's warm-pool check runs the same cases (apps/action-runner-agent/readiness.ts).
 *
 * `overcommit` is the Worker's factor (overcommitOf). It scales the 90% and never the whole-host
 * exception: a guest that takes the whole host shares it with nobody. Placement therefore passes
 * the largest guest that would run, so the order in which guests arrive does not matter. The factor
 * has at most two decimals, so the limit is computed in whole hundredths: in binary,
 * 100 * 0.9 * 1.4 falls just short of 126.
 */
export function usableHostCapacity(hostTotal: number, guestSize: number, overcommit = 1) {
  return guestSize >= hostTotal
    ? hostTotal
    : Math.floor((hostTotal * 9 * Math.round(overcommit * 100)) / 1000);
}

/** The largest factor an admin may set. A factor of 2 already promises each CPU twice. */
export const MAX_OVERCOMMIT = 2;

/** Whether an admin may set this factor: 1 to MAX_OVERCOMMIT, with at most two decimals. */
export function isOvercommitFactor(factor: number) {
  return factor >= 1 && factor <= MAX_OVERCOMMIT && Math.round(factor * 100) / 100 === factor;
}

/**
 * How far one Attempt or Experiment may reserve past the Worker's 90%. Only a Firecracker guest
 * may: the host schedules its vCPUs and gives it memory as it touches it. A Docker Attempt owns
 * its range of CPUs, so it is placed as if the Worker had no factor.
 */
export function overcommitOf(
  worker: Pick<Doc<"machines">, "overcommit">,
  executor: Doc<"profiles">["executor"],
) {
  return executor === "firecracker" ? (worker.overcommit ?? 1) : 1;
}

/**
 * The active Profiles a Worker serves: an executor its OS can run, and every
 * label the Profile is pinned to (ADR 0017). This is the list the Worker reads
 * to prepare images and report readiness, and the list its slot envelope is
 * sized against.
 */
export async function servedProfiles(
  ctx: QueryCtx,
  worker: Pick<Doc<"machines">, "os" | "labels">,
) {
  const compatibleExecutors =
    worker.os === "linux"
      ? new Set(["docker", "firecracker"])
      : new Set([worker.os === "mac" ? "tart" : "hyperv"]);
  return (
    await ctx.db
      .query("profiles")
      .withIndex("by_state", (q) => q.eq("state", "active"))
      .collect()
  )
    .filter(
      (profile) =>
        compatibleExecutors.has(profile.executor) &&
        carriesHostLabels(profile.workerLabels, worker.labels),
    )
    .toSorted((left, right) => left.name.localeCompare(right.name));
}

/**
 * The memory one slot needs on this Worker: the largest Profile it serves, or
 * undefined when it serves none yet. Read when host facts or a benchmark are
 * reported, so a Profile added or resized later reaches the slot count at the
 * Worker's next boot or daily benchmark, not immediately.
 */
export async function largestServedProfileMemoryMiB(
  ctx: QueryCtx,
  worker: Pick<Doc<"machines">, "os" | "labels">,
) {
  const sizes = (await servedProfiles(ctx, worker)).map((profile) => profile.memoryMiB);
  return sizes.length === 0 ? undefined : Math.max(...sizes);
}
