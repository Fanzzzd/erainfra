// A Convex-compatible document store on SQLite, for running the control plane in a Durable
// Object. It implements the `ctx.db` surface the backend uses (get, insert, patch, replace,
// delete, normalizeId, query with withIndex, filter, order, first, unique, take, collect and
// paginate) with Convex's ordering and read-your-writes inside a mutation.
//
// Storage is schema-agnostic: every document is one row of `_docs`, and every index entry is one
// row of `_index` keyed by an order-preserving key (keys.ts). Changing the schema needs no DDL;
// an added or changed index is rebuilt when the store opens.
//
// A Transaction buffers its writes and applies them in one `transactionSync` at commit, so a
// mutation that throws leaves nothing behind, as in Convex.

import { convexToJson, jsonToConvex, type GenericValidator, type Value } from "convex/values";

import { fieldValue, type Doc } from "./expressions.ts";
import type { CommitChange, MutableCommitChange } from "./invalidation.ts";
import type { Sql, SqlValue } from "./sql.ts";
import { Transaction } from "./transaction.ts";
import {
  indexKey,
  SYSTEM_INDEXES,
  type Row,
  type SchemaInfo,
  type StoreBackend,
  type TableInfo,
  type Write,
} from "./types.ts";

export {
  cloneCommitChange,
  createReadSet,
  EMPTY_COMMIT_CHANGE,
  mergeCommitChange,
  readSetOverlaps,
  SubscriptionIndex,
  type CommitChange,
  type MutableCommitChange,
  type ReadRange,
  type ReadSet,
  type SubscriptionIndexStats,
} from "./invalidation.ts";
export {
  Query,
  Transaction,
  type PaginationOptions,
  type PaginationResult,
  type ScanPlan,
} from "./transaction.ts";
export {
  ALWAYS_TRUE,
  indexKey,
  rangeFields,
  SYSTEM_INDEXES,
  type RawRow,
  type Row,
  type SchemaInfo,
  type TableInfo,
  type Write,
} from "./types.ts";

const SYSTEM_INDEX_ENTRIES: readonly (readonly [string, readonly string[]])[] =
  Object.entries(SYSTEM_INDEXES);

const ID_TABLE_CACHE_LIMIT = 50_000;

/** Reads table, index and validator definitions from the result of Convex's `defineSchema`. */
export function schemaInfo(schema: {
  tables: Record<string, unknown>;
  schemaValidation?: boolean;
}): SchemaInfo {
  const tables: Record<string, TableInfo> = {};
  for (const [name, definition] of Object.entries(schema.tables)) {
    const def = definition as {
      " indexes"(): { indexDescriptor: string; fields: string[] }[];
      validator: GenericValidator;
    };
    const indexes: Record<string, readonly string[]> = {};
    for (const index of def[" indexes"]()) indexes[index.indexDescriptor] = index.fields;
    tables[name] = { indexes, validator: def.validator };
  }
  return { tables, validate: schema.schemaValidation !== false };
}

const serialize = (doc: Doc): string => JSON.stringify(convexToJson(doc));
const deserialize = (text: string): Doc => jsonToConvex(JSON.parse(text)) as Doc;

function samePrimitive(a: Value | undefined, b: Value | undefined): boolean {
  return (typeof a !== "object" || a === null) && Object.is(a, b);
}

export class Store implements StoreBackend {
  private lastCreationTime = 0;
  private commitSeq = 0;
  private readonly indexesByTable = new Map<string, Record<string, readonly string[]>>();
  private readonly indexEntriesByTable = new Map<
    string,
    readonly (readonly [string, readonly string[]])[]
  >();
  private readonly idTableCache = new Map<string, string>();

  constructor(
    readonly sql: Sql,
    readonly schema: SchemaInfo,
  ) {
    for (const [table, info] of Object.entries(schema.tables)) {
      const merged: Record<string, readonly string[]> = { ...SYSTEM_INDEXES, ...info.indexes };
      this.indexesByTable.set(table, merged);
      this.indexEntriesByTable.set(table, Object.entries(merged));
    }
    this.migrate();
  }

  private exec(query: string, ...bindings: SqlValue[]): Record<string, SqlValue>[] {
    return [...this.sql.exec(query, ...bindings)];
  }

  indexesOf(table: string): Record<string, readonly string[]> {
    return this.indexesByTable.get(table) ?? SYSTEM_INDEXES;
  }

