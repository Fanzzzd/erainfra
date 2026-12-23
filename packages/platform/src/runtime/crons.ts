// Crons on the Cloudflare platform. There are no Cron Triggers: each due cron becomes a row in
// `_scheduled_functions`, and the runtime's one alarm runs it like any scheduled function.
// `_cron_state` keeps each cron's next run time.

import { jsonToConvex, type JSONValue, type Value } from "convex/values";

import { ALWAYS_TRUE, type Transaction } from "../store/store.ts";
import type { Modules } from "./runtime.ts";

export const CRON_STATE = "_cron_state";

export type CronSpec = { name: string; udfPath: string; args: Value; everyMs: number };

export type CronDueSummary = {
  /** Earliest scheduled `nextRun` among crons that already have a `_cron_state` row, or null. */
  minNextRun: number | null;
  /** True when at least one registered cron has never run yet (and is therefore due at `now`). */
  hasMissing: boolean;
};

/** The crons the backend's crons.ts registers. Only interval schedules are supported yet. */
export function cronSpecs(modules: Modules): CronSpec[] {
  const crons = modules.crons?.default as
    | {
        crons: Record<
          string,
          { name: string; args: JSONValue[]; schedule: Record<string, unknown> }
        >;
      }
    | undefined;
  if (!crons) return [];
  return Object.entries(crons.crons).map(([name, spec]) => {
    const s = spec.schedule;
    if (s.type !== "interval") {
      throw new Error(
        `Cron "${name}": schedule type ${String(s.type)} is not supported on the Cloudflare platform yet`,
      );
    }
    const everyMs =
      ((s.seconds as number | undefined) ?? 0) * 1000 +
      ((s.minutes as number | undefined) ?? 0) * 60_000 +
      ((s.hours as number | undefined) ?? 0) * 3_600_000;
    return { name, udfPath: spec.name, args: jsonToConvex(spec.args[0]), everyMs };
  });
}

function loadCronStates(tx: Transaction): Map<string, Record<string, Value | undefined>> {
  const states = new Map<string, Record<string, Value | undefined>>();
  for (const row of tx.scan({
    table: CRON_STATE,
    index: "by_creation_time",
    lo: "",
    hi: "g",
    desc: false,
    hasFilter: false,
    matches: ALWAYS_TRUE,
  })) {
    const name = row.doc.name;
    if (typeof name === "string") states.set(name, row.doc);
  }
  return states;
}

/** Summarizes all crons' due times using a single scan of `_cron_state`. */
export function cronDueSummary(tx: Transaction, specs: CronSpec[]): CronDueSummary {
  if (specs.length === 0) return { minNextRun: null, hasMissing: false };
  const states = loadCronStates(tx);
  let minNextRun: number | null = null;
  let hasMissing = false;
  for (let i = 0; i < specs.length; i++) {
    const state = states.get(specs[i].name);
    if (!state) {
      hasMissing = true;
      continue;
    }
    const nextRun = state.nextRun as number;
    minNextRun = minNextRun === null ? nextRun : Math.min(minNextRun, nextRun);
  }
  return { minNextRun, hasMissing };
}

/** Computes the next cron due timestamp from a cached summary and the current clock. */
export function resolveCronDue(summary: CronDueSummary, now: number): number | null {
  if (summary.hasMissing) {
    return summary.minNextRun === null ? now : Math.min(summary.minNextRun, now);
  }
  return summary.minNextRun;
}

/** When the next cron is due. A cron that has never run is due now. */
export function nextCronDue(tx: Transaction, specs: CronSpec[], now: number): number | null {
  return resolveCronDue(cronDueSummary(tx, specs), now);
}

/**
 * Turns each due cron into a scheduled function due now, in `scheduledTable`. Its next run moves
 * one interval past now, so a long outage runs a cron once, not once per missed interval (as on
 * Convex). The caller commits `tx`.
 */
export function enqueueDueCrons(
  tx: Transaction,
  specs: CronSpec[],
  now: number,
  scheduledTable: string,
): void {
  if (specs.length === 0) return;
  const states = loadCronStates(tx);
  for (let i = 0; i < specs.length; i++) {
    const spec = specs[i];
    const state = states.get(spec.name);
    if (state && (state.nextRun as number) > now) continue;
    tx.insertSystem(scheduledTable, {
      name: spec.udfPath,
      args: [spec.args],
      scheduledTime: now,
      state: { kind: "pending" },
    });
    if (state) tx.patchSystem(state._id as string, { nextRun: now + spec.everyMs });
    else tx.insertSystem(CRON_STATE, { name: spec.name, nextRun: now + spec.everyMs });
  }
}
