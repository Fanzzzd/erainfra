// Convex's WebSocket sync protocol, served from the Cloudflare platform (ADR 0019). The dashboard's
// ConvexReactClient and the Action Runner Agent's ConvexClient connect here unmodified; only the
// deployment URL differs. The protocol is in convex/src/browser/sync/protocol.ts.
//
// Each connection is a SyncSession with three versions the client checks on every Transition: its
// query set, its identity, and a timestamp. A query re-runs only when a commit touches an ID it
// read or writes an index key inside a range it scanned.

import { convexToJson, jsonToConvex, type JSONValue, type Value } from "convex/values";

import type { Identity, QueryOutcome, Runtime } from "../runtime/runtime.ts";
import {
  cloneCommitChange,
  createReadSet,
  mergeCommitChange,
  readSetOverlaps,
  SubscriptionIndex,
  type CommitChange,
  type MutableCommitChange,
  type ReadSet,
  type SubscriptionIndexStats,
} from "../store/store.ts";

/** The part of a WebSocket a session uses. */
export interface SyncSocket {
  send(data: string): void;
  close(code?: number, reason?: string): void;
}

/** Turns a client's JWT into an identity. Throws for a token it rejects. */
export type VerifyToken = (token: string) => Promise<Identity>;

type Version = { querySet: number; ts: bigint; identity: number };

type ClientMessage =
  | { type: "Connect"; sessionId: string }
  | {
      type: "ModifyQuerySet";
      baseVersion: number;
      newVersion: number;
      modifications: (
        | { type: "Add"; queryId: number; udfPath: string; args: JSONValue[] }
        | { type: "Remove"; queryId: number }
      )[];
    }
  | {
      type: "Authenticate";
      tokenType: "User" | "Admin" | "None";
      value?: string;
      baseVersion: number;
    }
  | FunctionRequest
  | { type: "Event" };

type FunctionRequest = {
  type: "Mutation" | "Action";
  requestId: number;
  udfPath: string;
  args: JSONValue[];
};

type Modification =
  | { type: "QueryUpdated"; queryId: number; value: JSONValue; logLines: []; journal: null }
  | {
      type: "QueryFailed";
      queryId: number;
      errorMessage: string;
      errorData?: JSONValue;
      logLines: [];
      journal: null;
    }
  | { type: "QueryRemoved"; queryId: number };

type SubEntry = {
  session: SyncSession;
  queryId: number;
};

type Subscription = {
  udfPath: string;
  args: Value;
  reads: ReadSet;
  /** The last result sent, as JSON text, so an unchanged re-run sends nothing. */
  last: string | null;
  entry: SubEntry;
};

const tsBytes = new Uint8Array(8);
const tsView = new DataView(tsBytes.buffer);

/** Convex encodes a u64 as 8 little-endian bytes in base64. */
function encodeTs(ts: bigint): string {
  tsView.setBigUint64(0, ts, true);
  return btoa(String.fromCharCode(...tsBytes));
}

const encodeVersion = (v: Version) => ({
  querySet: v.querySet,
  identity: v.identity,
  ts: encodeTs(v.ts),
});

function modificationFor(queryId: number, outcome: QueryOutcome): Modification {
  if (outcome.ok) {
    return {
      type: "QueryUpdated",
      queryId,
      value: convexToJson(outcome.value),
      logLines: [],
      journal: null,
    };
  }
  return {
    type: "QueryFailed",
    queryId,
    errorMessage: outcome.error.message,
    ...(outcome.error.data === undefined ? {} : { errorData: convexToJson(outcome.error.data) }),
    logLines: [],
    journal: null,
  };
}

function failureFields(err: unknown): { result: string; errorData?: JSONValue } {
  const e = err as Error & { data?: Value };
  return {
    result: e.message,
    ...(e.data === undefined ? {} : { errorData: convexToJson(e.data) }),
  };
}

export class SyncServer {
  private readonly sessions = new Set<SyncSession>();
  private readonly inFlightSessions = new Set<SyncSession>();
  private readonly subscriptionIndex = new SubscriptionIndex<SubEntry>();
  private readonly matchScratch = new Set<SubEntry>();
  private readonly affectedScratch = new Map<SyncSession, number[]>();
  private ts: bigint;

