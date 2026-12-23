// Transactions and query execution over Store, with read-your-writes, SQL LIMIT pushdown,
// raw-JSON fast paths for unfiltered scans, and scoped read-set tracking.

import { convexToJson, jsonToConvex } from "convex/values";

import {
  evaluate,
  filterBuilder,
  IndexRangeBuilder,
  type Doc,
  type Expression,
} from "./expressions.ts";
import { createReadSet, type ReadSet } from "./invalidation.ts";
import {
  ALWAYS_TRUE,
  indexKey,
  rangeFields,
  SYSTEM_INDEXES,
  type RawRow,
  type Row,
  type StoreBackend,
  type Write,
} from "./types.ts";
import { validateDocument } from "./validate.ts";

const BASE32 = "abcdefghijklmnopqrstuvwxyz234567";

function newId(): string {
  const bytes = new Uint8Array(20);
  crypto.getRandomValues(bytes);
  let out = "";
  for (let i = 0; i < bytes.length; i++) out += BASE32[bytes[i] & 31];
  return out;
}

const serialize = (doc: Doc): string => JSON.stringify(convexToJson(doc));
const deserialize = (text: string): Doc => jsonToConvex(JSON.parse(text)) as Doc;
const clone = <T>(v: T): T => structuredClone(v);

export class Transaction {
  readonly writes = new Map<string, Write>();
  /** The scoped reads (IDs and index ranges) this transaction performed, for live queries. */
  readonly readSet: ReadSet = createReadSet();
  private readonly rangeDedupe = new Set<string>();
  private readonly baseDocs = new Map<string, { table: string; doc: Doc } | null>();
  private readonly baseRawDocs = new Map<string, { table: string; rawJson: string } | null>();
  private readonly startSeq: number;
  private committed = false;

  constructor(private readonly store: StoreBackend) {
    this.startSeq = store.currentCommitSeq();
  }

  /** Records a point-ID read (e.g. from storage metadata) for live-query invalidation. */
  recordIdRead(id: string): void {
    this.readSet.ids.add(id);
    const table = this.tableOf(id);
    if (table) this.readSet.tables.add(table);
  }

  private recordRangeRead(table: string, index: string, lo: string, hi: string): void {
    const tableIndex = `${table}\u0000${index}`;
    const key = `${tableIndex}\u0000${lo}\u0000${hi}`;
    if (this.rangeDedupe.has(key)) return;
    this.rangeDedupe.add(key);
    this.readSet.tables.add(table);
    this.readSet.ranges.push({ table, index, tableIndex, lo, hi });
  }

  private lookup(id: string): { table: string; doc: Doc | null } | null {
    this.recordIdRead(id);
    const written = this.writes.get(id);
    if (written) return written;
    if (this.baseDocs.has(id)) return this.baseDocs.get(id)!;
    if (this.baseRawDocs.has(id)) {
      const raw = this.baseRawDocs.get(id)!;
      const decoded = raw ? { table: raw.table, doc: deserialize(raw.rawJson) } : null;
      this.baseDocs.set(id, decoded);
      return decoded;
    }
    const found = this.store.readDoc(id);
    this.baseDocs.set(id, found);
    return found;
  }

  private tableOf = (id: string): string | null =>
    this.writes.get(id)?.table ?? this.store.tableOfId(id);

  private validate(table: string, doc: Doc): void {
    const info = this.store.schema.tables[table];
    if (!info) {
      if (this.store.schema.validate) throw new Error(`Table "${table}" is not in the schema`);
      return;
    }
    if (this.store.schema.validate && info.validator) {
      validateDocument(table, info.validator, doc, this.tableOf);
    }
  }

  // Convex accepts `get(id)` and, newer, `get(table, id)`; the same holds for patch, replace and
  // delete.
  private resolve(args: unknown[]): { id: string; rest: unknown[]; table?: string } {
    if (args.length >= 2 && typeof args[1] === "string") {
      return { table: args[0] as string, id: args[1], rest: args.slice(2) };
    }
    return { id: args[0] as string, rest: args.slice(1) };
  }

  private existing(id: string, table: string | undefined, op: string): { table: string; doc: Doc } {
    const found = this.lookup(id);
    if (!found || found.doc === null) throw new Error(`${op}: no document with ID "${id}"`);
    if (table && found.table !== table)
      throw new Error(`${op}: ID "${id}" is not in table "${table}"`);
    return { table: found.table, doc: found.doc };
  }

