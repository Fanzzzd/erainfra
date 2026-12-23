import assert from "node:assert/strict";
import { mkdtemp, rm } from "node:fs/promises";
import { createServer, type IncomingMessage, type Server } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, it } from "node:test";

import { readAdmissionState } from "../admission.ts";
import { pruneImageReleases } from "../image-prune.ts";
import { startAttemptMetrics, type MetricsReport } from "../job-metrics.ts";
import { recoverFirecrackerOrphans } from "../orphan-recovery.ts";
import {
  prepareProfile,
  removePreparedFirecrackerProfile,
  type PreflightCallResult,
  type ProfileSpec,
} from "../readiness.ts";

const DIGEST = `@sha256:${"a".repeat(64)}`;

type RecordedCall = { path: string; body: Record<string, unknown> };

async function readBody(req: IncomingMessage): Promise<Record<string, unknown>> {
  const chunks: Buffer[] = [];
  for await (const chunk of req) {
    chunks.push(Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk));
  }
  const raw = Buffer.concat(chunks).toString("utf8").trim();
  return raw === "" ? {} : (JSON.parse(raw) as Record<string, unknown>);
}

async function withMockRuntimeSocket(
  handler: (path: string, body: Record<string, unknown>) => { status?: number; body: unknown },
  fn: (socketPath: string, calls: RecordedCall[]) => Promise<void>,
) {
  const dir = await mkdtemp(join(tmpdir(), "rc-sock-"));
  const socketPath = join(dir, "runtime.sock");
  const calls: RecordedCall[] = [];
  const server: Server = createServer((req, res) => {
    void (async () => {
      const body = await readBody(req);
      const path = req.url ?? "";
      calls.push({ path, body });
      const reply = handler(path, body);
      res.writeHead(reply.status ?? 200, { "Content-Type": "application/json" });
      res.end(JSON.stringify(reply.body));
    })();
  });
  await new Promise<void>((resolve, reject) => {
    server.once("error", reject);
    server.listen(socketPath, () => resolve());
  });
  const previousSocket = process.env.RC_RUNTIME_SOCKET;
  const previousBinary = process.env.RC_RUNTIME_BINARY;
  process.env.RC_RUNTIME_SOCKET = socketPath;
  // Point the CLI binary at a nonexistent path to prove every RPC went over the socket.
  process.env.RC_RUNTIME_BINARY = join(dir, "must-not-be-invoked");
  try {
    await fn(socketPath, calls);
  } finally {
    if (previousSocket === undefined) delete process.env.RC_RUNTIME_SOCKET;
    else process.env.RC_RUNTIME_SOCKET = previousSocket;
    if (previousBinary === undefined) delete process.env.RC_RUNTIME_BINARY;
    else process.env.RC_RUNTIME_BINARY = previousBinary;
    await new Promise<void>((resolve) => server.close(() => resolve()));
    await rm(dir, { recursive: true, force: true });
  }
}