  constructor(
    readonly runtime: Runtime,
    readonly verify: VerifyToken | null,
    private readonly now: () => number = Date.now,
  ) {
    // Nanoseconds since the epoch, as Convex's timestamps are. Starting from the clock keeps them
    // increasing across restarts of the object, so a reconnecting client never sees time go back.
    this.ts = BigInt(this.now()) * 1_000_000n;
    runtime.store.onCommit((change) => {
      this.advance();
      const matched = this.matchScratch;
      matched.clear();
      this.subscriptionIndex.match(change, matched);
      const affected = this.affectedScratch;
      affected.clear();
      for (const entry of matched) {
        let ids = affected.get(entry.session);
        if (!ids) {
          ids = [];
          affected.set(entry.session, ids);
        }
        ids.push(entry.queryId);
      }
      for (const [session, queryIds] of affected) {
        session.invalidateMatched(change, queryIds);
      }
      if (this.inFlightSessions.size > 0) {
        for (const session of this.inFlightSessions) {
          if (!affected.has(session)) session.invalidateInFlight(change);
        }
      }
      matched.clear();
      affected.clear();
    });
  }

  private advance(): void {
    const clock = BigInt(this.now()) * 1_000_000n;
    this.ts = clock > this.ts ? clock : this.ts + 1n;
  }

  currentTs(): bigint {
    return this.ts;
  }

  connect(socket: SyncSocket): SyncSession {
    const session = new SyncSession(this, socket, () => {
      this.sessions.delete(session);
      this.inFlightSessions.delete(session);
    });
    this.sessions.add(session);
    return session;
  }

  /** Updates the inverted subscription index when a query finishes running. */
  updateSubscription(entry: SubEntry, reads: ReadSet): void {
    this.subscriptionIndex.update(entry, reads);
  }

  /** Removes a query from the inverted subscription index on unsubscribe or disconnect. */
  deleteSubscription(entry: SubEntry): void {
    this.subscriptionIndex.delete(entry);
  }

  /** Tracks sessions whose query read sets are currently in flux inside `rerun`. */
  setSessionInFlight(session: SyncSession, active: boolean): void {
    if (active) this.inFlightSessions.add(session);
    else this.inFlightSessions.delete(session);
  }

  /** Bucket counts of the server's inverted subscription index, for diagnostics and tests. */
  subscriptionStats(): SubscriptionIndexStats {
    return this.subscriptionIndex.stats();
  }

  /** Sends a protocol Ping to every client. Convex clients reconnect after 60 s of silence. */
  ping(): void {
    for (const session of this.sessions) session.send({ type: "Ping" });
  }

  get size(): number {
    return this.sessions.size;
  }
}

export class SyncSession {
  private version: Version = { querySet: 0, ts: 0n, identity: 0 };
  private identity: Identity = null;
  private readonly queries = new Map<number, Subscription>();
  private chain: Promise<void> = Promise.resolve();
  /** Query IDs matched directly by the inverted subscription index while idle. */
  private dirtyQueryIds: Set<number> | null = null;
  /** Changes committed while a query rerun was in flight; null otherwise. */
  private stale: MutableCommitChange | null = null;
  private refreshQueued = false;
  private inFlight = false;
  /**
   * Set after a mutation response. The client resolves a mutation only when a Transition arrives
   * after its response, so the next refresh sends one even if no query changed.
   */
  private owesTransition = false;
  private closed = false;

  constructor(
    private readonly server: SyncServer,
    private readonly socket: SyncSocket,
    private readonly onClose: () => void,
  ) {}

  send(message: unknown): void {
    if (!this.closed) this.socket.send(JSON.stringify(message));
  }

  /** Handles one client message. Messages are handled in order; actions run beside them. */
  receive(text: string): Promise<void> {
    return this.enqueue(() => this.handle(JSON.parse(text) as ClientMessage));
  }

