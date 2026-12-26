import type { Doc } from "./_generated/dataModel";

/**
 * Which Attempt and Experiment states count as active. This module owns the lists: slot counts,
 * reconciliation, routing and fleet observation all import them, so a new state is classified in
 * one place. `tests/attemptStates.test.ts` fails when the schema gains a state this module does
 * not classify, or when a backend module declares its own copy.
 */

/**
 * Active Attempts that already hold a Worker slot. The scheduler reads these per Worker and adds
 * `pending` rows separately, because a pending Attempt is still waiting for placement.
 */
export const ASSIGNED_ATTEMPT_STATES = ["preparing", "ready", "running"] as const;

/** Attempts that are not finished: waiting for a Worker, or holding one. */
export const ACTIVE_ATTEMPT_STATES = ["pending", ...ASSIGNED_ATTEMPT_STATES] as const;
export type ActiveAttemptState = (typeof ACTIVE_ATTEMPT_STATES)[number];

/** Active Attempts whose Runner GitHub has not yet handed a job: every active state but `running`. */
export const IDLE_ATTEMPT_STATES = ["pending", "preparing", "ready"] as const;

export const TERMINAL_ATTEMPT_STATES = ["completed", "cancelled", "failed"] as const;

/** Active Experiments that already hold a Worker slot. `queued` rows are read separately. */
export const ASSIGNED_EXPERIMENT_STATES = ["preparing", "running"] as const;

/** Experiments that are not finished: queued for a Worker, or holding one. */
export const ACTIVE_EXPERIMENT_STATES = ["queued", ...ASSIGNED_EXPERIMENT_STATES] as const;

export const TERMINAL_EXPERIMENT_STATES = ["completed", "cancelled", "failed"] as const;

/**
 * How a finished Attempt ended, as a closed set so it can be a metric label and an alert input.
 * GitHub reports the job result as free text on JobCompleted (`succeeded`, `failed`, `canceled`);
 * anything else, or a completed Attempt with no result, is `unknown`. An Attempt the control plane
 * itself failed (lost Worker, provisioning error) is `failed`, because the job did not run to a
 * result either way.
 */
export const ATTEMPT_OUTCOMES = ["succeeded", "failed", "cancelled", "unknown"] as const;
export type AttemptOutcome = (typeof ATTEMPT_OUTCOMES)[number];

export function attemptOutcome(attempt: Pick<Doc<"attempts">, "state" | "result">): AttemptOutcome {
  if (attempt.state === "failed") return "failed";
  if (attempt.state === "cancelled") return "cancelled";
  switch (attempt.result?.trim().toLowerCase()) {
    case "succeeded":
    case "success":
      return "succeeded";
    case "failed":
    case "failure":
      return "failed";
    case "canceled":
    case "cancelled":
      return "cancelled";
    default:
      return "unknown";
  }
}

/**
 * The failure to show for an Attempt. GitHub's word that the job succeeded outranks what the
 * control plane recorded before it, such as an executor that exited nonzero after the job was
 * done. The Attempt keeps the recorded text.
 */
export function shownFailure(
  attempt: Pick<Doc<"attempts">, "state" | "result" | "lastError" | "cancelReason">,
): Pick<Doc<"attempts">, "lastError" | "cancelReason"> {
  if (attemptOutcome(attempt) === "succeeded") return {};
  return { lastError: attempt.lastError, cancelReason: attempt.cancelReason };
}