  indexEntriesOf(table: string): readonly (readonly [string, readonly string[]])[] {
    return this.indexEntriesByTable.get(table) ?? SYSTEM_INDEX_ENTRIES;
  }

  currentCommitSeq(): number {
    return this.commitSeq;
  }

  private cacheIdTable(id: string, table: string): void {
    if (this.idTableCache.size >= ID_TABLE_CACHE_LIMIT) this.idTableCache.clear();
    this.idTableCache.set(id, table);
  }

  private migrate(): void {
    this.sql.transactionSync(() => {
      this.exec(
        "CREATE TABLE IF NOT EXISTS _docs (id TEXT PRIMARY KEY, tbl TEXT NOT NULL, ct REAL NOT NULL, doc TEXT NOT NULL)",
      );
      this.exec("CREATE INDEX IF NOT EXISTS _docs_by_table ON _docs (tbl)");
      this.exec(
        "CREATE TABLE IF NOT EXISTS _index (tbl TEXT NOT NULL, idx TEXT NOT NULL, key TEXT NOT NULL, id TEXT NOT NULL, PRIMARY KEY (tbl, idx, key)) WITHOUT ROWID",
      );
      // Every ID ever issued and its table. A Convex ID encodes its table, so an ID stays valid
      // for `v.id(table)` and `normalizeId` after its document is deleted; this keeps that true.
      this.exec(
        "CREATE TABLE IF NOT EXISTS _ids (id TEXT PRIMARY KEY, tbl TEXT NOT NULL) WITHOUT ROWID",
      );
      this.exec("INSERT OR IGNORE INTO _ids (id, tbl) SELECT id, tbl FROM _docs");
      this.exec(
        "CREATE TABLE IF NOT EXISTS _index_meta (tbl TEXT NOT NULL, idx TEXT NOT NULL, fields TEXT NOT NULL, PRIMARY KEY (tbl, idx)) WITHOUT ROWID",
      );
      const existing = new Map<string, string>();
      for (const row of this.exec("SELECT tbl, idx, fields FROM _index_meta")) {
        existing.set(`${row.tbl as string}\u0000${row.idx as string}`, row.fields as string);
      }
      const wanted = new Map<string, { table: string; index: string; fields: readonly string[] }>();
      const tables = new Set([
        ...Object.keys(this.schema.tables),
        ...this.exec("SELECT DISTINCT tbl FROM _docs").map((r) => r.tbl as string),
      ]);
      for (const table of tables) {
        for (const [index, fields] of this.indexEntriesOf(table)) {
          wanted.set(`${table}\u0000${index}`, { table, index, fields });
        }
      }
      for (const [k, fields] of existing) {
        const want = wanted.get(k);
        if (!want || JSON.stringify(want.fields) !== fields) {
          const [table, index] = k.split("\u0000") as [string, string];
          this.exec("DELETE FROM _index WHERE tbl = ? AND idx = ?", table, index);
          this.exec("DELETE FROM _index_meta WHERE tbl = ? AND idx = ?", table, index);
          existing.delete(k);
        }
      }
      for (const [k, { table, index, fields }] of wanted) {
        if (existing.has(k)) continue;
        for (const row of this.exec("SELECT doc FROM _docs WHERE tbl = ?", table)) {
          const doc = deserialize(row.doc as string);
          this.exec(
            "INSERT INTO _index (tbl, idx, key, id) VALUES (?, ?, ?, ?)",
            table,
            index,
            indexKey(doc, fields),
            doc._id as string,
          );
        }
        this.exec(
          "INSERT INTO _index_meta (tbl, idx, fields) VALUES (?, ?, ?)",
          table,
          index,
          JSON.stringify(fields),
        );
      }
      const max = this.exec("SELECT MAX(ct) AS ct FROM _docs")[0]?.ct;
      this.lastCreationTime = typeof max === "number" ? max : 0;
    });
  }

  /** A strictly increasing creation time, in milliseconds since the epoch. */
  nextCreationTime(): number {
    const now = Date.now();
    this.lastCreationTime = now > this.lastCreationTime ? now : this.lastCreationTime + 1 / 1024;
    return this.lastCreationTime;
  }

  readDocRaw(id: string): { table: string; rawJson: string } | null {
    const row = this.exec("SELECT tbl, doc FROM _docs WHERE id = ?", id)[0];
    if (!row) return null;
    const table = row.tbl as string;
    this.cacheIdTable(id, table);
    return { table, rawJson: row.doc as string };
  }