  async get(...args: unknown[]): Promise<Doc | null> {
    const { id, table } = this.resolve(args);
    const found = this.lookup(id);
    if (!found || found.doc === null) return null;
    if (table && found.table !== table) return null;
    return clone(found.doc);
  }

  /** Fast path for `1.0/get`: returns the stored Convex JSON string without deserializing. */
  getRaw(table: string | undefined, id: string, isSystem: boolean): string | null {
    this.recordIdRead(id);
    const written = this.writes.get(id);
    if (written) {
      if (written.doc === null) return null;
      if (table && written.table !== table) return null;
      if (!isSystem && written.table.startsWith("_")) return null;
      return serialize(written.doc);
    }
    let found = this.baseRawDocs.get(id);
    if (found === undefined) {
      found = this.store.readDocRaw(id);
      this.baseRawDocs.set(id, found);
    }
    if (!found) return null;
    if (table && found.table !== table) return null;
    if (!isSystem && found.table.startsWith("_")) return null;
    return found.rawJson;
  }

  async insert(table: string, value: Doc): Promise<string> {
    return this.insertInternal(table, clone(value));
  }

  /** Internal insert for freshly parsed runtime syscall values (skips redundant clone). */
  insertOwned(table: string, value: Doc): string {
    return this.insertInternal(table, value);
  }

  private insertInternal(table: string, value: Doc): string {
    if (table.startsWith("_")) throw new Error(`insert: "${table}" is a system table`);
    if ("_id" in value || "_creationTime" in value) {
      throw new Error("insert: the document must not set _id or _creationTime");
    }
    const id = newId();
    value._id = id;
    value._creationTime = this.store.nextCreationTime();
    const doc = stripUndefined(value);
    this.validate(table, doc);
    this.baseDocs.set(id, null);
    this.writes.set(id, { table, doc });
    return id;
  }

  async patch(...args: unknown[]): Promise<void> {
    const { id, table, rest } = this.resolve(args);
    this.patchInternal(table, id, clone(rest[0] as Doc));
  }

  /** Internal patch for freshly parsed runtime syscall values (skips redundant clone). */
  patchOwned(table: string | undefined, id: string, value: Doc): void {
    this.patchInternal(table, id, value);
  }

  private patchInternal(table: string | undefined, id: string, value: Doc): void {
    const current = this.existing(id, table, "patch");
    for (const field of ["_id", "_creationTime"] as const) {
      if (field in value && value[field] !== undefined && value[field] !== current.doc[field]) {
        throw new Error(`patch: ${field} cannot change`);
      }
    }
    const next: Doc = { ...current.doc };
    for (const k in value) {
      const v = value[k];
      if (v === undefined) delete next[k];
      else next[k] = v;
    }
    this.validate(current.table, next);
    this.writes.set(id, { table: current.table, doc: next });
  }

  async replace(...args: unknown[]): Promise<void> {
    const { id, table, rest } = this.resolve(args);
    this.replaceInternal(table, id, clone(rest[0] as Doc));
  }

  /** Internal replace for freshly parsed runtime syscall values (skips redundant clone). */
  replaceOwned(table: string | undefined, id: string, value: Doc): void {
    this.replaceInternal(table, id, value);
  }

  private replaceInternal(table: string | undefined, id: string, value: Doc): void {
    const current = this.existing(id, table, "replace");
    value._id = current.doc._id;
    value._creationTime = current.doc._creationTime;
    const next = stripUndefined(value);
    this.validate(current.table, next);
    this.writes.set(id, { table: current.table, doc: next });
  }

  async delete(...args: unknown[]): Promise<void> {
    const { id, table } = this.resolve(args);
    const current = this.existing(id, table, "delete");
    this.writes.set(id, { table: current.table, doc: null });
  }

  /** The table an ID belongs to, counting this transaction's inserts. */
  tableOfId(id: string): string | null {
    return this.tableOf(id);
  }

  normalizeId(table: string, id: string): string | null {
    return this.tableOf(id) === table ? id : null;
  }

  query(table: string): Query {
    return new Query(this.store, this, table);
  }

  /** Writes in this transaction to `table`, as [id, doc or null for a delete]. */
  pending(table: string): [string, Doc | null][] {
    const out: [string, Doc | null][] = [];
    for (const [id, w] of this.writes) if (w.table === table) out.push([id, w.doc]);
    return out;
  }

