// Runs the backend's unmodified Convex functions against the SQLite store by answering Convex's
// syscalls (ADR 0019). Convex's own npm code builds `ctx` and turns every `ctx` call into a
// syscall on `globalThis.Convex`; this runtime answers them.
//
// Concurrency: one Runtime serializes every query and mutation through one queue, so a query
// reads one consistent state and mutations are serializable, as on Convex. Actions run outside
// the queue and reach the store only through nested queries and mutations, which queue.

import { AsyncLocalStorage } from "node:async_hooks";

import { actionGeneric, mutationGeneric, queryGeneric } from "convex/server";
import { convexToJson, jsonToConvex, type JSONValue, type Value } from "convex/values";

import { planFromSerialized, type SerializedQuery } from "../store/serialized.ts";
import type { Sql } from "../store/sql.ts";
import {
  Store,
  type RawRow,
  type ReadSet,
  type Row,
  type SchemaInfo,
  type Transaction,
} from "../store/store.ts";
import { CRON_STATE, cronSpecs } from "./crons.ts";
import { Files, STORAGE, UPLOADS, type FileStore } from "./files.ts";
import { FunctionError, asFunctionError, rethrowable } from "./functionError.ts";
import { SCHEDULED, Scheduler } from "./scheduler.ts";
import { checkJson, type JsonValidator } from "./validateJson.ts";

export { FunctionError } from "./functionError.ts";

export type { FileStore } from "./files.ts";

export type Kind = "query" | "mutation" | "action";

/** A module's exports, keyed by the module's path under convex/ without extension. */
export type Modules = Record<string, Record<string, unknown>>;

/** The user identity `ctx.auth.getUserIdentity()` returns, or null when signed out. */
export type Identity = Record<string, JSONValue> | null;

export type QueryOutcome =
  | { ok: true; value: Value; reads: ReadSet }
  | { ok: false; error: FunctionError; reads: ReadSet };

export type RuntimeOptions = {
  modules: Modules;
  schema: SchemaInfo;
  sql: Sql;
  files?: FileStore;
  /** The deployment's public URL, for `ctx.storage.getUrl` and `process.env.CONVEX_SITE_URL`. */
  siteUrl?: string;
  /** Called with the time the next scheduled function or cron is due, or null when none is. */
  setAlarm?: (at: number | null) => void;
  now?: () => number;
  /**
   * Treat a match on the root prefix route ("/*") as no match. The backend registers that route
   * only for Convex's static-hosting component; on Cloudflare, Workers Static Assets serves the
   * dashboard instead.
   */
  staticCatchAll?: boolean;
};

type QueryStream = { raw: true; iter: Iterator<RawRow> } | { raw: false; iter: Iterator<Row> };

type Invocation = {
  runtime: Runtime;
  kind: Kind;
  tx: Transaction | null;
  identity: Identity;
  udfPath: string;
  requestId: string;
  scheduledFunctionId: string | null;
  streams: Map<string, QueryStream>;
  streamSeq: number;
};

type RegisteredFunction = {
  isQuery?: boolean;
  isMutation?: boolean;
  isAction?: boolean;
  isHttp?: boolean;
  isPublic?: boolean;
  isInternal?: boolean;
  exportArgs(): string;
  exportReturns?: () => string | null;
  invokeQuery?(args: string): Promise<string>;
  invokeMutation?(args: string): Promise<string>;
  invokeAction?(requestId: string, args: string): Promise<string>;
  invokeHttpAction?(request: Request): Promise<Response>;
};

const als = new AsyncLocalStorage<Invocation>();

function currentInvocation(op: string): Invocation {
  const inv = als.getStore();
  if (!inv) throw new Error(`Convex syscall ${op} outside a function invocation`);
  return inv;
}

