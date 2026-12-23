// Order-preserving encoding of Convex values into index keys.
//
// Convex sorts values as undefined < null < int64 < float64 < boolean < string < bytes < array <
// object (convex/values compareValues). Each encoded value is self-delimiting, so concatenating the
// encodings of an index's fields gives a key whose byte order is the tuple order. Keys are stored
// as lowercase hex, so SQLite's default BINARY comparison of TEXT compares them byte by byte.
//
// Because a key is only hex digits, PREFIX + "g" is greater than every key that starts with PREFIX
// and smaller than every key that does not and sorts after it. Range bounds use that.

import type { Value } from "convex/values";

const TAG = {
  undefined: 0x01,
  null: 0x02,
  int64: 0x03,
  float64: 0x04,
  boolean: 0x05,
  string: 0x06,
  bytes: 0x07,
  array: 0x08,
  object: 0x0a,
} as const;

const TERMINATOR = 0x00;
const ESCAPE = 0xff;

const HEX: readonly string[] = Array.from({ length: 256 }, (_, i) =>
  i.toString(16).padStart(2, "0"),
);

// Reusable scratch buffers: encodeKey is synchronous and non-reentrant.
const numBuf = new ArrayBuffer(8);
const numView = new DataView(numBuf);
const numBytes = new Uint8Array(numBuf);

let scratch = new Uint8Array(4096);
let pos = 0;

function ensure(extra: number): void {
  const needed = pos + extra;
  if (needed <= scratch.length) return;
  let nextLen = scratch.length * 2;
  while (nextLen < needed) nextLen *= 2;
  const next = new Uint8Array(nextLen);
  next.set(scratch.subarray(0, pos));
  scratch = next;
}

function writeByte(b: number): void {
  ensure(1);
  scratch[pos++] = b;
}

// A terminated byte string: each 0x00 becomes 0x00 0xFF, and 0x00 0x00 ends it. A shorter
// string therefore sorts before every longer string it is a prefix of.
function writeEscapedBytes(data: Uint8Array): void {
  ensure(data.length * 2 + 2);
  let p = pos;
  const buf = scratch;
  for (let i = 0; i < data.length; i++) {
    const b = data[i];
    if (b === TERMINATOR) {
      buf[p++] = TERMINATOR;
      buf[p++] = ESCAPE;
    } else {
      buf[p++] = b;
    }
  }
  buf[p++] = TERMINATOR;
  buf[p++] = TERMINATOR;
  pos = p;
}

const utf8 = new TextEncoder();

function writeEscapedString(s: string): void {
  const len = s.length;
  // Fast path for ASCII: code units < 0x80 encode as a single identical UTF-8 byte.
  ensure(len * 2 + 2);
  let p = pos;
  const buf = scratch;
  for (let i = 0; i < len; i++) {
    const c = s.charCodeAt(i);
    if (c >= 0x80) {
      // Preceding code units were strictly ASCII, so s.slice(i) starts on a UTF-8 boundary.
      pos = p;
      writeEscapedBytes(utf8.encode(s.slice(i)));
      return;
    }
    if (c === TERMINATOR) {
      buf[p++] = TERMINATOR;
      buf[p++] = ESCAPE;
    } else {
      buf[p++] = c;
    }
  }
  buf[p++] = TERMINATOR;
  buf[p++] = TERMINATOR;
  pos = p;
}

function flushHex(): string {
  const end = pos;
  const buf = scratch;
  let out = "";
  let i = 0;
  const limit = end - 3;
  while (i < limit) {
    out += HEX[buf[i]] + HEX[buf[i + 1]] + HEX[buf[i + 2]] + HEX[buf[i + 3]];
    i += 4;
  }
  while (i < end) {
    out += HEX[buf[i++]];
  }
  return out;
}

function writeValue(v: Value | undefined): void {
  if (v === undefined) {
    writeByte(TAG.undefined);
    return;
  }
  if (v === null) {
    writeByte(TAG.null);
    return;
  }
  if (typeof v === "string") {
    writeByte(TAG.string);
    writeEscapedString(v);
    return;
  }
  if (typeof v === "number") {
    numView.setFloat64(0, v, false);
    // IEEE 754 bits sort like the number once negatives are inverted and positives get the
    // sign bit set. -0 lands just below +0, as compareValues orders them.
    ensure(9);
    const buf = scratch;
    let p = pos;
    buf[p++] = TAG.float64;
    if ((numBytes[0] & 0x80) !== 0) {
      for (let i = 0; i < 8; i++) buf[p++] = ~numBytes[i] & 0xff;
    } else {
      buf[p++] = numBytes[0] | 0x80;
      for (let i = 1; i < 8; i++) buf[p++] = numBytes[i];
    }
    pos = p;
    return;
  }
  if (typeof v === "boolean") {
    ensure(2);
    scratch[pos++] = TAG.boolean;
    scratch[pos++] = v ? 1 : 0;
    return;
  }
  if (typeof v === "bigint") {
    // Two's complement int64 with the sign bit flipped sorts like the number.
    numView.setBigUint64(0, BigInt.asUintN(64, v) ^ 0x8000000000000000n, false);
    ensure(9);
    const buf = scratch;
    let p = pos;
    buf[p++] = TAG.int64;
    for (let i = 0; i < 8; i++) buf[p++] = numBytes[i];
    pos = p;
    return;
  }
  if (v instanceof ArrayBuffer) {
    writeByte(TAG.bytes);
    writeEscapedBytes(new Uint8Array(v));
    return;
  }
  if (Array.isArray(v)) {
    writeByte(TAG.array);
    for (let i = 0; i < v.length; i++) writeValue(v[i]);
    writeByte(TERMINATOR);
    return;
  }
  // compareValues compares objects as their key-sorted [key, value] pairs.
  writeByte(TAG.object);
  const keys = Object.keys(v);
  if (keys.length > 1) keys.sort();
  const obj = v as Record<string, Value>;
  for (let i = 0; i < keys.length; i++) {
    const key = keys[i];
    writeByte(TAG.array);
    writeValue(key);
    writeValue(obj[key]);
    writeByte(TERMINATOR);
  }
  writeByte(TERMINATOR);
}