  /** Exact document count in `table`, using `_docs_by_table` when no uncommitted writes exist. */
  count(table: string): number {
    this.recordRangeRead(table, "by_creation_time", "", "g");
    if (this.pending(table).length === 0) return this.store.count(table);
    let n = 0;
    for (const _ of this.scan({
      table,
      index: "by_creation_time",
      lo: "",
      hi: "g",
      desc: false,
      hasFilter: false,
      matches: ALWAYS_TRUE,
    })) {
      n++;
    }
    return n;
  }

  // Index order from SQL merged with this transaction's own writes: stored rows the transaction
  // changed or deleted are skipped, and its new versions are merged in by key. With `after`, only
  // rows past that key in the plan's order.
  *scan(plan: ScanPlan, after?: string, limit?: number): Generator<Row> {
    let { lo, hi } = plan;
    if (after !== undefined) {
      if (plan.desc) hi = after < hi ? after : hi;
      else lo = `${after}0` > lo ? `${after}0` : lo;
    }
    const fields = this.store.indexesOf(plan.table)[plan.index];
    if (!fields) throw new Error(`Index "${plan.table}.${plan.index}" is not defined`);
    this.recordRangeRead(plan.table, plan.index, lo, hi);
    if (limit !== undefined && limit <= 0) return;

    const hasFilter = plan.hasFilter ?? true;
    const pending = this.pending(plan.table);
    if (pending.length === 0) {
      const sqlLimit = !hasFilter ? limit : undefined;
      let yielded = 0;
      for (const row of this.store.scan(plan.table, plan.index, lo, hi, plan.desc, sqlLimit)) {
        if (!hasFilter || plan.matches(row.doc)) {
          yield row;
          if (limit !== undefined && ++yielded >= limit) return;
        }
      }
      return;
    }

    const touched = new Set<string>();
    const overlay: Row[] = [];
    for (let i = 0; i < pending.length; i++) {
      const [id, doc] = pending[i];
      touched.add(id);
      if (!doc) continue;
      const key = indexKey(doc, fields);
      if (key >= lo && key < hi) overlay.push({ key, doc });
    }
    overlay.sort((a, b) => (a.key < b.key ? -1 : a.key > b.key ? 1 : 0) * (plan.desc ? -1 : 1));
    const sqlLimit = !hasFilter && limit !== undefined ? limit + touched.size : undefined;
    let o = 0;
    let yielded = 0;
    for (const row of this.store.scan(plan.table, plan.index, lo, hi, plan.desc, sqlLimit)) {
      if (touched.has(row.doc._id as string)) continue;
      while (o < overlay.length && beforeKey(overlay[o].key, row.key, plan.desc)) {
        const next = overlay[o++];
        if (!hasFilter || plan.matches(next.doc)) {
          yield { key: next.key, doc: clone(next.doc) };
          if (limit !== undefined && ++yielded >= limit) return;
        }
      }
      if (!hasFilter || plan.matches(row.doc)) {
        yield row;
        if (limit !== undefined && ++yielded >= limit) return;
      }
    }
    while (o < overlay.length) {
      const next = overlay[o++];
      if (!hasFilter || plan.matches(next.doc)) {
        yield { key: next.key, doc: clone(next.doc) };
        if (limit !== undefined && ++yielded >= limit) return;
      }
    }
  }

