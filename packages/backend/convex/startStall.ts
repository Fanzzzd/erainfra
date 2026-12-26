import type { Doc, Id } from "./_generated/dataModel";
import type { MutationCtx } from "./_generated/server";

/**
 * How long a Worker may hold Attempts without starting any before it counts as stalled.
 *
 * Measured on ubuntu0 from 2026-12-12 to 2026-12-26: 3,641 started Attempts took a median of 8.7 s,
 * a 99th percentile of 128.5 s and at most 339 s from creation to start. Replayed second by second
 * on those Attempts, 7 minutes never marks the Worker before the outage of 2026-12-26, even with each
 * start known 90 s late. With starts 38 s late, 5 minutes marks it for 57 s of healthy time.
 */
export const START_STALL_AFTER_MS = 7 * 60_000;

/** The longest gap between one Attempt's failure and the next one's placement in one stall. */
const REPLACEMENT_GAP_MS = 60_000;

type StallMark = Pick<Doc<"machines">, "startStalledSince">;

/** Whether the control plane found the Worker taking Attempts without starting them. */
export function isStartStalled(machine: StallMark) {
  return machine.startStalledSince !== undefined;
}

/** Why a Worker's readiness rows do not count while it is stalled, or undefined when it is not. */
export function startStallDetail(machine: StallMark) {
  return isStartStalled(machine)
    ? "Attempts assigned to this Worker are not starting, so it gets no new ones"
    : undefined;
}

/**
 * Marks each Worker that takes Attempts without starting them. A marked Worker is not ready
 * (isSchedulableReadiness), so the scheduler places nothing on it and `/runs-on` answers the
 * fallback. `live` are the live Attempts whose Worker is still reporting. Returns how many Workers
 * lost their mark.
 *
 * Attempts that failed before they started count as well as waiting ones: a boot that times out is
 * replaced at once, so no single Attempt need wait long on a Worker that starts nothing. The mark
 * goes when an Attempt starts, or once START_STALL_AFTER_MS passed with none waiting or failing;
 * the Worker then gets work again, and is marked again if it still starts nothing.
 *
 * Only Firecracker Attempts count: the limit was measured on them, and a cold Docker pull or Tart
 * clone may take longer.
 */
export async function markStartStalls(
  ctx: MutationCtx,
  machines: Iterable<Doc<"machines">>,
  live: readonly Doc<"attempts">[],
  now: number,
) {
  const waiting = live.filter(
    (attempt) =>
      attempt.executor === "firecracker" &&
      (attempt.state === "pending" || attempt.state === "preparing"),
  );
  let recovered = 0;
  for (const machine of machines) {
    const own = await withoutIdleRunners(
      ctx,
      waiting.filter((attempt) => attempt.machineId === machine._id),
      now,
    );
    const marked = isStartStalled(machine);
    if (own.length === 0 && !marked) continue;
    const stalled = await startsNothing(ctx, machine, own, live, now);
    if (stalled === marked) continue;
    await ctx.db.patch(machine._id, { startStalledSince: stalled ? now : undefined });
    if (!stalled) recovered += 1;
  }
  return recovered;
}

async function startsNothing(
  ctx: MutationCtx,
  machine: Doc<"machines">,
  waiting: readonly Doc<"attempts">[],
  live: readonly Doc<"attempts">[],
  now: number,
) {
  const since = now - START_STALL_AFTER_MS;
  const startedLately = (attempt: Doc<"attempts">) => (attempt.startedAt ?? 0) >= since;
  if (live.some((attempt) => attempt.machineId === machine._id && startedLately(attempt))) {
    return false;
  }
  const failed = await finishedSince(ctx, machine._id, "failed", since);
  const unstarted = [
    ...waiting,
    ...failed.filter(
      (attempt) => attempt.executor === "firecracker" && attempt.startedAt === undefined,
    ),
  ];
  const stalled = isStartStalled(machine)
    ? unstarted.length > 0
    : unstartedSince(unstarted, now) < since;
  if (!stalled) return false;
  // An Attempt that started within the window and is no longer live finished within it too.
  for (const state of ["completed", "cancelled"] as const) {
    if ((await finishedSince(ctx, machine._id, state, since)).some(startedLately)) return false;
  }
  return !failed.some(startedLately);
}

/**
 * Since when the Worker held an Attempt that did not start, without a longer break than a
 * replacement takes. An old failure followed by quiet minutes says nothing about the next Attempt.
 * An Attempt counts from its claim. Nothing records when an unclaimed one was placed, and its
 * creation time would count the wait for a free slot, so it cannot mark a Worker; it only keeps a
 * mark that is there.
 */
function unstartedSince(unstarted: readonly Doc<"attempts">[], now: number) {
  let since = now;
  const end = (attempt: Doc<"attempts">) => attempt.finishedAt ?? now;
  for (const attempt of unstarted.toSorted((left, right) => end(right) - end(left))) {
    if (since - end(attempt) > REPLACEMENT_GAP_MS) break;
    since = Math.min(since, attempt.claimedAt ?? end(attempt));
  }
  return since;
}

function finishedSince(
  ctx: MutationCtx,
  machineId: Id<"machines">,
  state: "completed" | "cancelled" | "failed",
  since: number,
) {
  return ctx.db
    .query("attempts")
    .withIndex("by_machine_state_finishedAt", (query) =>
      query.eq("machineId", machineId).eq("state", state).gte("finishedAt", since),
    )
    .collect();
}

/**
 * Drops one Worker's overdue claimed Attempts that may be online already. Nothing reports a Runner
 * as online before its job starts, and two things leave one without a start: a Profile's
 * `minRunners` wait for a job, and the start is unknown while no controller holds the Profile's
 * lease to report it.
 *
 * Any Worker may hold all of a Profile's idle Runners, so each Worker is judged on its own: only
 * more overdue Attempts than `minRunners` on that Worker prove that one of them is stuck. Counting
 * over all Workers would blame a Worker with a healthy idle Runner for another Worker's stuck one.
 */
async function withoutIdleRunners(
  ctx: MutationCtx,
  attempts: readonly Doc<"attempts">[],
  now: number,
) {
  const mayBeIdle = (attempt: Doc<"attempts">) =>
    attempt.state === "preparing" && (attempt.claimedAt ?? now) < now - START_STALL_AFTER_MS;
  const kept = attempts.filter((attempt) => !mayBeIdle(attempt));
  const claimed = attempts.filter(mayBeIdle);
  for (const name of new Set(claimed.map((attempt) => attempt.profile))) {
    const own = claimed.filter((attempt) => attempt.profile === name);
    const [profile, lease] = await Promise.all([
      ctx.db
        .query("profiles")
        .withIndex("by_name", (query) => query.eq("name", name))
        .unique(),
      ctx.db
        .query("controllerLeases")
        .withIndex("by_profile", (query) => query.eq("profile", name))
        .first(),
    ]);
    const reported = lease !== null && lease.holder !== undefined && lease.expiresAt > now;
    if (reported && own.length > (profile?.minRunners ?? 0)) kept.push(...own);
  }
  return kept;
}
