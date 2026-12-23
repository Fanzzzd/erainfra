import { describe, expect, test } from "vitest";

import {
  createReadSet,
  readSetOverlaps,
  SubscriptionIndex,
  type CommitChange,
  type ReadRange,
  type ReadSet,
} from "../src/store/invalidation.ts";
import {
  commonEncodedFieldPrefix,
  encodeKey,
  encodedFieldDepth,
  encodedFieldEndOffsets,
  prefixEnd,
  prefixRange,
} from "../src/store/keys.ts";

function makeRange(table: string, index: string, lo: string, hi: string): ReadRange {
  return { table, index, tableIndex: `${table}\u0000${index}`, lo, hi };
}

function makeReadSet(opts: { ids?: string[]; ranges?: ReadRange[] }): ReadSet {
  const reads = createReadSet();
  for (const id of opts.ids ?? []) reads.ids.add(id);
  for (const r of opts.ranges ?? []) {
    reads.tables.add(r.table);
    reads.ranges.push(r);
  }
  return reads;
}

function makeChange(opts: {
  tables?: string[];
  ids?: string[];
  indexKeys?: Record<string, string[]>;
}): CommitChange {
  const indexKeys = new Map<string, readonly string[]>();
  for (const [k, v] of Object.entries(opts.indexKeys ?? {})) indexKeys.set(k, v);
  return {
    tables: new Set(opts.tables ?? []),
    ids: new Set(opts.ids ?? []),
    indexKeys,
  };
}

describe("encoded key prefix helpers", () => {
  test("parses field boundaries across every Convex value tag", () => {
    const bytes = new Uint8Array([0, 1, 255, 0, 42]).buffer;
    const tuple = [
      undefined,
      null,
      -42n,
      3.14,
      true,
      "hello\u0000world-é",
      bytes,
      [1, "a", null],
      { b: false, a: [2n] },
    ];
    const encoded = encodeKey(tuple);
    expect(encodedFieldDepth(encoded)).toBe(tuple.length);

    const offsets: number[] = [];
    expect(encodedFieldEndOffsets(encoded, tuple.length, offsets)).toBe(tuple.length);
    for (let i = 0; i < tuple.length; i++) {
      expect(encoded.slice(0, offsets[i])).toBe(encodeKey(tuple.slice(0, i + 1)));
    }
  });

  test("rejects empty, truncated, or non-encoded strings", () => {
    expect(encodedFieldDepth("")).toBe(0);
    expect(encodedFieldDepth("zz")).toBe(0);
    expect(encodedFieldDepth("04dead")).toBe(0); // truncated float64
    expect(encodedFieldDepth("066162")).toBe(0); // unterminated string
    expect(encodedFieldDepth("0600aa0000")).toBe(0); // invalid escape 00 aa
  });

  test("extracts the common encoded field prefix of bounded ranges", () => {
    const eqPrefix = encodeKey(["machine-1", "completed"]);
    const lo = prefixEnd(eqPrefix + encodeKey([1_000]));
    const hi = prefixEnd(eqPrefix);
    expect(commonEncodedFieldPrefix(lo, hi)).toEqual({ prefix: eqPrefix, depth: 2 });

    // Unscoped range on first field has no shared leading equality field.
    const unscopedLo = encodeKey([1_000]);
    const unscopedHi = "g";
    expect(commonEncodedFieldPrefix(unscopedLo, unscopedHi)).toEqual({ prefix: "", depth: 0 });
  });
});