  readDoc(id: string): { table: string; doc: Doc } | null {
    const raw = this.readDocRaw(id);
    return raw ? { table: raw.table, doc: deserialize(raw.rawJson) } : null;
  }

  /** The table an ID was issued for, even if its document has since been deleted. */
  tableOfId(id: string): string | null {
    const cached = this.idTableCache.get(id);
    if (cached !== undefined) return cached;
    const row = this.exec("SELECT tbl FROM _ids WHERE id = ?", id)[0];
    if (!row) return null;
    const table = row.tbl as string;
    this.cacheIdTable(id, table);
    return table;
  }

  count(table: string): number {
    const row = this.exec("SELECT COUNT(*) AS n FROM _docs WHERE tbl = ?", table)[0];
    return typeof row?.n === "number" ? row.n : Number(row?.n ?? 0);
  }

  *scan(
    table: string,
    index: string,
    lo: string,
    hi: string,
    desc: boolean,
    limit?: number,
  ): Generator<Row> {
    const rows =
      limit !== undefined
        ? this.sql.exec(
            `SELECT i.key AS key, d.doc AS doc FROM _index i JOIN _docs d ON d.id = i.id
       WHERE i.tbl = ? AND i.idx = ? AND i.key >= ? AND i.key < ? ORDER BY i.key ${desc ? "DESC" : "ASC"} LIMIT ?`,
            table,
            index,
            lo,
            hi,
            limit,
          )
        : this.sql.exec(
            `SELECT i.key AS key, d.doc AS doc FROM _index i JOIN _docs d ON d.id = i.id
       WHERE i.tbl = ? AND i.idx = ? AND i.key >= ? AND i.key < ? ORDER BY i.key ${desc ? "DESC" : "ASC"}`,
            table,
            index,
            lo,
            hi,
          );
    for (const row of rows) yield { key: row.key as string, doc: deserialize(row.doc as string) };
  }

  *scanRaw(
    table: string,
    index: string,
    lo: string,
    hi: string,
    desc: boolean,
    limit?: number,
    includeId = false,
  ): Generator<{ key: string; id?: string; rawJson: string }> {
    const select = includeId
      ? "SELECT i.key AS key, d.doc AS doc, i.id AS id FROM _index i JOIN _docs d ON d.id = i.id"
      : "SELECT i.key AS key, d.doc AS doc FROM _index i JOIN _docs d ON d.id = i.id";
    const order = desc ? "DESC" : "ASC";
    const rows =
      limit !== undefined
        ? this.sql.exec(
            `${select}
       WHERE i.tbl = ? AND i.idx = ? AND i.key >= ? AND i.key < ? ORDER BY i.key ${order} LIMIT ?`,
            table,
            index,
            lo,
            hi,
            limit,
          )
        : this.sql.exec(
            `${select}
       WHERE i.tbl = ? AND i.idx = ? AND i.key >= ? AND i.key < ? ORDER BY i.key ${order}`,
            table,
            index,
            lo,
            hi,
          );
    if (includeId) {
      for (const row of rows) {
        yield { key: row.key as string, id: row.id as string, rawJson: row.doc as string };
      }
    } else {
      for (const row of rows) {
        yield { key: row.key as string, rawJson: row.doc as string };
      }
    }
  }

  private readonly commitListeners = new Set<(change: CommitChange) => void>();

  /** Calls `listener` with the scoped change set each commit wrote. Returns an unsubscribe fn. */
  onCommit(listener: (change: CommitChange) => void): () => void {
    this.commitListeners.add(listener);
    return () => this.commitListeners.delete(listener);
  }

  apply(
    writes: Map<string, Write>,
    baseDocs?: ReadonlyMap<string, { table: string; doc: Doc } | null>,
    startSeq?: number,
  ): void {
    if (writes.size === 0) return;
    const trackChange = this.commitListeners.size > 0;
    const { change, newIds } = this.write(writes, baseDocs, startSeq, trackChange);
    this.commitSeq++;
    for (let i = 0; i < newIds.length; i++) {
      this.cacheIdTable(newIds[i][0], newIds[i][1]);
    }
    if (change && (change.tables.size > 0 || change.ids.size > 0)) {
      for (const listener of this.commitListeners) listener(change);
    }
  }

