import { readdirSync, readFileSync } from "node:fs";
import { availableParallelism } from "node:os";
import { join } from "node:path";

/** One Linux NUMA node and the physical-core SMT sibling groups inside it. */
export type NumaNodeTopology = {
  /** Linux NUMA node id (for example, 0 for `node0`). */
  readonly id: number;
  /** Online CPU ids on this NUMA node, sorted ascending. */
  readonly cpus: readonly number[];
  /**
   * Physical core SMT sibling groups on this NUMA node. Each group holds the
   * logical CPU ids sharing one physical core, sorted ascending, and groups
   * are sorted ascending by their lowest CPU id.
   */
  readonly siblingGroups: readonly (readonly number[])[];
};

/** Host CPU layout across NUMA nodes and SMT sibling groups. */
export type CpuTopology = {
  /** All online CPU ids across every NUMA node, sorted ascending. */
  readonly cpus: readonly number[];
  /** NUMA nodes sorted ascending by node id. */
  readonly nodes: readonly NumaNodeTopology[];
};

export type ReadCpuTopologyOptions = {
  /**
   * Root directory of Linux sysfs. Defaults to `/sys`. Pass a synthetic
   * directory in tests to exercise sysfs parsing deterministically on any OS.
   */
  sysfsRoot?: string;
  /**
   * Core count used when sysfs is unavailable or yields no usable CPUs.
   * Defaults to `Math.max(1, availableParallelism())`.
   */
  fallbackCores?: number;
};

/** Returns a fresh ascending array of unique numbers. */
export function sortNumbers(values: Iterable<number>): number[] {
  // False positive: the spread has already produced a fresh array, so sort()
  // mutates nothing. toSorted() is ES2023 and this package targets ES2022.
  // oxlint-disable-next-line unicorn/no-array-sort
  return [...new Set(values)].sort((left, right) => left - right);
}

/**
 * Parses a Linux CPU list (`0-3,8-11`), returning sorted unique CPU ids or
 * undefined when the string is not a valid list. Used both for sysfs topology
 * files and for checking Docker `--cpuset-cpus` values, so invalid inputs are
 * rejected rather than guessed.
 */
export function parseCpuset(spec: string): number[] | undefined {
  const trimmed = spec.trim();
  if (trimmed === "") return undefined;
  const cores = new Set<number>();
  for (const part of trimmed.split(",")) {
    const range = /^(\d+)(?:-(\d+))?$/.exec(part);
    if (range === null) return undefined;
    const first = Number(range[1]);
    const last = range[2] === undefined ? first : Number(range[2]);
    if (!Number.isSafeInteger(first) || !Number.isSafeInteger(last) || last < first) {
      return undefined;
    }
    for (let core = first; core <= last; core += 1) cores.add(core);
  }
  return sortNumbers(cores);
}

/** Builds a flat single-node, 1-thread-per-group topology for `0..totalCores-1`. */
export function flatCpuTopology(totalCores: number): CpuTopology {
  if (!Number.isSafeInteger(totalCores) || totalCores < 1) {
    throw new Error(`A Worker must have at least one core, not ${totalCores}`);
  }
  const cpus = Array.from({ length: totalCores }, (_, core) => core);
  return {
    cpus,
    nodes: [
      {
        id: 0,
        cpus,
        siblingGroups: cpus.map((core) => [core]),
      },
    ],
  };
}

/** True when the topology has multiple NUMA nodes or multi-thread SMT sibling groups. */
export function hasStructuredTopology(topology: CpuTopology): boolean {
  if (topology.nodes.length > 1) return true;
  return topology.nodes.some((node) => node.siblingGroups.some((group) => group.length > 1));
}

/**
 * Validates and returns a canonically sorted copy of `topology` so callers
 * cannot mutate allocator invariants or leave CPUs duplicated or unaccounted for.
 */