describe("Direct Unix-socket runtime RPC client", () => {
  it("reads admission state over /v1/admission without spawning the CLI", async () => {
    const expected = {
      maxStarting: 4,
      startWindowSeconds: 30,
      ioPressureLimit: 25,
      maxHoldSeconds: 120,
      starting: 1,
      held: 0,
      ioSomeAvg10: 1.5,
      pressureKnown: true,
      overBudget: false,
    };
    await withMockRuntimeSocket(
      () => ({ body: expected }),
      async (_socket, calls) => {
        const state = await readAdmissionState();
        assert.deepEqual(state, expected);
        assert.deepEqual(calls, [{ path: "/v1/admission", body: {} }]);
      },
    );
  });

  it("recovers Firecracker orphans over /v1/recover and propagates HTTP 400 fail-closed", async () => {
    await withMockRuntimeSocket(
      (_path, body) => {
        if ((body.liveAttemptIds as string[]).includes("boom")) {
          return { status: 400, body: { error: "recover failed" } };
        }
        return { body: { exitCode: 0 } };
      },
      async (_socket, calls) => {
        const ok = await recoverFirecrackerOrphans([], ["a1", "a2", "a1"], { platform: "linux" });
        assert.equal(ok, true);
        assert.deepEqual(calls[0], { path: "/v1/recover", body: { liveAttemptIds: ["a1", "a2"] } });

        await assert.rejects(
          recoverFirecrackerOrphans([], ["boom"], { platform: "linux" }),
          /recover failed/,
        );
      },
    );
  });

  it("prunes Image Releases over /v1/images/prune without spawning the CLI", async () => {
    const profile: ProfileSpec = {
      profile: "fc-2",
      executor: "firecracker",
      imageRelease: `ghcr.io/example/img${DIGEST}`,
      vcpus: 2,
      memoryMiB: 4096,
    };
    await withMockRuntimeSocket(
      () => ({ body: { deleted: ["ghcr.io/example/old@sha256:0"] } }),
      async (_socket, calls) => {
        const now = 10_000_000;
        const next = await pruneImageReleases([profile], 0, now);
        assert.equal(next, now);
        assert.deepEqual(calls, [
          { path: "/v1/images/prune", body: { keep: [profile.imageRelease] } },
        ]);
      },
    );
  });

  it("coalesces identical Firecracker egress preflights and calls /v1/prepare + /v1/profiles/remove over socket", async () => {
    await withMockRuntimeSocket(
      (path, body) => {
        if (path === "/v1/preflight") {
          return {
            body: {
              report: {
                isolation: "firecracker-microvm",
                boundary: "guest-kernel",
                checks: [{ name: "kvm-device", passed: true, detail: "/dev/kvm" }],
              },
            },
          };
        }
        if (path === "/v1/prepare") {
          const prof = body.profile as { warmPool?: number };
          return {
            body: {
              warmPool: {
                target: prof.warmPool ?? 0,
                parked: prof.warmPool ?? 0,
                claimed: 0,
                healthy: true,
              },
            },
          };
        }
        return { body: {} };
      },
      async (_socket, calls) => {
        const cache = new Map<string, Promise<PreflightCallResult>>();
        const profiles: ProfileSpec[] = [
          {
            profile: "fc-2",
            executor: "firecracker",
            imageRelease: `ghcr.io/example/img${DIGEST}`,
            vcpus: 2,
            memoryMiB: 4096,
            warmPool: 1,
          },
          {
            profile: "fc-4",
            executor: "firecracker",
            imageRelease: `ghcr.io/example/img${DIGEST}`,
            vcpus: 4,
            memoryMiB: 8192,
            warmPool: 2,
          },
          {
            profile: "fc-allow",
            executor: "firecracker",
            imageRelease: `ghcr.io/example/img${DIGEST}`,
            vcpus: 2,
            memoryMiB: 4096,
            egress: { mode: "allowlist", presets: ["github"], domains: [], cidrs: [] },
          },
        ];

        const results = await Promise.all(
          profiles.map((profile) => prepareProfile(profile, { firecrackerPreflightCache: cache })),
        );
        for (const result of results) {
          assert.equal(result.state, "ready");
        }
        const preflightCalls = calls.filter((c) => c.path === "/v1/preflight");
        const prepareCalls = calls.filter((c) => c.path === "/v1/prepare");
        assert.equal(
          preflightCalls.length,
          2,
          "two public Profiles must coalesce into 1 preflight",
        );
        assert.equal(prepareCalls.length, 3);

        await removePreparedFirecrackerProfile("fc-2");
        assert.deepEqual(calls.at(-1), { path: "/v1/profiles/remove", body: { profile: "fc-2" } });
      },
    );
  });

  it("polls Firecracker Attempt metrics over /v1/metrics directly without spawning a sampler", async () => {
    let sampleCount = 0;
    await withMockRuntimeSocket(
      () => {
        sampleCount += 1;
        return {
          body: {
            found: true,
            live: true,
            snapshot: { samples: sampleCount, cpuPercent: 12.5 },
          },
        };
      },
      async (socketPath, calls) => {
        const uploaded: MetricsReport[] = [];
        const metrics = startAttemptMetrics({
          attemptId: "att-123",
          executor: "firecracker",
          runnerName: "rc-fc-1",
          platform: "linux",
          socketPath,
          reportIntervalMs: 20,
          upload: async (report) => {
            uploaded.push(report);
          },
        });
        await new Promise((resolve) => setTimeout(resolve, 60));
        await metrics.stop();
        assert.ok(
          uploaded.length >= 2,
          `expected periodic + final uploads, got ${uploaded.length}`,
        );
        assert.equal(uploaded.at(-1)?.final, true);
        assert.ok(calls.every((c) => c.path === "/v1/metrics" && c.body.attemptId === "att-123"));
      },
    );
  });

  it("still uploads the final Firecracker metrics snapshot when stop() races socket resolution", async () => {
    await withMockRuntimeSocket(
      () => ({
        body: {
          found: true,
          live: false,
          snapshot: { samples: 1, cpuPercent: 5.0 },
        },
      }),
      async (socketPath, calls) => {
        const uploaded: MetricsReport[] = [];
        const metrics = startAttemptMetrics({
          attemptId: "att-short",
          executor: "firecracker",
          runnerName: "rc-fc-short",
          platform: "linux",
          socketPath,
          reportIntervalMs: 30_000,
          upload: async (report) => {
            uploaded.push(report);
          },
        });
        await metrics.stop();
        assert.equal(uploaded.length, 1);
        assert.equal(uploaded[0]?.final, true);
        assert.equal(calls.length, 1);
        assert.equal(calls[0]?.body.attemptId, "att-short");
      },
    );
  });
});
