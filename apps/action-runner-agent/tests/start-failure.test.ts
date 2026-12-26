import assert from "node:assert/strict";
import { chmodSync, mkdtempSync, writeFileSync } from "node:fs";
import { registerHooks } from "node:module";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { it } from "node:test";
import { setTimeout as sleep } from "node:timers/promises";

import { getFunctionName } from "convex/server";

type FunctionReference = Parameters<typeof getFunctionName>[0];

// index.ts starts the Agent when it is imported. The hook replaces the two modules that would use
// the network. The runtime is a script whose host breaks during the first Attempt.
const root = mkdtempSync(join(tmpdir(), "rc-start-failure-"));
const runtime = join(root, "runtime");
writeFileSync(
  runtime,
  `#!/bin/sh
case "$1" in
  preflight|prepare)
    [ -f "${root}/hung" ] || { echo '{"target":0,"parked":0,"claimed":0}'; exit 0; }
    echo '{"checks":[{"name":"containerd-snapshotter","passed":false,"detail":"hung"}]}'
    exit 1 ;;
  recover|admission|prune*) echo '{}' ;;
  *) : > "${root}/hung"; exit 1 ;;
esac
`,
);
chmodSync(runtime, 0o755);
Object.assign(process.env, {
  CONVEX_URL: "http://127.0.0.1:9",
  MACHINE_TOKEN: "0123456789abcdef0123456789abcdef",
  RC_RUNTIME_BINARY: runtime,
});
const moduleOf = (source: string) => ({
  url: `data:text/javascript,${encodeURIComponent(source)}`,
  shortCircuit: true,
});
registerHooks({
  resolve(specifier, context, next) {
    if (!context.parentURL?.includes("/action-runner-agent/")) return next(specifier, context);
    if (specifier === "convex/browser") {
      return moduleOf("export const ConvexClient = globalThis.fakeConvexClient;");
    }
    if (specifier === "./benchmark.js") {
      return moduleOf(
        "export const BENCHMARK_REFRESH_MS = 1e9, BENCHMARK_RETRY_MS = 1e9;" +
          "export const runWorkerBenchmark = () => new Promise(() => {});",
      );
    }
    return next(specifier.replace(/^(\.\/.*)\.js$/, "$1.ts"), context);
  },
});

const PROFILE = {
  profile: "ci",
  executor: "firecracker",
  imageRelease: `ghcr.io/fanzzzd/runner@sha256:${"a".repeat(64)}`,
  vcpus: 1,
  memoryMiB: 1024,
  warmPool: 0,
  egress: { mode: "public" },
};

it("checks readiness again as soon as a Firecracker Attempt fails", async () => {
  const states: string[] = [];
  const exits: number[] = [];
  const watchers = new Map<string, (value: unknown) => void>();
  const pending = (ids: string[]) => ({
    maxSlots: 1,
    liveAttemptIds: ids,
    liveExperimentIds: [],
    experiments: [],
    attempts: ids.map((id) => ({ attemptId: id, runnerName: id })),
  });
  const query = (name: string) => (name === "workerApi:profiles" ? [PROFILE] : pending([]));
  (globalThis as { fakeConvexClient?: unknown }).fakeConvexClient = class {
    async query(reference: FunctionReference) {
      return query(getFunctionName(reference));
    }
    async mutation(reference: FunctionReference, args: Record<string, unknown>) {
      const name = getFunctionName(reference);
      if (name === "workerApi:reportReadiness") states.push(String(args.state));
      if (name === "workerApi:reportAttempt") exits.push(Number(args.exitCode));
      if (name === "workerApi:claimAttempt") {
        return { ...PROFILE, runnerName: String(args.attemptId), jitConfig: "YWJj" };
      }
      return { state: args.state, maxSlots: 1, recommendedSlots: 1 };
    }
    onUpdate(reference: FunctionReference, _: unknown, callback: (value: unknown) => void) {
      const name = getFunctionName(reference);
      watchers.set(name, callback);
      setTimeout(() => callback(query(name)), 0);
      return () => watchers.delete(name);
    }
    async close() {}
  };
  const until = async (done: () => boolean, what: string) => {
    for (const end = Date.now() + 10_000; !done(); await sleep(20)) {
      assert.ok(
        Date.now() < end,
        `${what}; readiness: ${states.join(", ")}; exits: ${exits.join(", ")}`,
      );
    }
  };

  await import("../index.ts");
  const stop = process.listeners("SIGTERM").at(-1);
  try {
    await until(() => states.at(-1) === "ready", "the Worker never became ready");
    // Let the Profile subscription's own pass finish, so only the failure can start another.
    await sleep(500);
    const passes = states.length;
    watchers.get("workerApi:pendingAttempts")?.(pending(["attempt-1"]));
    await until(() => exits.length === 1, "the Attempt was not reported");
    assert.equal(exits[0], 1);
    await until(() => states.length > passes && states.at(-1) === "failed", "still reads as ready");
  } finally {
    stop?.("SIGTERM");
  }
});
