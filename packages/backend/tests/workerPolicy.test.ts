import { readFileSync } from "node:fs";

import { describe, expect, it } from "vitest";

import { overcommitOf, usableHostCapacity } from "../convex/workerPolicy";

type HostEnvelopeCase = { name: string; hostTotal: number; guestSize: number; usable: number };

// The Action Runner Agent's warm-pool check runs the same file
// (apps/action-runner-agent/tests/readiness.test.ts), so a change to the envelope on one side
// alone turns one suite red.
const shared = JSON.parse(
  readFileSync(new URL("../../../testdata/host-envelope-cases.json", import.meta.url), "utf8"),
) as { cases: HostEnvelopeCase[] };

describe("usableHostCapacity", () => {
  it.each(shared.cases)("$name", ({ hostTotal, guestSize, usable }) => {
    expect(usableHostCapacity(hostTotal, guestSize)).toBe(usable);
  });

  it("scales the 90% by the Worker's overcommit factor, rounded down", () => {
    expect(usableHostCapacity(64, 4, 1.4)).toBe(80);
    // 126 exactly, but 125.99999999999999 in binary floating point.
    expect(usableHostCapacity(100, 63, 1.4)).toBe(126);
  });

  it("does not let a factor give one guest more than the host", () => {
    expect(usableHostCapacity(8, 12, 1.5)).toBe(8);
  });
});

describe("overcommitOf", () => {
  it("applies the Worker's factor to Firecracker work only", () => {
    expect(overcommitOf({ overcommit: 1.4 }, "firecracker")).toBe(1.4);
    expect(overcommitOf({ overcommit: 1.4 }, "docker")).toBe(1);
    expect(overcommitOf({}, "firecracker")).toBe(1);
  });
});
