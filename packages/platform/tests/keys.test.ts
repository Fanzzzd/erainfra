import { compareValues, type Value } from "convex/values";
import { describe, expect, test } from "vitest";

import { encodeKey } from "../src/store/keys.ts";

// A small deterministic generator, so a failure reproduces.
function rng(seed: number) {
  let s = seed >>> 0;
  return () => {
    s = (s * 1664525 + 1013904223) >>> 0;
    return s / 2 ** 32;
  };
}

function randomValue(r: () => number, depth = 0): Value | undefined {
  const pick = Math.floor(r() * (depth > 1 ? 7 : 10));
  const numbers = [0, -0, 1, -1, 0.5, -0.5, 1e300, -1e300, Infinity, -Infinity, 42, 3.25, 2 ** 53];
  const strings = ["", "a", "a\u0000", "a\u0000b", "ab", "b", "é", "😀", "Z", "\u0000"];
  switch (pick) {
    case 0:
      return undefined;
    case 1:
      return null;
    case 2:
      return [0n, -1n, 1n, 2n ** 62n, -(2n ** 63n), 2n ** 63n - 1n][Math.floor(r() * 6)];
    case 3:
      return numbers[Math.floor(r() * numbers.length)];
    case 4:
      return r() < 0.5;
    case 5:
      return strings[Math.floor(r() * strings.length)];
    case 6: {
      const bytes = new Uint8Array(Math.floor(r() * 3)).map(() => Math.floor(r() * 3));
      return bytes.buffer;
    }
    case 7:
    case 8:
      return Array.from({ length: Math.floor(r() * 3) }, () => randomValue(r, depth + 1) ?? null);
    default: {
      const obj: Record<string, Value> = {};
      for (const k of ["a", "b", "c"]) if (r() < 0.5) obj[k] = randomValue(r, depth + 1) ?? null;
      return obj;
    }
  }
}

const sign = (n: number) => (n < 0 ? -1 : n > 0 ? 1 : 0);

// Thousands of random cases each. On a shared CI runner, under turbo's parallel tests, one took
// 7 s against vitest's 5 s default (run for #307).
describe("encodeKey", { timeout: 30_000 }, () => {
  test("orders single values exactly like compareValues", () => {
    const r = rng(1);
    for (let i = 0; i < 20_000; i++) {
      const a = randomValue(r);
      const b = randomValue(r);
      const ka = encodeKey([a]);
      const kb = encodeKey([b]);
      const keyOrder = ka < kb ? -1 : ka > kb ? 1 : 0;
      expect({ a, b, order: keyOrder }).toEqual({ a, b, order: sign(compareValues(a, b)) });
    }
  });

  test("orders tuples field by field", () => {
    const r = rng(2);
    for (let i = 0; i < 5_000; i++) {
      const a = [randomValue(r), randomValue(r)];
      const b = [randomValue(r), randomValue(r)];
      const expected = sign(compareValues(a[0], b[0])) || sign(compareValues(a[1], b[1]));
      const ka = encodeKey(a);
      const kb = encodeKey(b);
      expect(ka < kb ? -1 : ka > kb ? 1 : 0).toBe(expected);
    }
  });

  test("is hex only, so a prefix plus g bounds every key with that prefix", () => {
    expect(encodeKey(["x", 1, null, undefined, [1n], { a: true }])).toMatch(/^[0-9a-f]+$/);
  });

  test("handles UTF-8, NUL escapes, -0/+0, bigint bounds, and scratch buffer growth", () => {
    // -0 must sort strictly before +0, matching compareValues(-0, 0) < 0.
    expect(encodeKey([-0]) < encodeKey([0])).toBe(true);
    // Embedded NUL escapes preserve prefix order ("a" < "a\0" < "a\0b").
    expect(encodeKey(["a"]) < encodeKey(["a\u0000"])).toBe(true);
    expect(encodeKey(["a\u0000"]) < encodeKey(["a\u0000b"])).toBe(true);
    // Mixed ASCII + multi-byte UTF-8 and embedded NUL after non-ASCII.
    expect(encodeKey(["ascii-é-\u0000-😀"])).toMatch(/^[0-9a-f]+$/);
    expect(encodeKey(["ascii-é"]) < encodeKey(["ascii-é\u0000"])).toBe(true);
    // Bigint extremes.
    const minI64 = -(2n ** 63n);
    const maxI64 = 2n ** 63n - 1n;
    expect(encodeKey([minI64]) < encodeKey([0n])).toBe(true);
    expect(encodeKey([0n]) < encodeKey([maxI64])).toBe(true);
    // Exceed initial 4096-byte scratch buffer and verify subsequent small keys reset cleanly.
    const huge = "x".repeat(10_000);
    const hugeKey = encodeKey([huge, "tail"]);
    expect(hugeKey).toMatch(/^[0-9a-f]+$/);
    expect(hugeKey.length).toBeGreaterThan(20_000);
    expect(encodeKey(["small"])).toBe("06736d616c6c0000");
  });
});