let globalInstalled = false;
function installGlobalConvex(): void {
  if (globalInstalled) return;
  globalInstalled = true;
  (globalThis as { Convex?: unknown }).Convex = {
    syscall(op: string, args: string): string {
      const inv = currentInvocation(op);
      return JSON.stringify(inv.runtime.syscall(inv, op, JSON.parse(args)));
    },
    async asyncSyscall(op: string, args: string): Promise<string> {
      const inv = currentInvocation(op);
      return inv.runtime.asyncSyscallJson(inv, op, JSON.parse(args));
    },
    // Actions pass Blobs through jsSyscall, unserialized (storage_impl.js in convex).
    jsSyscall(op: string, args: Record<string, unknown>): Promise<unknown> {
      const inv = currentInvocation(op);
      return inv.runtime.jsSyscall(inv, op, args);
    },
  };
}

/** Set on the 404 for a path no HTTP route matches, so a host can fall back to static files. */
export const NO_ROUTE = "X-EraInfra-No-Route";

/** System tables and the indexes the runtime needs on them. */
export function withSystemTables(schema: SchemaInfo): SchemaInfo {
  return {
    ...schema,
    tables: {
      ...schema.tables,
      [SCHEDULED]: { indexes: { by_state_time: ["state.kind", "scheduledTime"] } },
      [STORAGE]: { indexes: {} },
      [CRON_STATE]: { indexes: { by_name: ["name"] } },
      [UPLOADS]: { indexes: { by_token: ["token"] } },
    },
  };
}