  close(): void {
    if (this.closed) return;
    this.closed = true;
    this.stale = null;
    this.dirtyQueryIds = null;
    this.refreshQueued = false;
    this.setInFlight(false);
    for (const sub of this.queries.values()) {
      this.server.deleteSubscription(sub.entry);
    }
    this.queries.clear();
    this.onClose();
  }

  private setInFlight(active: boolean): void {
    if (this.inFlight === active) return;
    this.inFlight = active;
    this.server.setSessionInFlight(this, active);
  }

  private scheduleRefresh(): void {
    if (this.refreshQueued || this.closed) return;
    this.refreshQueued = true;
    void this.enqueue(() => this.refresh());
  }

  private recordStale(change: CommitChange): void {
    if (this.stale) {
      mergeCommitChange(this.stale, change);
      return;
    }
    this.stale = cloneCommitChange(change);
    this.scheduleRefresh();
  }

  /** Called by SyncServer when the inverted index matched one or more subscriptions. */
  invalidateMatched(change: CommitChange, queryIds: readonly number[]): void {
    if (this.closed) return;
    if (this.inFlight) {
      this.recordStale(change);
      return;
    }
    let dirty = this.dirtyQueryIds;
    if (!dirty) {
      dirty = new Set<number>();
      this.dirtyQueryIds = dirty;
    }
    for (let i = 0; i < queryIds.length; i++) dirty.add(queryIds[i]);
    this.scheduleRefresh();
  }

  /**
   * Called by SyncServer when a commit arrives while this session has a query rerun in flight,
   * so read sets updated after the commit are still checked against it for strict serializability.
   */
  invalidateInFlight(change: CommitChange): void {
    if (this.closed || !this.inFlight) return;
    this.recordStale(change);
  }

  private enqueue(job: () => Promise<void>): Promise<void> {
    const next = this.chain.then(job).catch((err: unknown) => this.fatal((err as Error).message));
    this.chain = next;
    return next;
  }

  private fatal(error: string): void {
    this.send({ type: "FatalError", error });
    this.socket.close(1011, error.slice(0, 120));
    this.close();
  }

  private transition(modifications: Modification[], next: Partial<Version>): void {
    const end: Version = {
      ...this.version,
      ...next,
      ts: this.server.currentTs() > this.version.ts ? this.server.currentTs() : this.version.ts,
    };
    this.send({
      type: "Transition",
      startVersion: encodeVersion(this.version),
      endVersion: encodeVersion(end),
      modifications,
    });
    this.version = end;
  }

  // Runs the given subscriptions and returns a modification for each result that changed.
  private async rerun(ids: number[], always: boolean): Promise<Modification[]> {
    this.setInFlight(true);
    try {
      const subs = ids.map((id) => [id, this.queries.get(id) as Subscription] as const);
      const outcomes = await this.server.runtime.runQueries(
        subs.map(([, s]) => ({ udfPath: s.udfPath, args: s.args })),
        this.identity,
      );
      if (this.closed) return [];
      const mods: Modification[] = [];
      subs.forEach(([id, sub], i) => {
        const outcome = outcomes[i];
        const mod = modificationFor(id, outcome);
        const text = JSON.stringify(mod);
        sub.reads = outcome.reads;
        this.server.updateSubscription(sub.entry, sub.reads);
        if (always || text !== sub.last) mods.push(mod);
        sub.last = text;
      });
      return mods;
    } finally {
      this.setInFlight(false);
    }
  }

  private async refresh(): Promise<void> {
    this.refreshQueued = false;
    if (this.closed) return;
    const dirty = this.dirtyQueryIds;
    this.dirtyQueryIds = null;
    const change = this.stale;
    this.stale = null;

    const idSet = dirty ?? new Set<number>();
    if (change && (change.tables.size > 0 || change.ids.size > 0)) {
      for (const [id, sub] of this.queries) {
        if (!idSet.has(id) && readSetOverlaps(sub.reads, change)) idSet.add(id);
      }
    }
    const ids: number[] = [];
    for (const id of idSet) {
      if (this.queries.has(id)) ids.push(id);
    }
    if (ids.length === 0 && !this.owesTransition) return;
    const mods = ids.length ? await this.rerun(ids, false) : [];
    if (mods.length > 0 || this.owesTransition) this.transition(mods, {});
    this.owesTransition = false;
  }