  /**
   * Unfiltered scan that yields raw stored Convex JSON strings without parsing and re-serializing
   * them. Caller must ensure `plan.hasFilter === false`.
   */
  *scanRaw(plan: ScanPlan, after?: string, limit?: number): Generator<RawRow> {
    let { lo, hi } = plan;
    if (after !== undefined) {
      if (plan.desc) hi = after < hi ? after : hi;
      else lo = `${after}0` > lo ? `${after}0` : lo;
    }
    const fields = this.store.indexesOf(plan.table)[plan.index];
    if (!fields) throw new Error(`Index "${plan.table}.${plan.index}" is not defined`);
    this.recordRangeRead(plan.table, plan.index, lo, hi);
    if (limit !== undefined && limit <= 0) return;

    const pending = this.pending(plan.table);
    if (pending.length === 0) {
      for (const row of this.store.scanRaw(
        plan.table,
        plan.index,
        lo,
        hi,
        plan.desc,
        limit,
        false,
      )) {
        yield { key: row.key, rawJson: row.rawJson };
      }
      return;
    }

    const touched = new Set<string>();
    const overlay: Row[] = [];
    for (let i = 0; i < pending.length; i++) {
      const [id, doc] = pending[i];
      touched.add(id);
      if (!doc) continue;
      const key = indexKey(doc, fields);
      if (key >= lo && key < hi) overlay.push({ key, doc });
    }
    overlay.sort((a, b) => (a.key < b.key ? -1 : a.key > b.key ? 1 : 0) * (plan.desc ? -1 : 1));
    const sqlLimit = limit !== undefined ? limit + touched.size : undefined;
    let o = 0;
    let yielded = 0;
    for (const row of this.store.scanRaw(
      plan.table,
      plan.index,
      lo,
      hi,
      plan.desc,
      sqlLimit,
      true,
    )) {
      if (touched.has(row.id as string)) continue;
      while (o < overlay.length && beforeKey(overlay[o].key, row.key, plan.desc)) {
        const next = overlay[o++];
        yield { key: next.key, rawJson: serialize(next.doc) };
        if (limit !== undefined && ++yielded >= limit) return;
      }
      yield { key: row.key, rawJson: row.rawJson };
      if (limit !== undefined && ++yielded >= limit) return;
    }
    while (o < overlay.length) {
      const next = overlay[o++];
      yield { key: next.key, rawJson: serialize(next.doc) };
      if (limit !== undefined && ++yielded >= limit) return;
    }
  }

  // A cursor is "<fingerprint>.<key>". The fingerprint binds it to the query that issued it, so
  // a cursor from another query, or a made-up one, is refused, as Convex refuses it.
  page(plan: ScanPlan, opts: PaginationOptions): PaginationResult {
    const fp = fingerprint(plan);
    const end = `${fp}.${END_CURSOR}`;
    if (opts.cursor === end) return { page: [], isDone: true, continueCursor: end };
    let after: string | undefined;
    if (opts.cursor !== null) {
      const dot = opts.cursor.indexOf(".");
      const key = opts.cursor.slice(dot + 1);
      if (dot < 0 || opts.cursor.slice(0, dot) !== fp || !/^[0-9a-f]+$/.test(key)) {
        throw new Error("InvalidCursor: the cursor was not issued for this query");
      }
      after = key;
    }
    const page: Doc[] = [];
    let last = after;
    let isDone = true;
    for (const row of this.scan(plan, after, opts.numItems + 1)) {
      if (page.length >= opts.numItems) {
        isDone = false;
        break;
      }
      page.push(row.doc);
      last = row.key;
    }
    return { page, isDone, continueCursor: isDone ? end : `${fp}.${last as string}` };
  }

  /** Fast path for unfiltered `1.0/queryPage`: returns raw stored Convex JSON strings. */
  pageRaw(
    plan: ScanPlan,
    opts: PaginationOptions,
  ): { pageRaw: string[]; isDone: boolean; continueCursor: string } {
    const fp = fingerprint(plan);
    const end = `${fp}.${END_CURSOR}`;
    if (opts.cursor === end) return { pageRaw: [], isDone: true, continueCursor: end };
    let after: string | undefined;
    if (opts.cursor !== null) {
      const dot = opts.cursor.indexOf(".");
      const key = opts.cursor.slice(dot + 1);
      if (dot < 0 || opts.cursor.slice(0, dot) !== fp || !/^[0-9a-f]+$/.test(key)) {
        throw new Error("InvalidCursor: the cursor was not issued for this query");
      }
      after = key;
    }
    const pageRaw: string[] = [];
    let last = after;
    let isDone = true;
    for (const row of this.scanRaw(plan, after, opts.numItems + 1)) {
      if (pageRaw.length >= opts.numItems) {
        isDone = false;
        break;
      }
      pageRaw.push(row.rawJson);
      last = row.key;
    }
    return { pageRaw, isDone, continueCursor: isDone ? end : `${fp}.${last as string}` };
  }