function normalizeModulePath(path: string): string {
  return path.replace(/^\.\//, "").replace(/\.(js|ts|mjs|cjs|jsx|tsx)$/, "");
}

/** Builds a Modules map from `import.meta.glob`-style keys such as "./infra/nodes.ts". */
export function modulesFrom(entries: Record<string, Record<string, unknown>>): Modules {
  const out: Modules = {};
  for (const [k, v] of Object.entries(entries)) out[normalizeModulePath(k)] = v;
  return out;
}

function newRequestId(): string {
  return crypto.randomUUID().replaceAll("-", "");
}

export class Runtime {
  readonly store: Store;
  private queue: Promise<unknown> = Promise.resolve();
  private readonly now: () => number;
  private readonly files: Files;
  private readonly scheduler: Scheduler;
  private readonly resolvedCache = new Map<
    string,
    { fn: RegisteredFunction; path: string; kind: Kind }
  >();
  private readonly argValidatorCache = new WeakMap<RegisteredFunction, JsonValidator>();
  private readonly returnValidatorCache = new WeakMap<RegisteredFunction, JsonValidator | null>();

  constructor(private readonly options: RuntimeOptions) {
    installGlobalConvex();
    this.store = new Store(options.sql, withSystemTables(options.schema));
    this.now = options.now ?? Date.now;
    const crons = cronSpecs(options.modules);
    this.files = new Files({
      store: this.store,
      serialized: (fn) => this.serialized(fn),
      now: () => this.now(),
      siteUrl: options.siteUrl,
      files: options.files,
    });
    this.scheduler = new Scheduler({
      store: this.store,
      crons,
      now: () => this.now(),
      setAlarm: options.setAlarm,
      serialized: (fn) => this.serialized(fn),
      resolveSchedulable: (udfPath) => {
        const { fn } = this.resolve(udfPath);
        return { isMutation: Boolean(fn.isMutation), isAction: Boolean(fn.isAction) };
      },
      runScheduledMutation: async (id, udfPath, args, beforeCommit) => {
        const { fn, path } = this.resolve(udfPath);
        await this.serialized(() =>
          this.transaction("mutation", fn, path, args, null, id, beforeCommit),
        );
      },
      runScheduledAction: async (id, udfPath, args) => {
        const { fn, path } = this.resolve(udfPath);
        await this.invokeAction(fn, path, args, null, id);
      },
    });
  }

  /** Stores the body of a POST to an upload URL. Returns the storage ID, or null for a bad token. */
  upload(token: string, bytes: Uint8Array, contentType: string | undefined) {
    return this.files.upload(token, bytes, contentType);
  }

  /** A stored file's bytes, for serving `ctx.storage.getUrl` URLs. */
  readFile(id: string) {
    return this.files.bytes(null, id);
  }

  // ---- function lookup ----------------------------------------------------------------------

  private resolve(udfPath: string): { fn: RegisteredFunction; path: string; kind: Kind } {
    const cached = this.resolvedCache.get(udfPath);
    if (cached) return cached;
    const [modulePart, exportName = "default"] = udfPath.split(":");
    const path = normalizeModulePath(modulePart);
    const mod = this.options.modules[path];
    const fn = mod?.[exportName] as RegisteredFunction | undefined;
    if (!fn || (typeof fn.exportArgs !== "function" && !fn.isHttp)) {
      throw new Error(`Could not find function "${udfPath}"`);
    }
    const resolved = { fn, path: `${path}:${exportName}`, kind: this.kindOf(fn) };
    this.resolvedCache.set(udfPath, resolved);
    return resolved;
  }

  private kindOf(fn: RegisteredFunction): Kind {
    if (fn.isQuery) return "query";
    if (fn.isMutation) return "mutation";
    if (fn.isAction) return "action";
    throw new Error("not a query, mutation or action");
  }

  // ---- public entry points ------------------------------------------------------------------

  private serialized<T>(fn: () => Promise<T>): Promise<T> {
    const run = this.queue.then(fn, fn);
    this.queue = run.catch(() => undefined);
    return run;
  }

  /** Runs a public or internal function by path ("module:export") from outside the backend. */
  async run(
    udfPath: string,
    args: Value,
    opts: { identity?: Identity; expect?: Kind; publicOnly?: boolean } = {},
  ): Promise<Value> {
    const { fn, path, kind } = this.resolve(udfPath);
    if (opts.expect && opts.expect !== kind)
      throw new Error(`"${udfPath}" is a ${kind}, not a ${opts.expect}`);
    if (opts.publicOnly && !fn.isPublic)
      throw new Error(`Could not find public function "${udfPath}"`);
    const identity = opts.identity ?? null;
    if (kind === "action") return this.invokeAction(fn, path, args, identity, null);
    return this.serialized(() => this.transaction(kind, fn, path, args, identity, null));
  }

  /**
   * Runs public queries for live subscriptions, all against one snapshot. Each result carries the
   * scoped read set (IDs and index ranges) its query read, so unrelated commits skip it.
   */
  runQueries(
    queries: readonly { udfPath: string; args: Value }[],
    identity: Identity,
  ): Promise<QueryOutcome[]> {
    return this.serialized(async () => {
      const out: QueryOutcome[] = [];
      for (const { udfPath, args } of queries) {
        const tx = this.store.begin();
        try {
          const { fn, path } = this.resolve(udfPath);
          if (!fn.isQuery || !fn.isPublic)
            throw new Error(`Could not find public query "${udfPath}"`);
          this.checkArgs(fn, path, args, tx);
          const inv = this.invocation("query", tx, identity, path, null);
          const value = await this.call(fn, "query", inv, args);
          this.checkReturns(fn, path, value, tx);
          out.push({ ok: true, value, reads: tx.readSet });
        } catch (err) {
          out.push({ ok: false, error: asFunctionError(err), reads: tx.readSet });
        }
      }
      return out;
    });
  }

  /** Runs `fn` with a raw transaction, for tests and data migrations (convex-test's `t.run`). */
  runInTransaction<T>(fn: (tx: Transaction) => Promise<T> | T): Promise<T> {
    return this.serialized(async () => {
      const tx = this.store.begin();
      const result = await fn(tx);
      tx.commit();
      this.scheduler.maybeArmAlarm(tx.writes);
      return result;
    });
  }

  /**
   * Runs `handler` as an anonymous query, mutation or action with a real Convex `ctx`, and returns
   * whatever it returns, unconverted. convex-test's `t.run` is this with kind "mutation".
   */
  async inline<T>(
    kind: Kind,
    handler: (ctx: never) => Promise<T> | T,
    identity: Identity = null,
  ): Promise<T> {
    let out: T | undefined;
    const wrapped = async (ctx: never) => {
      out = await handler(ctx);
      return null;
    };
    const builder =
      kind === "query" ? queryGeneric : kind === "mutation" ? mutationGeneric : actionGeneric;
    const fn = (builder as (d: unknown) => unknown)({ handler: wrapped }) as RegisteredFunction;
    if (kind === "action") await this.invokeAction(fn, "inline", {}, identity, null);
    else await this.serialized(() => this.transaction(kind, fn, "inline", {}, identity, null));
    return out as T;
  }

  /** Answers an HTTP request with the backend's `http.ts` router. */
  async http(request: Request): Promise<Response> {
    const router = this.options.modules.http?.default as
      | { lookup(path: string, method: string): [RegisteredFunction, string, string] | null }
      | undefined;
    if (!router) return new Response("No HTTP routes", { status: 404 });
    const url = new URL(request.url);
    const match = router.lookup(url.pathname, request.method);
    // With `staticCatchAll`, the root prefix route "/*" belongs to Convex's static-hosting
    // component, whose job the host's static files do; treat it as no match.
    const isStaticCatchAll = this.options.staticCatchAll === true && match?.[2] === "/*";
    if (!match || isStaticCatchAll) {
      return new Response("No matching route", { status: 404, headers: { [NO_ROUTE]: "1" } });
    }
    const [handler] = match;
    const inv = this.invocation(
      "action",
      null,
      null,
      `http:${request.method} ${url.pathname}`,
      null,
    );
    return als.run(inv, () =>
      (handler.invokeHttpAction as (r: Request) => Promise<Response>)(request),
    );
  }

  // ---- invocation ---------------------------------------------------------------------------

  private invocation(
    kind: Kind,
    tx: Transaction | null,
    identity: Identity,
    udfPath: string,
    scheduledFunctionId: string | null,
  ): Invocation {
    return {
      runtime: this,
      kind,
      tx,
      identity,
      udfPath,
      requestId: newRequestId(),
      scheduledFunctionId,
      streams: new Map(),
      streamSeq: 0,
    };
  }

  private checkArgs(
    fn: RegisteredFunction,
    path: string,
    args: Value,
    tx: Transaction | null,
  ): void {
    let validator = this.argValidatorCache.get(fn);
    if (!validator) {
      validator = JSON.parse(fn.exportArgs()) as JsonValidator;
      this.argValidatorCache.set(fn, validator);
    }
    const err = checkJson(validator, args, "args", (id) => this.tableOfId(id, tx));
    if (err) throw new Error(`ArgumentValidationError in ${path}: ${err}`);
  }

  private checkReturns(
    fn: RegisteredFunction,
    path: string,
    result: Value,
    tx: Transaction | null,
  ): void {
    let validator = this.returnValidatorCache.get(fn);
    if (validator === undefined) {
      const exported = fn.exportReturns?.();
      validator = exported ? (JSON.parse(exported) as JsonValidator | null) : null;
      this.returnValidatorCache.set(fn, validator);
    }
    if (!validator) return;
    const err = checkJson(validator, result, "return value", (id) => this.tableOfId(id, tx));
    if (err) throw new Error(`ReturnsValidationError in ${path}: ${err}`);
  }

  private tableOfId(id: string, tx: Transaction | null): string | null {
    return tx ? tx.tableOfId(id) : this.store.tableOfId(id);
  }

  private async call(
    fn: RegisteredFunction,
    kind: Kind,
    inv: Invocation,
    args: Value,
  ): Promise<Value> {
    const argsStr = JSON.stringify(convexToJson([args]));
    let resultStr: string;
    try {
      resultStr = await als.run(inv, () => {
        if (kind === "query") return (fn.invokeQuery as (a: string) => Promise<string>)(argsStr);
        if (kind === "mutation")
          return (fn.invokeMutation as (a: string) => Promise<string>)(argsStr);
        return (fn.invokeAction as (r: string, a: string) => Promise<string>)(
          inv.requestId,
          argsStr,
        );
      });
    } catch (err) {
      throw asFunctionError(err);
    } finally {
      inv.streams.clear();
    }
    return jsonToConvex(JSON.parse(resultStr));
  }

  /** A query or mutation in its own transaction. Commits a mutation unless it throws. */
  private async transaction(
    kind: Kind,
    fn: RegisteredFunction,
    path: string,
    args: Value,
    identity: Identity,
    scheduledFunctionId: string | null,
    beforeCommit?: (tx: Transaction) => void,
  ): Promise<Value> {
    const tx = this.store.begin();
    this.checkArgs(fn, path, args, tx);
    const inv = this.invocation(kind, tx, identity, path, scheduledFunctionId);
    const result = await this.call(fn, kind, inv, args);
    this.checkReturns(fn, path, result, tx);
    if (kind === "mutation") {
      beforeCommit?.(tx);
      tx.commit();
      this.scheduler.maybeArmAlarm(tx.writes);
    }
    return result;
  }

  private async invokeAction(
    fn: RegisteredFunction,
    path: string,
    args: Value,
    identity: Identity,
    scheduledFunctionId: string | null,
  ): Promise<Value> {
    this.checkArgs(fn, path, args, null);
    const inv = this.invocation("action", null, identity, path, scheduledFunctionId);
    const result = await this.call(fn, "action", inv, args);
    this.checkReturns(fn, path, result, null);
    return result;
  }

  // A nested query or mutation called from a query or mutation runs inside the caller's
  // transaction. A nested mutation that throws rolls back only its own writes, as in Convex.
  private async nestedInTransaction(
    inv: Invocation,
    kind: Kind,
    udfPath: string,
    args: Value,
  ): Promise<Value> {
    const { fn, path, kind: calleeKind } = this.resolve(udfPath);
    if (calleeKind !== kind) throw new Error(`"${udfPath}" is a ${calleeKind}, not a ${kind}`);
    if (inv.kind === "query" && kind === "mutation")
      throw new Error("A query cannot run a mutation");
    const tx = inv.tx as Transaction;
    this.checkArgs(fn, path, args, tx);
    const saved = new Map(tx.writes);
    const child = this.invocation(kind, tx, inv.identity, path, null);
    try {
      const result = await this.call(fn, kind, child, args);
      this.checkReturns(fn, path, result, tx);
      return result;
    } catch (err) {
      tx.writes.clear();
      for (const [k, v] of saved) tx.writes.set(k, v);
      throw err;
    }
  }

  // ---- syscalls -----------------------------------------------------------------------------

  private requireTx(inv: Invocation, op: string): Transaction {
    if (!inv.tx) throw new Error(`${op} is only available in queries and mutations`);
    return inv.tx;
  }

  private requireMutation(inv: Invocation, op: string): Transaction {
    if (inv.kind !== "mutation" || !inv.tx) throw new Error(`${op} is only available in mutations`);
    return inv.tx;
  }

  /** Synchronous syscalls. */
  syscall(inv: Invocation, op: string, args: Record<string, JSONValue>): JSONValue {
    switch (op) {
      case "1.0/db/normalizeId": {
        const tx = this.requireTx(inv, op);
        return { id: tx.normalizeId(args.table as string, args.idString as string) };
      }
      case "1.0/queryStream": {
        const tx = this.requireTx(inv, op);
        const { plan, limit } = planFromSerialized(
          this.store,
          args.query as unknown as SerializedQuery,
        );
        const queryId = String(++inv.streamSeq);
        const effLimit = limit === null ? undefined : limit;
        if (!plan.hasFilter) {
          inv.streams.set(queryId, {
            raw: true,
            iter: tx.scanRaw(plan, undefined, effLimit)[Symbol.iterator](),
          });
        } else {
          inv.streams.set(queryId, {
            raw: false,
            iter: tx.scan(plan, undefined, effLimit)[Symbol.iterator](),
          });
        }
        return { queryId };
      }
      case "1.0/queryCleanup":
        inv.streams.delete(args.queryId as string);
        return {};
      case "1.0/getSnapshotTs":
        return convexToJson(BigInt(Math.floor(this.now() * 1e6)));
      default:
        throw new Error(`Convex syscall ${op} is not supported on the Cloudflare platform`);
    }
  }

  /** Fast JSON-returning wrapper for async syscalls that avoids redundant parse/stringify cycles. */
  async asyncSyscallJson(
    inv: Invocation,
    op: string,
    args: Record<string, JSONValue>,
  ): Promise<string> {
    if (op === "1.0/queryStreamNext") {
      const stream = inv.streams.get(args.queryId as string);
      if (!stream) throw new Error("query stream is closed");
      if (stream.raw) {
        const next = stream.iter.next();
        return next.done
          ? '{"value":null,"done":true}'
          : `{"value":${next.value.rawJson},"done":false}`;
      }
      const next = stream.iter.next();
      return next.done
        ? '{"value":null,"done":true}'
        : JSON.stringify({ value: convexToJson(next.value.doc), done: false });
    }
    if (op === "1.0/get") {
      const tx = this.requireTx(inv, op);
      const id = jsonToConvex(args.id) as string;
      const table = args.table as string | undefined;
      const raw = tx.getRaw(table, id, Boolean(args.isSystem));
      return raw ?? "null";
    }
    if (op === "1.0/queryPage") {
      const tx = this.requireTx(inv, op);
      const { plan } = planFromSerialized(this.store, args.query as unknown as SerializedQuery);
      if (!plan.hasFilter) {
        const res = tx.pageRaw(plan, {
          numItems: args.pageSize as number,
          cursor: (args.cursor as string | null) ?? null,
        });
        return `{"page":[${res.pageRaw.join(",")}],"isDone":${res.isDone},"continueCursor":${JSON.stringify(res.continueCursor)},"splitCursor":null,"pageStatus":null}`;
      }
    }
    return JSON.stringify(await this.asyncSyscall(inv, op, args));
  }

  /** Asynchronous syscalls. */
  async asyncSyscall(
    inv: Invocation,
    op: string,
    args: Record<string, JSONValue>,
  ): Promise<JSONValue> {
    switch (op) {
      // -- database --
      case "1.0/get": {
        const tx = this.requireTx(inv, op);
        const id = jsonToConvex(args.id) as string;
        const table = args.table as string | undefined;
        const doc = await (table ? tx.get(table, id) : tx.get(id));
        if (doc && !args.isSystem && this.tableOfId(id, tx)?.startsWith("_")) return null;
        return doc === null ? null : convexToJson(doc);
      }
      case "1.0/insert": {
        const tx = this.requireMutation(inv, op);
        const id = tx.insertOwned(args.table as string, jsonToConvex(args.value) as never);
        return { _id: id };
      }
      case "1.0/shallowMerge": {
        const tx = this.requireMutation(inv, op);
        const value = patchFromJson(args.value as Record<string, JSONValue>);
        tx.patchOwned(args.table as string | undefined, args.id as string, value);
        return {};
      }
      case "1.0/replace": {
        const tx = this.requireMutation(inv, op);
        const value = jsonToConvex(args.value) as never;
        tx.replaceOwned(args.table as string | undefined, args.id as string, value);
        return {};
      }
      case "1.0/remove": {
        const tx = this.requireMutation(inv, op);
        if (args.table) await tx.delete(args.table, args.id);
        else await tx.delete(args.id);
        return {};
      }
      case "1.0/queryStreamNext": {
        const stream = inv.streams.get(args.queryId as string);
        if (!stream) throw new Error("query stream is closed");
        if (stream.raw) {
          const next = stream.iter.next();
          return next.done
            ? { value: null, done: true }
            : { value: JSON.parse(next.value.rawJson) as JSONValue, done: false };
        }
        const next = stream.iter.next();
        return next.done
          ? { value: null, done: true }
          : { value: convexToJson(next.value.doc), done: false };
      }
      case "1.0/queryPage": {
        const tx = this.requireTx(inv, op);
        const { plan } = planFromSerialized(this.store, args.query as unknown as SerializedQuery);
        const res = tx.page(plan, {
          numItems: args.pageSize as number,
          cursor: (args.cursor as string | null) ?? null,
        });
        return {
          page: res.page.map((d) => convexToJson(d as Value)),
          isDone: res.isDone,
          continueCursor: res.continueCursor,
          splitCursor: null,
          pageStatus: null,
        };
      }
      case "1.0/count": {
        const tx = this.requireTx(inv, op);
        return tx.count(args.table as string);
      }

      // -- auth and metadata --
      case "1.0/getUserIdentity":
        return inv.identity;
      case "1.0/getRequestMetadata":
        return {
          ip: null,
          userAgent: null,
          requestId: inv.requestId,
          scheduledFunctionId: inv.scheduledFunctionId,
          authToken: null,
        };
      case "1.0/getFunctionMetadata":
        return { name: inv.udfPath, componentPath: "" };
      case "1.0/getDeploymentMetadata":
        return { name: "cloudflare", region: null, url: this.options.siteUrl ?? null };
      case "1.0/getTransactionMetrics":
        return {
          bytesRead: { used: 0, remaining: 1 << 30 },
          bytesWritten: { used: 0, remaining: 1 << 30 },
          databaseQueries: { used: 0, remaining: 1 << 20 },
          documentsRead: { used: 0, remaining: 1 << 20 },
          documentsWritten: { used: 0, remaining: 1 << 20 },
          functionsScheduled: { used: 0, remaining: 1 << 20 },
          scheduledFunctionArgsBytes: { used: 0, remaining: 1 << 30 },
        };
      case "1.0/auditLog":
        return {};

      // -- nested calls --
      case "1.0/runUdf": {
        const udfPath = this.udfPathOf(args);
        const udfArgs = jsonToConvex(args.args);
        const udfType = args.udfType as string;
        const kind: Kind = udfType === "mutation" ? "mutation" : "query";
        return convexToJson(await this.nested(inv, kind, udfPath, udfArgs));
      }
      case "1.0/actions/query":
      case "1.0/actions/mutation":
      case "1.0/actions/action": {
        if (inv.kind !== "action") throw new Error(`${op} is only available in actions`);
        const kind = op.slice("1.0/actions/".length) as Kind;
        const udfPath = this.udfPathOf(args);
        const udfArgs = jsonToConvex(args.args);
        const { fn, path, kind: calleeKind } = this.resolve(udfPath);
        if (calleeKind !== kind) throw new Error(`"${udfPath}" is a ${calleeKind}, not a ${kind}`);
        try {
          const result =
            kind === "action"
              ? await this.invokeAction(fn, path, udfArgs, inv.identity, null)
              : await this.serialized(() =>
                  this.transaction(kind, fn, path, udfArgs, inv.identity, null),
                );
          return convexToJson(result);
        } catch (err) {
          throw rethrowable(err);
        }
      }

      // -- scheduler --
      case "1.0/schedule":
        return this.scheduler.schedule(this.requireMutation(inv, op), this.udfPathOf(args), args);
      case "1.0/actions/schedule":
        return this.serialized(async () => {
          const tx = this.store.begin();
          const id = this.scheduler.schedule(tx, this.udfPathOf(args), args);
          tx.commit();
          this.scheduler.maybeArmAlarm(tx.writes);
          return id;
        });
      case "1.0/cancel_job":
        this.scheduler.cancel(this.requireMutation(inv, op), args.id);
        return {};
      case "1.0/actions/cancel_job":
        await this.serialized(async () => {
          const tx = this.store.begin();
          this.scheduler.cancel(tx, args.id);
          tx.commit();
          this.scheduler.maybeArmAlarm(tx.writes);
        });
        return {};

      // -- files --
      case "1.0/storageGenerateUploadUrl":
        return this.files.uploadUrl(inv.tx);
      case "1.0/storageStore":
        return this.files.store(
          inv.tx,
          Uint8Array.from(atob(args.blob as string), (c) => c.charCodeAt(0)),
          (args.contentType as string | undefined) || undefined,
        );
      case "1.0/storageGet":
        return this.files.getJson(inv.tx, args.storageId as string);
      case "1.0/storageGetUrl":
        return this.files.url(inv.tx, args.storageId as string);
      case "1.0/storageGetMetadata":
        return this.files.metadata(inv.tx, args.storageId as string);
      case "1.0/storageDelete":
        await this.files.delete(inv.tx, args.storageId as string);
        return {};
      default:
        throw new Error(`Convex syscall ${op} is not supported on the Cloudflare platform`);
    }
  }

  /** Syscalls whose arguments are JavaScript objects, not JSON. */
  async jsSyscall(inv: Invocation, op: string, args: Record<string, unknown>): Promise<unknown> {
    switch (op) {
      case "storage/storeBlob": {
        const blob = args.blob as Blob;
        const bytes = new Uint8Array(await blob.arrayBuffer());
        return this.files.store(inv.tx, bytes, blob.type || undefined);
      }
      case "storage/getBlob": {
        const file = await this.files.bytes(inv.tx, args.storageId as string);
        return file
          ? new Blob([file.bytes.slice().buffer], { type: file.contentType ?? "" })
          : null;
      }
      default:
        throw new Error(`Convex jsSyscall ${op} is not supported on the Cloudflare platform`);
    }
  }

  private udfPathOf(args: Record<string, JSONValue>): string {
    if (typeof args.name === "string") return args.name;
    if (typeof args.functionHandle === "string") {
      throw new Error("Function handles are not supported on the Cloudflare platform");
    }
    throw new Error(
      "Function references into components are not supported on the Cloudflare platform",
    );
  }

  private async nested(inv: Invocation, kind: Kind, udfPath: string, args: Value): Promise<Value> {
    try {
      if (inv.tx) return await this.nestedInTransaction(inv, kind, udfPath, args);
      const { fn, path } = this.resolve(udfPath);
      return await this.serialized(() =>
        this.transaction(kind, fn, path, args, inv.identity, null),
      );
    } catch (err) {
      throw rethrowable(err);
    }
  }

  // ---- scheduler ----------------------------------------------------------------------------

  /** When the earliest pending scheduled function is due, or null if none is pending. */
  nextScheduledTime(): number | null {
    return this.scheduler.nextScheduledTime();
  }

  /** Arms the alarm for whatever is due next. A host calls this once when it starts. */
  start(): void {
    this.scheduler.armAlarm(true);
  }

  /**
   * Runs every scheduled function and cron due at `now`, then re-arms the alarm. A Durable
   * Object calls this from `alarm()`. Mutations run exactly once: the state change commits in
   * the mutation's own transaction. Actions run at most once: they are marked in progress first.
   */
  runDue(opts: { ignoreTime?: boolean; crons?: boolean } = {}): Promise<number> {
    return this.scheduler.runDue(opts);
  }
}

// Convex encodes a patch's `undefined` fields as { $undefined: null } so they can travel as JSON.
function patchFromJson(value: Record<string, JSONValue>): Record<string, Value | undefined> {
  const out: Record<string, Value | undefined> = {};
  for (const k in value) {
    const v = value[k];
    const isUndefined =
      typeof v === "object" && v !== null && !Array.isArray(v) && "$undefined" in v;
    out[k] = isUndefined ? undefined : jsonToConvex(v);
  }
  return out;
}