  private async handle(msg: ClientMessage): Promise<void> {
    switch (msg.type) {
      case "Connect":
      case "Event":
        return;
      case "ModifyQuerySet":
        return this.modifyQuerySet(msg);
      case "Authenticate":
        return this.authenticate(msg);
      case "Mutation":
        return this.mutation(msg);
      case "Action":
        // An action can take seconds; query updates keep flowing while it runs.
        void this.action(msg);
        return;
    }
  }

  private async modifyQuerySet(msg: Extract<ClientMessage, { type: "ModifyQuerySet" }>) {
    if (msg.baseVersion !== this.version.querySet) {
      throw new Error(
        `ModifyQuerySet base version ${msg.baseVersion} does not match ${this.version.querySet}`,
      );
    }
    const added: number[] = [];
    const removed: Modification[] = [];
    for (const m of msg.modifications) {
      if (m.type === "Add") {
        const previous = this.queries.get(m.queryId);
        if (previous) this.server.deleteSubscription(previous.entry);
        this.queries.set(m.queryId, {
          udfPath: m.udfPath,
          args: jsonToConvex(m.args[0] ?? {}),
          reads: createReadSet(),
          last: null,
          entry: { session: this, queryId: m.queryId },
        });
        added.push(m.queryId);
      } else {
        const existing = this.queries.get(m.queryId);
        if (existing) {
          this.server.deleteSubscription(existing.entry);
          this.queries.delete(m.queryId);
        }
        removed.push({ type: "QueryRemoved", queryId: m.queryId });
      }
    }
    const mods = added.length ? await this.rerun(added, true) : [];
    this.transition([...removed, ...mods], { querySet: msg.newVersion });
  }

  private async authenticate(msg: Extract<ClientMessage, { type: "Authenticate" }>) {
    let identity: Identity = null;
    try {
      if (msg.tokenType === "Admin") throw new Error("Admin authentication is not supported");
      if (msg.tokenType === "User") {
        if (!this.server.verify) throw new Error("This deployment has no auth providers");
        identity = await this.server.verify(msg.value ?? "");
      }
    } catch (err) {
      this.send({
        type: "AuthError",
        error: (err as Error).message,
        baseVersion: msg.baseVersion,
        authUpdateAttempted: true,
      });
      return;
    }
    this.identity = identity;
    // Every query depends on who is asking, so all of them re-run. The Transition raises the
    // identity version, which is how the client learns its token was accepted.
    const mods = await this.rerun([...this.queries.keys()], false);
    this.transition(mods, { identity: msg.baseVersion + 1 });
  }

  private async mutation(msg: FunctionRequest) {
    try {
      const value = await this.server.runtime.run(msg.udfPath, jsonToConvex(msg.args[0] ?? {}), {
        identity: this.identity,
        expect: "mutation",
        publicOnly: true,
      });
      this.send({
        type: "MutationResponse",
        requestId: msg.requestId,
        success: true,
        result: convexToJson(value),
        ts: encodeTs(this.server.currentTs()),
        logLines: [],
      });
      this.owesTransition = true;
      this.scheduleRefresh();
    } catch (err) {
      this.send({
        type: "MutationResponse",
        requestId: msg.requestId,
        success: false,
        ...failureFields(err),
        logLines: [],
      });
    }
  }

  private async action(msg: FunctionRequest) {
    try {
      const value = await this.server.runtime.run(msg.udfPath, jsonToConvex(msg.args[0] ?? {}), {
        identity: this.identity,
        expect: "action",
        publicOnly: true,
      });
      this.send({
        type: "ActionResponse",
        requestId: msg.requestId,
        success: true,
        result: convexToJson(value),
        logLines: [],
      });
    } catch (err) {
      this.send({
        type: "ActionResponse",
        requestId: msg.requestId,
        success: false,
        ...failureFields(err),
        logLines: [],
      });
    }
  }
}
