import { chmodSync, existsSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { registerHooks } from "node:module";
import { tmpdir } from "node:os";
import { join } from "node:path";

import { getFunctionName } from "convex/server";

import type { ProfileSpec, PublishedReadinessState } from "../../readiness.ts";

// index.ts starts the Agent when it is imported. The hook below replaces the two modules that
// would use the network, convex/browser and benchmark.js. Everything else is the production code,
// with a fake `docker` first on PATH.

const root = mkdtempSync(join(tmpdir(), "rc-agent-"));
const bin = join(root, "bin");
mkdirSync(bin);
writeFileSync(
  join(bin, "docker"),
  `#!/bin/sh
case "$1" in
  info) echo 28.0.0 ;;
  image) echo ${process.arch === "arm64" ? "arm64" : "amd64"} ;;
  run)
    prev=""
    for a in "$@"; do
      case "$prev" in
        --env-file) cat "$a" >/dev/null; exit 0 ;;
      esac
      case "$a" in
        *@sha256:*) image="\${a##*@sha256:}" ;;
        RC_VCPUS=*) vcpus="\${a#*=}" ;;
        RC_MEMORY_MIB=*) memory="\${a#*=}" ;;
      esac
      prev="$a"
    done
    # The readiness probe, held for as long as the test asks.
    : > "${root}/probing-$image"
    while [ -f "${root}/hold-$image" ]; do sleep 0.05; done
    printf '%s\\n%s\\n%s\\nunknown\\n' "$vcpus" "$vcpus" "$memory"
    ;;
esac
exit 0
`,
);
chmodSync(join(bin, "docker"), 0o755);

// A Firecracker runtime whose preflight fails, so that only the image prune takes any time.
const runtime = join(bin, "runner-center-runtime");
writeFileSync(
  runtime,
  `#!/bin/sh
[ "$1" = prune-images ] || exit 1
: > "${root}/pruning"
while [ -f "${root}/hold-prune" ]; do sleep 0.05; done
echo '{}'
`,
);
chmodSync(runtime, 0o755);
process.env.RC_RUNTIME_BINARY = runtime;
process.env.PATH = `${bin}:${process.env.PATH ?? ""}`;
process.env.CONVEX_URL = "http://127.0.0.1:9";
process.env.MACHINE_TOKEN = "0123456789abcdef0123456789abcdef";
process.env.RC_DNS_SERVERS = "10.0.0.53";

const fakes = globalThis as { fakeConvexClient?: unknown };
let instance = 0;
const moduleOf = (source: string) => ({
  url: `data:text/javascript,${encodeURIComponent(source)}`,
  shortCircuit: true,
});
registerHooks({
  resolve(specifier, context, next) {
    if (!context.parentURL?.includes("/action-runner-agent/")) return next(specifier, context);
    if (specifier === "convex/browser") {
      return moduleOf(
        `export const ConvexClient = globalThis.fakeConvexClient; // Agent ${instance}`,
      );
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

const digestOf = (profile: ProfileSpec) => profile.imageRelease.replace(/^.*@sha256:/, "");

/** Keeps the Profile's readiness probe running until the returned function is called. */
export function holdProbe(profile: ProfileSpec) {
  const path = join(root, `hold-${digestOf(profile)}`);
  writeFileSync(path, "");
  return () => rmSync(path, { force: true });
}

/** Keeps the image prune running until the returned function is called. */
export function holdPrune() {
  const path = join(root, "hold-prune");
  writeFileSync(path, "");
  return () => rmSync(path, { force: true });
}

export const pruneStarted = () => existsSync(join(root, "pruning"));

export const probeStarted = (profile: ProfileSpec) =>
  existsSync(join(root, `probing-${digestOf(profile)}`));

type Arguments = Record<string, unknown>;
type FunctionReference = Parameters<typeof getFunctionName>[0];

/** The control plane an Agent under test talks to, in memory. */
export class FakeControlPlane {
  readonly reports: {
    profile: string;
    imageRelease: string;
    state: PublishedReadinessState;
  }[] = [];
  readonly exits = new Map<string, number>();
  /** Lets a test refuse a readiness report the way the backend would. */
  refuse: (report: FakeControlPlane["reports"][number]) => boolean = () => false;
  #profiles: ProfileSpec[];
  readonly #attempts = new Map<string, ProfileSpec>();
  readonly #watchers = new Map<string, (value: unknown) => void>();

  constructor(profiles: ProfileSpec[]) {
    this.#profiles = profiles;
  }

  /** Publishes the Profiles to the Agent, changed or not. Either one starts a readiness pass. */
  publish(profiles: ProfileSpec[] = this.#profiles) {
    this.#profiles = profiles;
    this.#watchers.get("workerApi:profiles")?.(profiles);
  }

  assign(attemptId: string, profile: ProfileSpec) {
    this.#attempts.set(attemptId, profile);
    this.#watchers.get("workerApi:pendingAttempts")?.(this.#query("workerApi:pendingAttempts"));
  }

  statesOf(profile: ProfileSpec) {
    return this.reports
      .filter((report) => report.imageRelease === profile.imageRelease)
      .map((report) => report.state);
  }

  #query(name: string) {
    if (name === "workerApi:profiles") return this.#profiles;
    const ids = [...this.#attempts.keys()];
    return {
      maxSlots: 4,
      liveAttemptIds: ids,
      liveExperimentIds: [],
      experiments: [],
      attempts: ids.map((id) => ({ attemptId: id, runnerName: id })),
    };
  }

  #mutation(name: string, args: Arguments) {
    if (name === "workerApi:reportReadiness") {
      const report = args as (typeof this.reports)[number];
      // The contract check of workerApi.reportReadiness.
      const active = this.#profiles.find((profile) => profile.profile === report.profile);
      if (active?.imageRelease !== report.imageRelease || this.refuse(report)) {
        throw new Error("Readiness does not match an active Profile contract");
      }
      this.reports.push(report);
      return { state: report.state };
    }
    const attemptId = String(args.attemptId);
    if (name === "workerApi:claimAttempt") {
      return { ...this.#attempts.get(attemptId), runnerName: attemptId, jitConfig: "YWJj" };
    }
    if (name === "workerApi:reportAttempt") {
      this.exits.set(attemptId, Number(args.exitCode));
      return true;
    }
    return { maxSlots: 4, recommendedSlots: 4 };
  }

  /** Starts one Agent against this control plane and returns the function that stops it. */
  async startAgent() {
    const query = (name: string) => this.#query(name);
    const mutation = (name: string, args: Arguments) => this.#mutation(name, args);
    const watchers = this.#watchers;
    fakes.fakeConvexClient = class {
      async query(reference: FunctionReference) {
        return query(getFunctionName(reference));
      }
      async mutation(reference: FunctionReference, args: Arguments) {
        return mutation(getFunctionName(reference), args);
      }
      onUpdate(reference: FunctionReference, _args: Arguments, callback: (value: unknown) => void) {
        const name = getFunctionName(reference);
        watchers.set(name, callback);
        setTimeout(() => callback(query(name)), 0);
        return () => watchers.delete(name);
      }
      async close() {}
    };
    instance += 1;
    await import(`../../index.ts?instance=${instance}`);
    // The Agent registers its stop handlers last. Only they may be called: execa's own listeners
    // on the same signals end the process.
    const [interrupt, terminate] = (["SIGINT", "SIGTERM"] as const).map((signal) =>
      process.listeners(signal).at(-1),
    );
    return () => {
      if (interrupt !== undefined) process.off("SIGINT", interrupt);
      if (terminate === undefined) return;
      process.off("SIGTERM", terminate);
      terminate("SIGTERM");
    };
  }
}
