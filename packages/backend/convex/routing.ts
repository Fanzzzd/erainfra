import { v } from "convex/values";

import type { Doc } from "./_generated/dataModel";
import { internalQuery } from "./_generated/server";
import {
  isSchedulableReadiness,
  loadSchedulerSnapshot,
  placeInOrder,
  READINESS_STALE_AFTER_MS,
  type SchedulerSnapshot,
  unassignedQueue,
} from "./attemptScheduler";
import { profileEgressOf } from "./egress";
import { carriesHostLabels } from "./hostLabels";
import { fallbackReasonValidator } from "./routerDecisionsModel";
import { isOverStartBudget } from "./startBudget";
import { WORKER_OFFLINE_AFTER_MS } from "./workerPolicy";

const executorValidator = v.union(
  v.literal("docker"),
  v.literal("firecracker"),
  v.literal("tart"),
  v.literal("hyperv"),
);

/**
 * The Workers that pass the scheduler's readiness predicate for this Profile now. This is what
 * "a ready Worker" means to the router and to stranded job recovery (strandedJobs.ts).
 */
export function schedulableWorkers(
  snapshot: SchedulerSnapshot,
  profile: Doc<"profiles">,
  now: number,
) {
  return (snapshot.readyByProfile.get(profile.name) ?? []).filter((readiness) =>
    isSchedulableReadiness(
      readiness,
      snapshot.evidenceByMachineProfile.get(`${readiness.machineId}:${readiness.profile}`),
      snapshot.machineById.get(readiness.machineId),
      profile,
      profileEgressOf(profile),
      now,
    ),
  );
}

/**
 * Whether a job sent to this Profile now would start without waiting, for the `/runs-on` router.
 *
 * It needs an active Profile, a controller holding the Profile's lease (ADR 0014), at least one
 * Worker that passes the scheduler's readiness predicate,
 * and live Attempts below `maxRunners` (the bound the controller's scaler applies). Then the
 * answer is "profile" in two cases:
 * - a Runner of this Profile is online and not promised to a job already waiting (one of the
 *   `minRunners` kept warm), so GitHub hands it the next job directly; or
 * - the scheduler would place one more Attempt on a Worker right now, behind every Attempt and
 *   Experiment already waiting. Placement is the scheduler's own dry run over the same snapshot
 *   `tryAssign` reads, so the readiness, slot, CPU, memory, disk and warm-pool rules are the
 *   scheduler's rules, not a second copy of them.
 *
 * Everything else is a fallback, including a backlog of any length: GitHub gives no estimate of
 * how long a queued job will wait, so a free slot now is the only promise this can keep.
 */