  private write(
    writes: Map<string, Write>,
    baseDocs: ReadonlyMap<string, { table: string; doc: Doc } | null> | undefined,
    startSeq: number | undefined,
    trackChange: boolean,
  ): { change: MutableCommitChange | null; newIds: [string, string][] } {
    const canReuseBase = baseDocs !== undefined && startSeq === this.commitSeq;
    const change: MutableCommitChange | null = trackChange
      ? { tables: new Set(), ids: new Set(), indexKeys: new Map() }
      : null;
    const newIds: [string, string][] = [];
    const recordKey = (tableIndex: string, key: string) => {
      const list = change!.indexKeys.get(tableIndex);
      if (list) list.push(key);
      else change!.indexKeys.set(tableIndex, [key]);
    };

    this.sql.transactionSync(() => {
      for (const [id, { table, doc }] of writes) {
        const stored = canReuseBase && baseDocs.has(id) ? baseDocs.get(id)! : this.readDoc(id);
        const entries = this.indexEntriesOf(table);

        if (doc === null) {
          if (stored) {
            if (change) {
              change.tables.add(table);
              change.ids.add(id);
            }
            for (let i = 0; i < entries.length; i++) {
              const [index, fields] = entries[i];
              const oldKey = indexKey(stored.doc, fields);
              this.exec(
                "DELETE FROM _index WHERE tbl = ? AND idx = ? AND key = ?",
                table,
                index,
                oldKey,
              );
              if (change) recordKey(`${table}\u0000${index}`, oldKey);
            }
            this.exec("DELETE FROM _docs WHERE id = ?", id);
          } else {
            // Inserted and deleted within the same transaction: keep the ID valid for normalizeId.
            this.exec("INSERT OR IGNORE INTO _ids (id, tbl) VALUES (?, ?)", id, table);
            newIds.push([id, table]);
          }
          continue;
        }

        if (change) {
          change.tables.add(table);
          change.ids.add(id);
        }

        if (!stored) {
          this.exec("INSERT OR IGNORE INTO _ids (id, tbl) VALUES (?, ?)", id, table);
          newIds.push([id, table]);
          this.exec(
            "INSERT INTO _docs (id, tbl, ct, doc) VALUES (?, ?, ?, ?)",
            id,
            table,
            doc._creationTime as number,
            serialize(doc),
          );
          for (let i = 0; i < entries.length; i++) {
            const [index, fields] = entries[i];
            const newKey = indexKey(doc, fields);
            this.exec(
              "INSERT INTO _index (tbl, idx, key, id) VALUES (?, ?, ?, ?)",
              table,
              index,
              newKey,
              id,
            );
            if (change) recordKey(`${table}\u0000${index}`, newKey);
          }
          continue;
        }

        // Updating an existing document: `_ids` already contains `(id, table)`.
        this.exec("UPDATE _docs SET doc = ? WHERE id = ?", serialize(doc), id);
        for (let i = 0; i < entries.length; i++) {
          const [index, fields] = entries[i];
          let unchanged = true;
          for (let j = 0; j < fields.length; j++) {
            const f = fields[j];
            if (!samePrimitive(fieldValue(stored.doc, f), fieldValue(doc, f))) {
              unchanged = false;
              break;
            }
          }
          if (unchanged) {
            if (change) recordKey(`${table}\u0000${index}`, indexKey(doc, fields));
            continue;
          }
          const oldKey = indexKey(stored.doc, fields);
          const newKey = indexKey(doc, fields);
          if (oldKey !== newKey) {
            this.exec(
              "DELETE FROM _index WHERE tbl = ? AND idx = ? AND key = ?",
              table,
              index,
              oldKey,
            );
            this.exec(
              "INSERT INTO _index (tbl, idx, key, id) VALUES (?, ?, ?, ?)",
              table,
              index,
              newKey,
              id,
            );
            if (change) {
              const ti = `${table}\u0000${index}`;
              recordKey(ti, oldKey);
              recordKey(ti, newKey);
            }
          } else if (change) {
            recordKey(`${table}\u0000${index}`, newKey);
          }
        }
      }
    });

    return { change, newIds };
  }

  /** Starts a transaction. Reads see its own writes; nothing is stored until `commit`. */
  begin(): Transaction {
    return new Transaction(this);
  }

  /** Runs `fn` against a fresh transaction and commits it unless `fn` throws. */
  async run<T>(fn: (db: Transaction) => Promise<T> | T): Promise<T> {
    const tx = this.begin();
    const result = await fn(tx);
    tx.commit();
    return result;
  }
}
