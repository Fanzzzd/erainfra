// Shared schema, index-key, and store-backend definitions used by both Store and Transaction.

import type { GenericValidator, Value } from "convex/values";

import { fieldValue, type Doc } from "./expressions.ts";
import { encodeKey } from "./keys.ts";

export type TableInfo = {
  /** Index name to the indexed fields, without the implicit trailing _creationTime. */
  indexes: Record<string, readonly string[]>;
  /** The table's document validator, or undefined to accept any document. */
  validator?: GenericValidator;
};

export type SchemaInfo = { tables: Record<string, TableInfo>; validate: boolean };

export const SYSTEM_INDEXES: Record<string, readonly string[]> = {
  by_creation_time: ["_creationTime"],
  by_id: ["_id"],
};

export const ALWAYS_TRUE = (_doc: Doc): boolean => true;

export type Write = { table: string; doc: Doc | null };
export type Row = { key: string; doc: Doc };
export type RawRow = { key: string; rawJson: string };

/** Minimal Store interface used by Transaction, avoiding a module cycle. */
export interface StoreBackend {
  readonly schema: SchemaInfo;
  indexesOf(table: string): Record<string, readonly string[]>;
  currentCommitSeq(): number;
  nextCreationTime(): number;
  readDocRaw(id: string): { table: string; rawJson: string } | null;
  readDoc(id: string): { table: string; doc: Doc } | null;
  tableOfId(id: string): string | null;
  count(table: string): number;
  scan(
    table: string,
    index: string,
    lo: string,
    hi: string,
    desc: boolean,
    limit?: number,
  ): Generator<Row>;
  scanRaw(
    table: string,
    index: string,
    lo: string,
    hi: string,
    desc: boolean,
    limit?: number,
    includeId?: boolean,
  ): Generator<{ key: string; id?: string; rawJson: string }>;
  apply(
    writes: Map<string, Write>,
    baseDocs?: ReadonlyMap<string, { table: string; doc: Doc } | null>,
    startSeq?: number,
  ): void;
}

/**
 * The fields a range may name on an index: its own, then the implicit _creationTime every user
 * index ends with (the key layout in indexKey already sorts by it).
 */
export function rangeFields(index: string, fields: readonly string[]): readonly string[] {
  return index in SYSTEM_INDEXES ? fields : [...fields, "_creationTime"];
}

export function indexKey(doc: Doc, fields: readonly string[]): string {
  const tuple: (Value | undefined)[] = [];
  for (let i = 0; i < fields.length; i++) tuple.push(fieldValue(doc, fields[i]));
  tuple.push(doc._creationTime, doc._id);
  return encodeKey(tuple);
}