export function normalizeTopology(topology: CpuTopology): CpuTopology {
  if (topology.cpus.length === 0) {
    throw new Error("CPU topology must include at least one CPU");
  }
  const expectedCpus = new Set<number>();
  for (const cpu of topology.cpus) {
    if (!Number.isSafeInteger(cpu) || cpu < 0) {
      throw new Error(`Invalid CPU id ${cpu} in topology`);
    }
    if (expectedCpus.has(cpu)) {
      throw new Error(`Duplicate CPU id ${cpu} in topology`);
    }
    expectedCpus.add(cpu);
  }
  if (topology.nodes.length === 0) {
    throw new Error("CPU topology must include at least one NUMA node");
  }

  const seenNodeIds = new Set<number>();
  const seenAcrossNodes = new Set<number>();
  const normalizedNodes: NumaNodeTopology[] = [];

  for (const node of topology.nodes) {
    if (!Number.isSafeInteger(node.id) || node.id < 0) {
      throw new Error(`Invalid NUMA node id ${node.id} in topology`);
    }
    if (seenNodeIds.has(node.id)) {
      throw new Error(`Duplicate NUMA node id ${node.id} in topology`);
    }
    seenNodeIds.add(node.id);
    if (node.cpus.length === 0) {
      throw new Error(`NUMA node ${node.id} has no CPUs`);
    }

    const nodeCpus = new Set<number>();
    for (const cpu of node.cpus) {
      if (!expectedCpus.has(cpu)) {
        throw new Error(`NUMA node ${node.id} references CPU ${cpu} missing from topology.cpus`);
      }
      if (seenAcrossNodes.has(cpu)) {
        throw new Error(`CPU ${cpu} appears in multiple NUMA nodes`);
      }
      nodeCpus.add(cpu);
      seenAcrossNodes.add(cpu);
    }

    const seenInGroups = new Set<number>();
    const normalizedGroups: number[][] = [];
    for (const group of node.siblingGroups) {
      if (group.length === 0) {
        throw new Error(`NUMA node ${node.id} contains an empty sibling group`);
      }
      const cleaned: number[] = [];
      for (const cpu of group) {
        if (!nodeCpus.has(cpu)) {
          throw new Error(`Sibling group on NUMA node ${node.id} references non-member CPU ${cpu}`);
        }
        if (seenInGroups.has(cpu)) {
          throw new Error(`CPU ${cpu} appears in multiple sibling groups on NUMA node ${node.id}`);
        }
        seenInGroups.add(cpu);
        cleaned.push(cpu);
      }
      normalizedGroups.push(sortNumbers(cleaned));
    }

    if (seenInGroups.size !== nodeCpus.size) {
      throw new Error(`Sibling groups on NUMA node ${node.id} do not cover every node CPU`);
    }

    normalizedGroups.sort((left, right) => left[0] - right[0]);
    normalizedNodes.push({
      id: node.id,
      cpus: sortNumbers(nodeCpus),
      siblingGroups: normalizedGroups,
    });
  }

  if (seenAcrossNodes.size !== expectedCpus.size) {
    throw new Error("NUMA nodes do not cover every CPU in topology.cpus");
  }

  normalizedNodes.sort((left, right) => left.id - right.id);
  return {
    cpus: sortNumbers(expectedCpus),
    nodes: normalizedNodes,
  };
}

function readCpusetFile(path: string): number[] | undefined {
  try {
    return parseCpuset(readFileSync(path, "utf8"));
  } catch {
    return undefined;
  }
}

function readNumaNodes(sysfsRoot: string): { id: number; cpus: number[] }[] {
  const nodeRoot = join(sysfsRoot, "devices", "system", "node");
  let entries: string[];
  try {
    entries = readdirSync(nodeRoot);
  } catch {
    return [];
  }

  const parsed: { id: number; cpus: number[] }[] = [];
  for (const entry of entries) {
    const match = /^node(\d+)$/.exec(entry);
    if (match === null) continue;
    const id = Number(match[1]);
    if (!Number.isSafeInteger(id)) continue;
    const cpus = readCpusetFile(join(nodeRoot, entry, "cpulist"));
    if (cpus === undefined || cpus.length === 0) continue;
    parsed.push({ id, cpus });
  }
  parsed.sort((left, right) => left.id - right.id);
  return parsed;
}