/** The hex key of a tuple of values, in Convex order. */
export function encodeKey(values: readonly (Value | undefined)[]): string {
  pos = 0;
  for (let i = 0; i < values.length; i++) writeValue(values[i]);
  return flushHex();
}

/** A string greater than every key that starts with `prefix`, and no other key. */
export function prefixEnd(prefix: string): string {
  return `${prefix}g`;
}

/** The key range of every index entry whose leading fields equal `values`. */
export function prefixRange(values: readonly (Value | undefined)[]): { lo: string; hi: string } {
  const prefix = encodeKey(values);
  return { lo: prefix, hi: prefixEnd(prefix) };
}

// Skips one self-delimiting encoded value starting at `start` in lowercase hex `key`.
// Returns the end offset, or -1 if `key` does not hold a complete encoded value at `start`.
function skipEncodedValue(key: string, start: number): number {
  const len = key.length;
  if (start + 2 > len) return -1;
  // Every tag byte in TAG starts with the hex digit '0' (0x30).
  if (key.charCodeAt(start) !== 0x30) return -1;
  switch (key.charCodeAt(start + 1)) {
    case 0x31: // 01: undefined
    case 0x32: // 02: null
      return start + 2;
    case 0x33: // 03: int64
    case 0x34: // 04: float64
      return start + 18 <= len ? start + 18 : -1;
    case 0x35: // 05: boolean
      return start + 4 <= len ? start + 4 : -1;
    case 0x36: // 06: string
    case 0x37: // 07: bytes
      for (let p = start + 2; p + 2 <= len;) {
        if (key.charCodeAt(p) === 0x30 && key.charCodeAt(p + 1) === 0x30) {
          if (p + 4 > len) return -1;
          const n0 = key.charCodeAt(p + 2);
          const n1 = key.charCodeAt(p + 3);
          if (n0 === 0x30 && n1 === 0x30) return p + 4; // 00 00 terminator
          if (n0 === 0x66 && n1 === 0x66) {
            p += 4; // 00 ff escape
            continue;
          }
          return -1;
        }
        p += 2;
      }
      return -1;
    case 0x38: // 08: array
    case 0x61: // 0a: object (entries encoded as arrays, terminated by 00)
      for (let p = start + 2; p + 2 <= len;) {
        if (key.charCodeAt(p) === 0x30 && key.charCodeAt(p + 1) === 0x30) return p + 2;
        p = skipEncodedValue(key, p);
        if (p < 0) return -1;
      }
      return -1;
    default:
      return -1;
  }
}

/**
 * Number of concatenated self-delimiting encoded fields that make up `key` exactly, or `0` if
 * `key` is empty or does not end cleanly on an encoded-field boundary.
 */
export function encodedFieldDepth(key: string): number {
  if (key.length === 0) return 0;
  let offset = 0;
  let depth = 0;
  while (offset < key.length) {
    const next = skipEncodedValue(key, offset);
    if (next < 0) return 0;
    offset = next;
    depth++;
  }
  return depth;
}

/**
 * Longest concatenation of complete encoded fields shared as a prefix by both `lo` and `hi`.
 * Every key `k` with `lo <= k < hi` is guaranteed to start with this prefix.
 */
export function commonEncodedFieldPrefix(
  lo: string,
  hi: string,
): { prefix: string; depth: number } {
  let offset = 0;
  let depth = 0;
  const minLen = lo.length < hi.length ? lo.length : hi.length;
  while (offset < minLen) {
    const next = skipEncodedValue(lo, offset);
    if (next < 0 || next > minLen) break;
    let same = true;
    for (let i = offset; i < next; i++) {
      if (lo.charCodeAt(i) !== hi.charCodeAt(i)) {
        same = false;
        break;
      }
    }
    if (!same) break;
    offset = next;
    depth++;
  }
  return { prefix: offset === 0 ? "" : lo.slice(0, offset), depth };
}

/**
 * Writes the end offsets of up to `maxDepth` leading encoded fields of `key` into `out` and
 * returns how many complete fields were found.
 */
export function encodedFieldEndOffsets(key: string, maxDepth: number, out: number[]): number {
  let offset = 0;
  let count = 0;
  while (count < maxDepth && offset < key.length) {
    const next = skipEncodedValue(key, offset);
    if (next < 0) break;
    offset = next;
    out[count++] = offset;
  }
  return count;
}
