import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { describe, it } from "node:test";

import {
  flatCpuTopology,
  hasStructuredTopology,
  normalizeTopology,
  readHostCpuTopology,
} from "../cpuTopology.ts";

function withSyntheticSysfs(files: Record<string, string>, run: (sysfsRoot: string) => void) {
  const root = mkdtempSync(join(tmpdir(), "erainfra-sysfs-"));
  try {
    for (const [relativePath, content] of Object.entries(files)) {
      const fullPath = join(root, relativePath);
      mkdirSync(dirname(fullPath), { recursive: true });
      writeFileSync(fullPath, content, "utf8");
    }
    run(root);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
}

function epyc16SysfsFiles(): Record<string, string> {
  const files: Record<string, string> = {
    "devices/system/cpu/online": "0-15\n",
    "devices/system/node/node0/cpulist": "0-3,8-11\n",
    "devices/system/node/node1/cpulist": "4-7,12-15\n",
    "devices/system/node/online": "0-1\n",
    "devices/system/node/has_cpu": "0-1\n",
  };
  for (let core = 0; core < 8; core += 1) {
    const sibling = core + 8;
    const list = `${core},${sibling}\n`;
    files[`devices/system/cpu/cpu${core}/topology/thread_siblings_list`] = list;
    files[`devices/system/cpu/cpu${sibling}/topology/thread_siblings_list`] = list;
  }
  return files;
}

describe("readHostCpuTopology", () => {
  it("parses a dual-NUMA EPYC sysfs tree with SMT sibling pairs", () => {
    withSyntheticSysfs(epyc16SysfsFiles(), (sysfsRoot) => {
      const topology = readHostCpuTopology({ sysfsRoot, fallbackCores: 16 });
      assert.equal(hasStructuredTopology(topology), true);
      assert.deepEqual(topology.cpus, [0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15]);
      assert.deepEqual(topology.nodes, [
        {
          id: 0,
          cpus: [0, 1, 2, 3, 8, 9, 10, 11],
          siblingGroups: [
            [0, 8],
            [1, 9],
            [2, 10],
            [3, 11],
          ],
        },
        {
          id: 1,
          cpus: [4, 5, 6, 7, 12, 13, 14, 15],
          siblingGroups: [
            [4, 12],
            [5, 13],
            [6, 14],
            [7, 15],
          ],
        },
      ]);
    });
  });

  it("intersects NUMA nodes and sibling groups with cpu/online", () => {
    const files = epyc16SysfsFiles();
    // CPUs 4-7 and 10-15 are offline, leaving node1 empty and cores 2-3 without siblings.
    files["devices/system/cpu/online"] = "0-3,8-9\n";

    withSyntheticSysfs(files, (sysfsRoot) => {
      const topology = readHostCpuTopology({ sysfsRoot, fallbackCores: 16 });
      assert.deepEqual(topology.cpus, [0, 1, 2, 3, 8, 9]);
      assert.deepEqual(topology.nodes, [
        {
          id: 0,
          cpus: [0, 1, 2, 3, 8, 9],
          siblingGroups: [[0, 8], [1, 9], [2], [3]],
        },
      ]);
    });
  });

  it("reads SMT siblings on a non-NUMA Linux host without a node directory", () => {
    withSyntheticSysfs(
      {
        "devices/system/cpu/online": "0-3\n",
        "devices/system/cpu/cpu0/topology/thread_siblings_list": "0,2\n",
        "devices/system/cpu/cpu1/topology/thread_siblings_list": "1,3\n",
        "devices/system/cpu/cpu2/topology/thread_siblings_list": "0,2\n",
        "devices/system/cpu/cpu3/topology/thread_siblings_list": "1,3\n",
      },
      (sysfsRoot) => {
        const topology = readHostCpuTopology({ sysfsRoot, fallbackCores: 4 });
        assert.equal(hasStructuredTopology(topology), true);
        assert.deepEqual(topology.nodes, [
          {
            id: 0,
            cpus: [0, 1, 2, 3],
            siblingGroups: [
              [0, 2],
              [1, 3],
            ],
          },
        ]);
      },
    );
  });

  it("sorts NUMA nodes numerically and skips memory-only empty nodes", () => {
    withSyntheticSysfs(
      {
        "devices/system/cpu/online": "0-5\n",
        "devices/system/node/node0/cpulist": "0-1\n",
        "devices/system/node/node1/cpulist": "\n",
        "devices/system/node/node2/cpulist": "2-3\n",
        "devices/system/node/node10/cpulist": "4-5\n",
      },
      (sysfsRoot) => {
        const topology = readHostCpuTopology({ sysfsRoot, fallbackCores: 6 });
        assert.deepEqual(
          topology.nodes.map((node) => ({ id: node.id, cpus: node.cpus })),
          [
            { id: 0, cpus: [0, 1] },
            { id: 2, cpus: [2, 3] },
            { id: 10, cpus: [4, 5] },
          ],
        );
      },
    );
  });

  it("handles missing or malformed sibling and node files gracefully", () => {
    withSyntheticSysfs(
      {
        "devices/system/cpu/online": "0-3\n",
        "devices/system/node/node0/cpulist": "0-1\n",
        "devices/system/node/node1/cpulist": "not-a-cpulist\n",
        "devices/system/cpu/cpu0/topology/thread_siblings_list": "bad\n",
        "devices/system/cpu/cpu1/topology/thread_siblings_list": "0,1\n",
        // cpu2 and cpu3 have no topology files at all.
      },
      (sysfsRoot) => {
        const topology = readHostCpuTopology({ sysfsRoot, fallbackCores: 4 });
        assert.deepEqual(topology.cpus, [0, 1, 2, 3]);
        assert.deepEqual(topology.nodes, [
          {
            id: 0,
            cpus: [0, 1],
            // cpu0 fell back to [0], so cpu1 cannot re-claim already-assigned cpu0.
            siblingGroups: [[0], [1]],
          },
          {
            // Uncovered online CPUs 2-3 land in a fallback node instead of being dropped.
            id: 1,
            cpus: [2, 3],
            siblingGroups: [[2], [3]],
          },
        ]);
      },
    );
  });

  it("derives online CPUs from node cpulists when cpu/online is absent", () => {
    withSyntheticSysfs(
      {
        "devices/system/node/node0/cpulist": "0-1\n",
        "devices/system/node/node1/cpulist": "2-3\n",
      },
      (sysfsRoot) => {
        const topology = readHostCpuTopology({ sysfsRoot, fallbackCores: 8 });
        assert.deepEqual(topology.cpus, [0, 1, 2, 3]);
        assert.equal(topology.nodes.length, 2);
      },
    );
  });

  it("falls back to a flat single-node topology when sysfs does not exist", () => {
    const missingRoot = join(tmpdir(), `erainfra-no-sysfs-${process.pid}-${Date.now()}`);
    const topology = readHostCpuTopology({ sysfsRoot: missingRoot, fallbackCores: 6 });
    assert.deepEqual(topology, flatCpuTopology(6));
    assert.equal(hasStructuredTopology(topology), false);
    assert.deepEqual(topology.nodes, [
      {
        id: 0,
        cpus: [0, 1, 2, 3, 4, 5],
        siblingGroups: [[0], [1], [2], [3], [4], [5]],
      },
    ]);
  });
});

describe("normalizeTopology", () => {
  it("normalizes unsorted valid topologies and rejects malformed ones", () => {
    const normalized = normalizeTopology({
      cpus: [3, 1, 2, 0],
      nodes: [
        { id: 1, cpus: [3, 1], siblingGroups: [[3, 1]] },
        { id: 0, cpus: [2, 0], siblingGroups: [[2, 0]] },
      ],
    });
    assert.deepEqual(normalized, {
      cpus: [0, 1, 2, 3],
      nodes: [
        { id: 0, cpus: [0, 2], siblingGroups: [[0, 2]] },
        { id: 1, cpus: [1, 3], siblingGroups: [[1, 3]] },
      ],
    });

    assert.throws(
      () =>
        normalizeTopology({
          cpus: [0, 1],
          nodes: [
            { id: 0, cpus: [0], siblingGroups: [[0]] },
            { id: 1, cpus: [0, 1], siblingGroups: [[0], [1]] },
          ],
        }),
      /multiple NUMA nodes/,
    );

    assert.throws(
      () =>
        normalizeTopology({
          cpus: [0, 1],
          nodes: [{ id: 0, cpus: [0, 1], siblingGroups: [[0]] }],
        }),
      /do not cover every node CPU/,
    );
  });
});