describe("SubscriptionIndex", () => {
  test("matches point-get reads in O(1) by document ID", () => {
    const idx = new SubscriptionIndex<string>();
    idx.update("sub-a", makeReadSet({ ids: ["doc-a"] }));
    idx.update("sub-b", makeReadSet({ ids: ["doc-b", "doc-shared"] }));
    idx.update("sub-c", makeReadSet({ ids: ["doc-shared"] }));

    expect(idx.stats()).toEqual({
      entries: 3,
      docIds: 3,
      exactIndexKeys: 0,
      indexRanges: 0,
      tableScans: 0,
      trackedIndexes: 0,
    });

    expect([...idx.match(makeChange({ ids: ["doc-a"] }))]).toEqual(["sub-a"]);
    expect([...idx.match(makeChange({ ids: ["doc-shared"] }))].toSorted()).toEqual([
      "sub-b",
      "sub-c",
    ]);
    expect([...idx.match(makeChange({ ids: ["doc-other"] }))]).toEqual([]);
  });

  test("matches equality-prefix ranges across depths and skips disjoint keys", () => {
    const idx = new SubscriptionIndex<string>();
    const rMachineOnly = prefixRange(["m-1"]);
    const rMachineRunning = prefixRange(["m-1", "running"]);
    const rOtherMachine = prefixRange(["m-2", "running"]);

    idx.update(
      "sub-m1-all",
      makeReadSet({
        ranges: [makeRange("attempts", "by_machine_state", rMachineOnly.lo, rMachineOnly.hi)],
      }),
    );
    idx.update(
      "sub-m1-running",
      makeReadSet({
        ranges: [makeRange("attempts", "by_machine_state", rMachineRunning.lo, rMachineRunning.hi)],
      }),
    );
    idx.update(
      "sub-m2-running",
      makeReadSet({
        ranges: [makeRange("attempts", "by_machine_state", rOtherMachine.lo, rOtherMachine.hi)],
      }),
    );

    expect(idx.stats().exactIndexKeys).toBe(3);
    expect(idx.stats().indexRanges).toBe(0);

    const runningKey = encodeKey(["m-1", "running", 123, "att-1"]);
    const completedKey = encodeKey(["m-1", "completed", 123, "att-1"]);

    expect(
      [
        ...idx.match(
          makeChange({
            tables: ["attempts"],
            indexKeys: { "attempts\u0000by_machine_state": [runningKey] },
          }),
        ),
      ].toSorted(),
    ).toEqual(["sub-m1-all", "sub-m1-running"]);

    expect([
      ...idx.match(
        makeChange({
          tables: ["attempts"],
          indexKeys: { "attempts\u0000by_machine_state": [completedKey] },
        }),
      ),
    ]).toEqual(["sub-m1-all"]);
  });

  test("handles cross-range moves when commits emit both old and new index keys", () => {
    const idx = new SubscriptionIndex<string>();
    const rRunning = prefixRange(["m-1", "running"]);
    const rCompletedPrefix = encodeKey(["m-1", "completed"]);
    const completedLo = prefixEnd(rCompletedPrefix + encodeKey([1_000]));
    const completedHi = prefixEnd(rCompletedPrefix);

    idx.update(
      "sub-running",
      makeReadSet({
        ranges: [makeRange("attempts", "by_machine_state_finishedAt", rRunning.lo, rRunning.hi)],
      }),
    );
    idx.update(
      "sub-completed-recent",
      makeReadSet({
        ranges: [makeRange("attempts", "by_machine_state_finishedAt", completedLo, completedHi)],
      }),
    );
    idx.update(
      "sub-other-worker",
      makeReadSet({
        ranges: [
          makeRange(
            "attempts",
            "by_machine_state_finishedAt",
            prefixEnd(encodeKey(["m-2", "completed", 1_000])),
            prefixEnd(encodeKey(["m-2", "completed"])),
          ),
        ],
      }),
    );

    const oldKey = encodeKey(["m-1", "running", undefined, 100, "att-1"]);
    const newKey = encodeKey(["m-1", "completed", 2_000, 100, "att-1"]);
    const matched = idx.match(
      makeChange({
        tables: ["attempts"],
        indexKeys: { "attempts\u0000by_machine_state_finishedAt": [oldKey, newKey] },
      }),
    );
    expect([...matched].toSorted()).toEqual(["sub-completed-recent", "sub-running"]);
  });

  test("supports multi-index overlap, depth-0 bounded ranges, table scans, and deduplication", () => {
    const idx = new SubscriptionIndex<string>();
    const tokRange = prefixRange(["tok-1"]);
    idx.update(
      "sub-multi",
      makeReadSet({
        ids: ["doc-1"],
        ranges: [
          makeRange("machines", "by_token", tokRange.lo, tokRange.hi),
          makeRange("attempts", "by_creation_time", encodeKey([1_000]), "g"),
          makeRange("profiles", "by_creation_time", "", "g"),
          // Empty range [hi, lo) must be ignored.
          makeRange("attempts", "by_creation_time", encodeKey([2_000]), encodeKey([1_000])),
        ],
      }),
    );

    // Commit hits both docId and by_token on the same subscription -> emitted once.
    const hits = idx.match(
      makeChange({
        tables: ["machines"],
        ids: ["doc-1"],
        indexKeys: { "machines\u0000by_token": [encodeKey(["tok-1", 10, "doc-1"])] },
      }),
    );
    expect([...hits]).toEqual(["sub-multi"]);

    // Depth-0 bounded range on attempts.by_creation_time: before 1_000 misses, >= 1_000 hits.
    expect([
      ...idx.match(
        makeChange({
          tables: ["attempts"],
          indexKeys: { "attempts\u0000by_creation_time": [encodeKey([999, 999, "a-1"])] },
        }),
      ),
    ]).toEqual([]);
    expect([
      ...idx.match(
        makeChange({
          tables: ["attempts"],
          indexKeys: { "attempts\u0000by_creation_time": [encodeKey([1_000, 1_000, "a-2"])] },
        }),
      ),
    ]).toEqual(["sub-multi"]);

    // Table scan matches any write to profiles.
    expect([...idx.match(makeChange({ tables: ["profiles"] }))]).toEqual(["sub-multi"]);
  });

  test("releases all buckets with zero leaks across dynamic updates and deletes", () => {
    const idx = new SubscriptionIndex<string>();

    for (let round = 0; round < 500; round++) {
      const tokRange = prefixRange([`tok-${round}`]);
      const drainPrefix = encodeKey([`m-${round}`, "completed"]);
      idx.update(
        "sub-dynamic",
        makeReadSet({
          ids: [`doc-${round}`],
          ranges: [
            makeRange("machines", "by_token", tokRange.lo, tokRange.hi),
            makeRange(
              "attempts",
              "by_machine_state_finishedAt",
              prefixEnd(drainPrefix + encodeKey([round])),
              prefixEnd(drainPrefix),
            ),
            makeRange("profiles", "by_creation_time", "", "g"),
          ],
        }),
      );
      expect(idx.stats()).toEqual({
        entries: 1,
        docIds: 1,
        exactIndexKeys: 1,
        indexRanges: 1,
        tableScans: 1,
        trackedIndexes: 2,
      });
    }

    // Old round keys must no longer match.
    expect([
      ...idx.match(
        makeChange({
          tables: ["machines"],
          ids: ["doc-0"],
          indexKeys: { "machines\u0000by_token": [encodeKey(["tok-0", 1, "doc-0"])] },
        }),
      ),
    ]).toEqual([]);

    // Removing the entry leaves every internal map completely empty.
    idx.delete("sub-dynamic");
    expect(idx.stats()).toEqual({
      entries: 0,
      docIds: 0,
      exactIndexKeys: 0,
      indexRanges: 0,
      tableScans: 0,
      trackedIndexes: 0,
    });
  });

  test("matches readSetOverlaps identically across randomized subscriptions and commits", () => {
    let seed = 0x51a7_c0de;
    const nextInt = (max: number) => {
      seed = (Math.imul(seed, 1664525) + 1013904223) >>> 0;
      return seed % max;
    };

    const tables = ["machines", "attempts", "profiles", "experiments"];
    const states = ["pending", "preparing", "ready", "running", "completed"];
    const idx = new SubscriptionIndex<number>();
    const allSubs: { id: number; reads: ReadSet }[] = [];

    for (let s = 0; s < 300; s++) {
      const ids: string[] = [];
      const ranges: ReadRange[] = [];
      const kind = nextInt(5);
      if (kind === 0 || nextInt(4) === 0) ids.push(`doc-${nextInt(40)}`);
      if (kind === 1) {
        const pr = prefixRange([`tok-${nextInt(40)}`]);
        ranges.push(makeRange("machines", "by_token", pr.lo, pr.hi));
      } else if (kind === 2) {
        const pr = prefixRange([`m-${nextInt(30)}`, states[nextInt(states.length)]]);
        ranges.push(makeRange("attempts", "by_machine_state_finishedAt", pr.lo, pr.hi));
      } else if (kind === 3) {
        const m = `m-${nextInt(30)}`;
        const cutoff = nextInt(10) * 100;
        const p = encodeKey([m, "completed"]);
        ranges.push(
          makeRange(
            "attempts",
            "by_machine_state_finishedAt",
            prefixEnd(p + encodeKey([cutoff])),
            prefixEnd(p),
          ),
        );
      } else if (kind === 4) {
        if (nextInt(3) === 0) {
          ranges.push(makeRange(tables[nextInt(tables.length)], "by_creation_time", "", "g"));
        } else {
          const lo = encodeKey([nextInt(10) * 100]);
          const hi = nextInt(2) === 0 ? "g" : encodeKey([(nextInt(10) + 5) * 100]);
          ranges.push(makeRange("attempts", "by_creation_time", lo, hi));
        }
      }
      const reads = makeReadSet({ ids, ranges });
      allSubs.push({ id: s, reads });
      idx.update(s, reads);
    }

    for (let c = 0; c < 200; c++) {
      const tbl = tables[nextInt(tables.length)];
      const docId = `doc-${nextInt(40)}`;
      const indexKeys: Record<string, string[]> = {};
      if (tbl === "machines") {
        indexKeys["machines\u0000by_token"] = [encodeKey([`tok-${nextInt(40)}`, c, docId])];
      } else if (tbl === "attempts") {
        const m = `m-${nextInt(30)}`;
        const oldState = states[nextInt(states.length)];
        const newState = states[nextInt(states.length)];
        const ts = nextInt(12) * 100;
        indexKeys["attempts\u0000by_machine_state_finishedAt"] = [
          encodeKey([m, oldState, ts, c, docId]),
          encodeKey([m, newState, ts + 50, c, docId]),
        ];
        indexKeys["attempts\u0000by_creation_time"] = [encodeKey([ts, ts, docId])];
      }
      const change = makeChange({ tables: [tbl], ids: [docId], indexKeys });

      const expected = new Set<number>();
      for (const sub of allSubs) {
        if (readSetOverlaps(sub.reads, change)) expected.add(sub.id);
      }
      const actual = idx.match(change);
      expect(actual).toEqual(expected);
    }
  });

  test("200-Worker (600-subscription) benchmark: SubscriptionIndex matches linear scan and scales O(1)", () => {
    const WORKERS = 200;
    const ACTIVE_STATES = ["pending", "preparing", "ready", "running"] as const;
    const EXP_STATES = ["queued", "preparing", "running"] as const;

    const idx = new SubscriptionIndex<string>();
    const linearSubs: { id: string; reads: ReadSet }[] = [];

    const addSub = (id: string, reads: ReadSet) => {
      linearSubs.push({ id, reads });
      idx.update(id, reads);
    };

    const activeProfileRange = prefixRange(["active"]);
    for (let w = 0; w < WORKERS; w++) {
      const token = `tok-worker-${w}`;
      const machineId = `machine-${w}`;
      const tokRange = prefixRange([token]);

      // 1. workerApi.profiles
      addSub(
        `w${w}:profiles`,
        makeReadSet({
          ranges: [
            makeRange("machines", "by_token", tokRange.lo, tokRange.hi),
            makeRange("profiles", "by_state", activeProfileRange.lo, activeProfileRange.hi),
          ],
        }),
      );

      // 2. workerApi.pendingAttempts
      const completedPrefix = encodeKey([machineId, "completed"]);
      addSub(
        `w${w}:pendingAttempts`,
        makeReadSet({
          ranges: [
            makeRange("machines", "by_token", tokRange.lo, tokRange.hi),
            ...ACTIVE_STATES.map((state) => {
              const r = prefixRange([machineId, state]);
              return makeRange("attempts", "by_machine_state_finishedAt", r.lo, r.hi);
            }),
            makeRange(
              "attempts",
              "by_machine_state_finishedAt",
              prefixEnd(completedPrefix + encodeKey([1_000_000])),
              prefixEnd(completedPrefix),
            ),
          ],
        }),
      );

      // 3. workerApi.pendingExperiments
      addSub(
        `w${w}:pendingExperiments`,
        makeReadSet({
          ranges: [
            makeRange("machines", "by_token", tokRange.lo, tokRange.hi),
            ...EXP_STATES.map((state) => {
              const r = prefixRange([machineId, state]);
              return makeRange("experiments", "by_machine_state", r.lo, r.hi);
            }),
          ],
        }),
      );
    }

    expect(linearSubs).toHaveLength(600);

    // Pre-build 200 Worker heartbeat commits and 200 Attempt transition commits.
    const heartbeats: CommitChange[] = [];
    const transitions: CommitChange[] = [];
    for (let w = 0; w < WORKERS; w++) {
      const machineId = `machine-${w}`;
      const token = `tok-worker-${w}`;
      heartbeats.push(
        makeChange({
          tables: ["machines"],
          ids: [machineId],
          indexKeys: {
            "machines\u0000by_creation_time": [encodeKey([w, w, machineId])],
            "machines\u0000by_id": [encodeKey([machineId, w, machineId])],
            "machines\u0000by_name": [encodeKey([`worker-${w}`, w, machineId])],
            "machines\u0000by_token": [encodeKey([token, w, machineId])],
            "machines\u0000by_lastSeen": [
              encodeKey([1_000_000 + w, w, machineId]),
              encodeKey([1_015_000 + w, w, machineId]),
            ],
            "machines\u0000by_usedSlots": [encodeKey([0, w, machineId])],
          },
        }),
      );
      transitions.push(
        makeChange({
          tables: ["attempts"],
          ids: [`attempt-${w}`],
          indexKeys: {
            "attempts\u0000by_creation_time": [
              encodeKey([1_000_000 + w, 1_000_000 + w, `att-${w}`]),
            ],
            "attempts\u0000by_id": [encodeKey([`att-${w}`, 1_000_000 + w, `att-${w}`])],
            "attempts\u0000by_runnerName": [encodeKey([`runner-${w}`, 1_000_000 + w, `att-${w}`])],
            "attempts\u0000by_profile": [encodeKey(["default", 1_000_000 + w, `att-${w}`])],
            "attempts\u0000by_state": [
              encodeKey(["running", 1_000_000 + w, `att-${w}`]),
              encodeKey(["completed", 1_000_000 + w, `att-${w}`]),
            ],
            "attempts\u0000by_machine_state_finishedAt": [
              encodeKey([machineId, "running", undefined, 1_000_000 + w, `att-${w}`]),
              encodeKey([machineId, "completed", 1_010_000 + w, 1_000_000 + w, `att-${w}`]),
            ],
          },
        }),
      );
    }

    // Verify exact parity before timing.
    for (let w = 0; w < WORKERS; w++) {
      const hbLinear = new Set<string>();
      for (const s of linearSubs) if (readSetOverlaps(s.reads, heartbeats[w])) hbLinear.add(s.id);
      const hbIndexed = idx.match(heartbeats[w]);
      expect(hbIndexed).toEqual(hbLinear);
      expect(hbIndexed.size).toBe(3);

      const trLinear = new Set<string>();
      for (const s of linearSubs) if (readSetOverlaps(s.reads, transitions[w])) trLinear.add(s.id);
      const trIndexed = idx.match(transitions[w]);
      expect(trIndexed).toEqual(trLinear);
      expect(trIndexed.size).toBe(1);
    }

    // Measure 2,000 heartbeats + 2,000 transitions (10 passes over 200 Workers).
    const PASSES = 10;
    const scratch = new Set<string>();

    const linearStart = performance.now();
    let linearHits = 0;
    for (let p = 0; p < PASSES; p++) {
      for (let w = 0; w < WORKERS; w++) {
        for (let i = 0; i < linearSubs.length; i++) {
          if (readSetOverlaps(linearSubs[i].reads, heartbeats[w])) linearHits++;
        }
        for (let i = 0; i < linearSubs.length; i++) {
          if (readSetOverlaps(linearSubs[i].reads, transitions[w])) linearHits++;
        }
      }
    }
    const linearMs = performance.now() - linearStart;

    const indexedStart = performance.now();
    let indexedHits = 0;
    for (let p = 0; p < PASSES; p++) {
      for (let w = 0; w < WORKERS; w++) {
        scratch.clear();
        idx.match(heartbeats[w], scratch);
        indexedHits += scratch.size;
        scratch.clear();
        idx.match(transitions[w], scratch);
        indexedHits += scratch.size;
      }
    }
    const indexedMs = performance.now() - indexedStart;

    expect(indexedHits).toBe(linearHits);
    expect(indexedMs).toBeLessThan(linearMs);
  });
});