export const profileRoute = internalQuery({
  args: { profile: v.string() },
  returns: v.union(
    v.object({ route: v.literal("profile"), executor: executorValidator }),
    v.object({
      route: v.literal("fallback"),
      reason: fallbackReasonValidator,
      executor: v.optional(executorValidator),
    }),
  ),
  handler: async (ctx, args) => {
    const now = Date.now();
    const profile = await ctx.db
      .query("profiles")
      .withIndex("by_name", (query) => query.eq("name", args.profile))
      .unique();
    if (profile === null) {
      return { route: "fallback" as const, reason: "unknown-profile" as const };
    }
    const executor = profile.executor;
    if (profile.state !== "active") {
      return { route: "fallback" as const, reason: "paused" as const, executor };
    }

    // Without a controller nobody listens on the scale set: GitHub queues the job, and no Runner is
    // ever created for it, however many Workers are ready. Every controller from v0.2.0-rc.11 on
    // holds the lease while it listens and renews it every 10 seconds, so a lease that is free or
    // expired means the listener is gone (stopped, disabled, or lost its GitHub credential).
    const lease = await ctx.db
      .query("controllerLeases")
      .withIndex("by_profile", (query) => query.eq("profile", profile.name))
      .first();
    if (lease === null || lease.holder === undefined || lease.expiresAt <= now) {
      return { route: "fallback" as const, reason: "no-controller" as const, executor };
    }

    // Check readiness and start budget for the target Profile before loading global scheduler
    // state, so no-ready-worker and over-start-budget fallbacks never scan active work or other
    // Profiles. When placement is needed, these preloaded rows are passed directly into
    // loadSchedulerSnapshot so nothing is read twice.
    const readyRows = await ctx.db
      .query("workerReadiness")
      .withIndex("by_profile_state", (query) =>
        query.eq("profile", profile.name).eq("state", "ready"),
      )
      .collect();
    const candidateMachineIds = [...new Set(readyRows.map((row) => row.machineId))];
    const candidateMachines = await Promise.all(
      candidateMachineIds.map((machineId) => ctx.db.get(machineId)),
    );
    const candidateMachineById = new Map(
      candidateMachines
        .filter((machine): machine is NonNullable<typeof machine> => machine !== null)
        .map((machine) => [machine._id, machine]),
    );
    const preloadedEvidence = new Map<string, Doc<"readinessEvidence">>();
    if (profile.executor === "firecracker") {
      const evidenceCandidates = readyRows.filter((readiness) => {
        const machine = candidateMachineById.get(readiness.machineId);
        return (
          machine !== undefined &&
          now - machine.lastSeen < WORKER_OFFLINE_AFTER_MS &&
          carriesHostLabels(profile.workerLabels, machine.labels) &&
          readiness.executor === profile.executor &&
          readiness.imageRelease === profile.imageRelease &&
          now - readiness.checkedAt < READINESS_STALE_AFTER_MS
        );
      });
      const evidenceRows = await Promise.all(
        evidenceCandidates.map((readiness) =>
          ctx.db
            .query("readinessEvidence")
            .withIndex("by_machine_profile", (query) =>
              query.eq("machineId", readiness.machineId).eq("profile", readiness.profile),
            )
            .unique(),
        ),
      );
      for (const evidence of evidenceRows) {
        if (evidence !== null) {
          preloadedEvidence.set(`${evidence.machineId}:${evidence.profile}`, evidence);
        }
      }
    }
    const profileEgress = profileEgressOf(profile);
    const workers = readyRows.filter((readiness) =>
      isSchedulableReadiness(
        readiness,
        preloadedEvidence.get(`${readiness.machineId}:${readiness.profile}`),
        candidateMachineById.get(readiness.machineId),
        profile,
        profileEgress,
        now,
      ),
    );
    if (workers.length === 0) {
      return { route: "fallback" as const, reason: "no-ready-worker" as const, executor };
    }
    if (
      workers.every((readiness) =>
        isOverStartBudget(candidateMachineById.get(readiness.machineId), now),
      )
    ) {
      return { route: "fallback" as const, reason: "over-start-budget" as const, executor };
    }

    const snapshot = await loadSchedulerSnapshot(ctx, now, undefined, {
      extraTargetProfiles: new Set([profile.name]),
      preloadedReady: new Map([[profile.name, readyRows]]),
      preloadedEvidence,
    });
    const counts = snapshot.liveAttemptsByProfile.get(profile.name) ?? {
      pending: 0,
      preparing: 0,
      ready: 0,
      running: 0,
    };
    const live = counts.pending + counts.preparing + counts.ready + counts.running;
    // At the cap the controller creates nothing more, and GitHub may hold jobs this side cannot
    // see, so even a Runner that looks idle may already be promised to one of them.
    if (live >= profile.maxRunners) {
      return { route: "fallback" as const, reason: "saturated" as const, executor };
    }
    // Below the cap the scaler keeps live = minRunners + jobs GitHub assigned to the scale set, so
    // the jobs still waiting for a Runner are live - minRunners - running. A ready Runner beyond
    // those is idle and takes the next job at once.
    const waitingJobs = Math.max(0, live - profile.minRunners - counts.running);
    if (counts.ready > waitingJobs) {
      return { route: "profile" as const, executor };
    }

    const probe = {
      work: {
        profile: profile.name,
        executor: profile.executor,
        imageRelease: profile.imageRelease,
        vcpus: profile.vcpus,
        memoryMiB: profile.memoryMiB,
        createdAt: now,
      },
    };
    const placements = placeInOrder(snapshot, [...unassignedQueue(snapshot), probe]);
    const placed = placements.at(-1)?.machine !== undefined;
    return placed
      ? { route: "profile" as const, executor }
      : { route: "fallback" as const, reason: "saturated" as const, executor };
  },
});