function readSiblingGroups(sysfsRoot: string, nodeCpus: readonly number[]): number[][] {
  const nodeCpuSet = new Set(nodeCpus);
  const assigned = new Set<number>();
  const groups: number[][] = [];

  for (const cpu of nodeCpus) {
    if (assigned.has(cpu)) continue;
    const siblingPath = join(
      sysfsRoot,
      "devices",
      "system",
      "cpu",
      `cpu${cpu}`,
      "topology",
      "thread_siblings_list",
    );
    const parsed = readCpusetFile(siblingPath);
    const members = new Set<number>([cpu]);
    if (parsed !== undefined) {
      for (const sibling of parsed) {
        if (nodeCpuSet.has(sibling) && !assigned.has(sibling)) {
          members.add(sibling);
        }
      }
    }
    const group = sortNumbers(members);
    for (const member of group) assigned.add(member);
    groups.push(group);
  }

  return groups;
}

/**
 * Reads the host's NUMA node and SMT sibling layout from Linux sysfs.
 *
 * Intersects discovered NUMA nodes and sibling groups with
 * `/sys/devices/system/cpu/online`. Falls back to a flat single-node,
 * 1-thread-per-group topology when sysfs is missing or unreadable (such as on
 * macOS, Windows, or minimal containers).
 */
export function readHostCpuTopology(options: ReadCpuTopologyOptions = {}): CpuTopology {
  const fallbackCores = options.fallbackCores ?? Math.max(1, availableParallelism());
  if (!Number.isSafeInteger(fallbackCores) || fallbackCores < 1) {
    throw new Error(`fallbackCores must be a positive integer, not ${fallbackCores}`);
  }
  if (options.sysfsRoot === undefined && process.platform !== "linux") {
    return flatCpuTopology(fallbackCores);
  }

  const sysfsRoot = options.sysfsRoot ?? "/sys";
  const onlineCpus = readCpusetFile(join(sysfsRoot, "devices", "system", "cpu", "online"));
  const rawNodes = readNumaNodes(sysfsRoot);

  const onlineSet = onlineCpus === undefined ? undefined : new Set(onlineCpus);
  const assignedToNode = new Set<number>();
  const resolvedNodes: { id: number; cpus: number[] }[] = [];

  for (const rawNode of rawNodes) {
    const cpus: number[] = [];
    for (const cpu of rawNode.cpus) {
      if (onlineSet !== undefined && !onlineSet.has(cpu)) continue;
      if (assignedToNode.has(cpu)) continue;
      assignedToNode.add(cpu);
      cpus.push(cpu);
    }
    if (cpus.length > 0) {
      resolvedNodes.push({ id: rawNode.id, cpus: sortNumbers(cpus) });
    }
  }

  if (onlineCpus !== undefined) {
    const uncovered = onlineCpus.filter((cpu) => !assignedToNode.has(cpu));
    if (uncovered.length > 0) {
      const nextId =
        resolvedNodes.length === 0 ? 0 : Math.max(...resolvedNodes.map((node) => node.id)) + 1;
      resolvedNodes.push({ id: nextId, cpus: sortNumbers(uncovered) });
    }
  }

  if (resolvedNodes.length === 0) {
    return flatCpuTopology(fallbackCores);
  }

  resolvedNodes.sort((left, right) => left.id - right.id);
  const nodes: NumaNodeTopology[] = resolvedNodes.map((node) => ({
    id: node.id,
    cpus: node.cpus,
    siblingGroups: readSiblingGroups(sysfsRoot, node.cpus),
  }));
  const cpus = sortNumbers(nodes.flatMap((node) => node.cpus));
  if (cpus.length === 0) {
    return flatCpuTopology(fallbackCores);
  }

  return { cpus, nodes };
}
