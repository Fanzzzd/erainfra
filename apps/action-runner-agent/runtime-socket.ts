import { stat } from "node:fs/promises";
import { request as httpRequest } from "node:http";
import { tmpdir } from "node:os";
import { resolve } from "node:path";

import { dualEnv } from "./dual-env.ts";

/**
 * Direct client for the privileged Firecracker runtime's Unix domain socket
 * (`/run/runner-center/runtime.sock`).
 *
 * The Go CLI (`runner-center-runtime`) is a thin wrapper over these exact
 * `/v1/*` JSON-over-HTTP endpoints (apps/runtime/internal/runtimeapi/api.go).
 * Calling the socket directly from Node avoids spawning a Go process on every
 * heartbeat, readiness refresh, orphan recovery, image prune, and metrics poll,
 * while falling back to the CLI when the socket is absent or tests mock
 * `RC_RUNTIME_BINARY`.
 */
export const DEFAULT_RUNTIME_SOCKET = "/run/runner-center/runtime.sock";

const MAX_RESPONSE_BYTES = 2 << 20;

const FALLBACK_CODES = new Set(["ENOENT", "ENOTDIR", "ECONNREFUSED"]);

export class RuntimeSocketError extends Error {
  readonly fallbackEligible: boolean;
  readonly statusCode?: number;

  constructor(message: string, options: { fallbackEligible: boolean; statusCode?: number }) {
    super(message);
    this.name = "RuntimeSocketError";
    this.fallbackEligible = options.fallbackEligible;
    this.statusCode = options.statusCode;
  }
}

export function runtimeSocketPath(env: NodeJS.ProcessEnv = process.env): string {
  return dualEnv("RC_RUNTIME_SOCKET", env)?.trim() || DEFAULT_RUNTIME_SOCKET;
}

export async function isRuntimeSocket(path: string): Promise<boolean> {
  try {
    return (await stat(path)).isSocket();
  } catch (error) {
    const code = (error as NodeJS.ErrnoException).code;
    if (code === "ENOENT" || code === "ENOTDIR") return false;
    throw error;
  }
}

function isTempMockBinary(env: NodeJS.ProcessEnv): boolean {
  const configured = dualEnv("RC_RUNTIME_BINARY", env)?.trim();
  if (!configured) return false;
  const resolved = resolve(configured);
  const tempRoot = resolve(tmpdir());
  return resolved === tempRoot || resolved.startsWith(`${tempRoot}/`);
}

/**
 * Returns the runtime Unix socket path when direct RPC should be used, or
 * undefined when callers should fall back to invoking the CLI binary.
 */
export async function resolveRuntimeSocket(
  env: NodeJS.ProcessEnv = process.env,
): Promise<string | undefined> {
  const explicitSocket = dualEnv("RC_RUNTIME_SOCKET", env)?.trim();
  if (explicitSocket) {
    return (await isRuntimeSocket(explicitSocket)) ? explicitSocket : undefined;
  }
  if (isTempMockBinary(env)) return undefined;
  return (await isRuntimeSocket(DEFAULT_RUNTIME_SOCKET)) ? DEFAULT_RUNTIME_SOCKET : undefined;
}

/**
 * Sends a single JSON POST request to the privileged runtime over its Unix
 * domain socket. Uses a non-pooled socket per call (connect latency is ~30us
 * on a local Unix socket) so idle handles never keep the event loop alive.
 */
export function callRuntimeSocket<TResponse>(
  socketPath: string,
  path: string,
  input: unknown,
  timeoutMs: number,
): Promise<TResponse> {
  const payload = Buffer.from(JSON.stringify(input), "utf8");

  return new Promise<TResponse>((resolvePromise, rejectPromise) => {
    let settled = false;
    const finish = (error: Error | null, value?: TResponse) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      if (error !== null) rejectPromise(error);
      else resolvePromise(value as TResponse);
    };

    const req = httpRequest(
      {
        socketPath,
        path,
        method: "POST",
        agent: false,
        headers: {
          Host: "runner-center.local",
          "Content-Type": "application/json",
          "Content-Length": payload.byteLength,
        },
      },
      (res) => {
        const chunks: Buffer[] = [];
        let totalBytes = 0;

        res.on("data", (chunk: Buffer) => {
          totalBytes += chunk.byteLength;
          if (totalBytes > MAX_RESPONSE_BYTES) {
            res.destroy();
            finish(
              new RuntimeSocketError("runtime response exceeded 2 MiB", {
                fallbackEligible: false,
              }),
            );
            return;
          }
          chunks.push(chunk);
        });

        res.on("error", (error) => {
          finish(
            new RuntimeSocketError(`read runtime response: ${error.message}`, {
              fallbackEligible: false,
            }),
          );
        });

        res.on("end", () => {
          if (settled) return;
          const status = res.statusCode ?? 500;
          const raw = Buffer.concat(chunks).toString("utf8").trim();
          let parsed: unknown = {};
          if (raw !== "") {
            try {
              parsed = JSON.parse(raw);
            } catch (error) {
              finish(
                new RuntimeSocketError(
                  `decode runtime response: ${error instanceof Error ? error.message : String(error)}`,
                  { fallbackEligible: false, statusCode: status },
                ),
              );
              return;
            }
          }
          if (status < 200 || status >= 300) {
            const errField =
              typeof parsed === "object" && parsed !== null && "error" in parsed
                ? (parsed as { error?: unknown }).error
                : undefined;
            const message =
              typeof errField === "string" && errField !== ""
                ? errField
                : `runtime returned HTTP ${status}`;
            finish(
              new RuntimeSocketError(message, { fallbackEligible: false, statusCode: status }),
            );
            return;
          }
          finish(null, parsed as TResponse);
        });
      },
    );

    const timer = setTimeout(() => {
      req.destroy();
      finish(
        new RuntimeSocketError(`runtime socket ${path} timed out after ${timeoutMs} ms`, {
          fallbackEligible: false,
        }),
      );
    }, timeoutMs);

    req.on("error", (error: NodeJS.ErrnoException) => {
      const code = error.code ?? "";
      finish(
        new RuntimeSocketError(`call privileged runtime: ${error.message}`, {
          fallbackEligible: FALLBACK_CODES.has(code),
        }),
      );
    });

    req.end(payload);
  });
}
