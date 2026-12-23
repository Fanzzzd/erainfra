// Scheduled functions, crons, and Durable Object alarm management for the Cloudflare platform.

import { convexToJson, jsonToConvex, type JSONValue, type Value } from "convex/values";

import { prefixRange } from "../store/keys.ts";
import { ALWAYS_TRUE, type Store, type Transaction } from "../store/store.ts";
import {
  CRON_STATE,
  cronDueSummary,
  enqueueDueCrons,
  resolveCronDue,
  type CronDueSummary,
  type CronSpec,
} from "./crons.ts";

export const SCHEDULED = "_scheduled_functions";

const PENDING_SCHEDULED_RANGE = prefixRange(["pending"]);

export type SchedulerHost = {
  store: Store;
  crons: CronSpec[];
  now(): number;
  setAlarm?: (at: number | null) => void;
  serialized<T>(fn: () => Promise<T>): Promise<T>;
  resolveSchedulable(udfPath: string): { isMutation: boolean; isAction: boolean };
  runScheduledMutation(
    id: string,
    udfPath: string,
    args: Value,
    beforeCommit: (tx: Transaction) => void,
  ): Promise<void>;
  runScheduledAction(id: string, udfPath: string, args: Value): Promise<void>;
};

export class Scheduler {
  private cronDueCache: CronDueSummary | null = null;
  private alarmArmed = false;
  private lastAlarmAt: number | null | undefined = undefined;

  constructor(private readonly host: SchedulerHost) {}

  schedule(tx: Transaction, udfPath: string, args: Record<string, JSONValue>): JSONValue {
    const resolved = this.host.resolveSchedulable(udfPath);
    if (!resolved.isMutation && !resolved.isAction)
      throw new Error(`"${udfPath}" is not a mutation or an action`);
    const id = tx.insertSystem(SCHEDULED, {
      name: udfPath,
      args: [jsonToConvex(args.args)],
      scheduledTime: (args.ts as number) * 1000,
      state: { kind: "pending" },
    });
    return convexToJson(id);
  }

  cancel(tx: Transaction, idJson: JSONValue): void {
    const id = jsonToConvex(idJson) as string;
    const found = tx.writes.get(id) ?? this.host.store.readDoc(id);
    const state = (found?.doc as { state?: { kind: string } } | null)?.state?.kind;
    if (state === "pending" || state === "inProgress")
      tx.patchSystem(id, { state: { kind: "canceled" } });
  }

  private nextDue(): number | null {
    const tx = this.host.store.begin();
    const next = tx
      .scan(
        {
          table: SCHEDULED,
          index: "by_state_time",
          ...PENDING_SCHEDULED_RANGE,
          desc: false,
          hasFilter: false,
          matches: ALWAYS_TRUE,
        },
        undefined,
        1,
      )
      .next();
    const scheduled = next.done ? null : (next.value.doc.scheduledTime as number);
    let cron: number | null = null;
    if (this.host.crons.length > 0) {
      this.cronDueCache ??= cronDueSummary(tx, this.host.crons);
      cron = resolveCronDue(this.cronDueCache, this.host.now());
    }
    if (scheduled === null) return cron;
    if (cron === null) return scheduled;
    return Math.min(scheduled, cron);
  }

  /** When the earliest pending scheduled function is due, or null if none is pending. */
  nextScheduledTime(): number | null {
    const next = this.host.store
      .begin()
      .scan(
        {
          table: SCHEDULED,
          index: "by_state_time",
          ...PENDING_SCHEDULED_RANGE,
          desc: false,
          hasFilter: false,
          matches: ALWAYS_TRUE,
        },
        undefined,
        1,
      )
      .next();
    return next.done ? null : (next.value.doc.scheduledTime as number);
  }

  maybeArmAlarm(writes: ReadonlyMap<string, { table: string }>): void {
    let touchedScheduled = false;
    let touchedCron = false;
    for (const w of writes.values()) {
      if (w.table === SCHEDULED) touchedScheduled = true;
      else if (w.table === CRON_STATE) touchedCron = true;
    }
    if (touchedCron) this.cronDueCache = null;
    if (this.alarmArmed && !touchedScheduled && !touchedCron) return;
    this.armAlarm(false);
  }

  armAlarm(force = false): void {
    if (!this.host.setAlarm) {
      this.alarmArmed = true;
      return;
    }
    const due = this.nextDue();
    if (!force && this.alarmArmed && due === this.lastAlarmAt) return;
    this.alarmArmed = true;
    this.lastAlarmAt = due;
    this.host.setAlarm(due);
  }

  /**
   * Runs every scheduled function and cron due at `now`, then re-arms the alarm. A Durable
   * Object calls this from `alarm()`. Mutations run exactly once: the state change commits in
   * the mutation's own transaction. Actions run at most once: they are marked in progress first.
   */
  async runDue(opts: { ignoreTime?: boolean; crons?: boolean } = {}): Promise<number> {
    let ran = 0;
    if (opts.crons !== false) {
      await this.host.serialized(async () => {
        const tx = this.host.store.begin();
        enqueueDueCrons(tx, this.host.crons, this.host.now(), SCHEDULED);
        for (const w of tx.writes.values()) {
          if (w.table === CRON_STATE) {
            this.cronDueCache = null;
            break;
          }
        }
        tx.commit();
      });
    }
    for (;;) {
      const due = await this.host.serialized(async () => {
        const tx = this.host.store.begin();
        const next = tx
          .scan(
            {
              table: SCHEDULED,
              index: "by_state_time",
              ...PENDING_SCHEDULED_RANGE,
              desc: false,
              hasFilter: false,
              matches: ALWAYS_TRUE,
            },
            undefined,
            1,
          )
          .next();
        if (next.done) return null;
        if (!opts.ignoreTime && (next.value.doc.scheduledTime as number) > this.host.now())
          return null;
        return next.value.doc;
      });
      if (!due) break;
      ran++;
      await this.runScheduled(due._id as string, due.name as string, (due.args as Value[])[0]);
    }
    this.armAlarm(true);
    return ran;
  }

  private async runScheduled(id: string, udfPath: string, args: Value): Promise<void> {
    let resolved: { isMutation: boolean; isAction: boolean };
    try {
      resolved = this.host.resolveSchedulable(udfPath);
    } catch (err) {
      await this.finish(id, { kind: "failed", error: String((err as Error).message) });
      return;
    }
    if (resolved.isMutation) {
      try {
        await this.host.runScheduledMutation(id, udfPath, args, (tx) =>
          tx.patchSystem(id, { state: { kind: "success" }, completedTime: this.host.now() }),
        );
      } catch (err) {
        await this.finish(id, { kind: "failed", error: (err as Error).message });
      }
      return;
    }
    await this.finish(id, { kind: "inProgress" }, false);
    try {
      await this.host.runScheduledAction(id, udfPath, args);
      await this.finish(id, { kind: "success" });
    } catch (err) {
      await this.finish(id, { kind: "failed", error: (err as Error).message });
    }
  }

  private finish(id: string, state: Record<string, JSONValue>, completed = true): Promise<void> {
    return this.host.serialized(async () => {
      const tx = this.host.store.begin();
      tx.patchSystem(id, completed ? { state, completedTime: this.host.now() } : { state });
      tx.commit();
    });
  }
}