  /** Inserts into a system table (`_scheduled_functions`, `_storage`); only the platform does. */
  insertSystem(table: string, value: Doc): string {
    if (!table.startsWith("_")) throw new Error(`insertSystem: "${table}" is not a system table`);
    const id = newId();
    const doc = stripUndefined({
      ...clone(value),
      _id: id,
      _creationTime: this.store.nextCreationTime(),
    });
    this.baseDocs.set(id, null);
    this.writes.set(id, { table, doc });
    return id;
  }

  /** Patches a system-table document without schema validation. */
  patchSystem(id: string, value: Doc): void {
    const current = this.existing(id, undefined, "patchSystem");
    if (!current.table.startsWith("_")) throw new Error("patchSystem: not a system table");
    this.writes.set(id, { table: current.table, doc: { ...current.doc, ...clone(value) } });
  }

  commit(): void {
    if (this.committed) throw new Error("transaction already committed");
    this.committed = true;
    this.store.apply(this.writes, this.baseDocs, this.startSeq);
  }
}

function fingerprint(plan: ScanPlan): string {
  // FNV-1a over the parts that define the query's order and range.
  let h = 0x811c9dc5;
  const s = `${plan.table}\u0000${plan.index}\u0000${plan.lo}\u0000${plan.hi}\u0000${plan.desc}`;
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 0x01000193) >>> 0;
  }
  return h.toString(36);
}

function stripUndefined(doc: Doc): Doc {
  for (const k in doc) if (doc[k] === undefined) delete doc[k];
  return doc;
}

export type PaginationOptions = { numItems: number; cursor: string | null };
export type PaginationResult = { page: Doc[]; isDone: boolean; continueCursor: string };

const END_CURSOR = "_end";

/** A resolved query: one index range, an order and a document predicate. */
export type ScanPlan = {
  table: string;
  index: string;
  lo: string;
  hi: string;
  desc: boolean;
  hasFilter?: boolean;
  matches: (doc: Doc) => boolean;
};

export class Query {
  private index = "by_creation_time";
  private range: IndexRangeBuilder;
  private desc = false;
  private filters: Expression[] = [];

  constructor(
    private readonly store: StoreBackend,
    private readonly tx: Transaction,
    private readonly table: string,
  ) {
    this.range = new IndexRangeBuilder(this.index, SYSTEM_INDEXES.by_creation_time);
  }

  withIndex(name: string, build?: (q: IndexRangeBuilder) => IndexRangeBuilder): this {
    const fields = this.store.indexesOf(this.table)[name];
    if (!fields) throw new Error(`Index "${this.table}.${name}" is not defined`);
    this.index = name;
    this.range = new IndexRangeBuilder(name, rangeFields(name, fields));
    if (build) build(this.range);
    return this;
  }

  fullTableScan(): this {
    return this;
  }

  order(order: "asc" | "desc"): this {
    this.desc = order === "desc";
    return this;
  }

  filter(build: (q: typeof filterBuilder) => Expression): this {
    this.filters.push(build(filterBuilder));
    return this;
  }

  plan(): ScanPlan {
    const filters = this.filters;
    const hasFilter = filters.length > 0;
    return {
      table: this.table,
      index: this.index,
      ...this.range.keyRange(),
      desc: this.desc,
      hasFilter,
      matches: hasFilter ? (doc) => filters.every((f) => evaluate(f, doc) === true) : ALWAYS_TRUE,
    };
  }

  async take(n: number): Promise<Doc[]> {
    const out: Doc[] = [];
    if (n <= 0) return out;
    for (const row of this.tx.scan(this.plan(), undefined, n)) {
      out.push(row.doc);
      if (out.length >= n) break;
    }
    return out;
  }

  async collect(): Promise<Doc[]> {
    const out: Doc[] = [];
    for (const row of this.tx.scan(this.plan())) out.push(row.doc);
    return out;
  }

  async first(): Promise<Doc | null> {
    return (await this.take(1))[0] ?? null;
  }

  async unique(): Promise<Doc | null> {
    const found = await this.take(2);
    if (found.length > 1) throw new Error(`unique() on ${this.table} found more than one document`);
    return found[0] ?? null;
  }

  async paginate(opts: PaginationOptions): Promise<PaginationResult> {
    return this.tx.page(this.plan(), opts);
  }

  async *[Symbol.asyncIterator](): AsyncGenerator<Doc> {
    for (const row of this.tx.scan(this.plan())) yield row.doc;
  }
}

function beforeKey(a: string, b: string, desc: boolean): boolean {
  return desc ? a > b : a < b;
}
