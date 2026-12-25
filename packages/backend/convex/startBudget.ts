import type { Doc } from "./_generated/dataModel";

/**
 * How long a reported state counts. The Agent heartbeats every 30 seconds, so this spans three
 * heartbeats; an older state says nothing about the Worker now and routes as if under budget.
 */
export const START_BUDGET_FRESH_MS = 90_000;

/**
 * The longest start hold a job should wait out instead of going to the fallback. It is one
 * heartbeat: a shorter hold can end before the next report, and a hosted run of the same job costs
 * minutes more than the hold does.
 */
export const START_HOLD_WORTH_WAITING_S = 30;

/**
 * Whether a job should avoid this Worker because of its start budget: the budget is spent, and the
 * Worker may hold a start for longer than the job should wait.
 */
export function isOverStartBudget(machine: Doc<"machines"> | undefined, now: number) {
  const state = machine?.startBudget;
  return (
    state !== undefined &&
    state.overBudget &&
    state.maxHoldSeconds > START_HOLD_WORTH_WAITING_S &&
    now - state.reportedAt <= START_BUDGET_FRESH_MS
  );
}
