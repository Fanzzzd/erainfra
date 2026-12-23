import { execa } from "execa";

import { runtimeBinary } from "./dual-env.ts";
import type { ProfileSpec } from "./readiness.js";
import {
  callRuntimeSocket,
  isRuntimeSocket,
  RuntimeSocketError,
  runtimeSocketPath,
} from "./runtime-socket.ts";

const RECOVERY_TIMEOUT_MS = 5 * 60_000;

type RecoveryOptions = {
  platform?: NodeJS.Platform;
  socketAvailable?: (path: string) => Promise<boolean>;
  run?: (
    file: string,
    args: string[],
    options: { input: string; timeout: number },
  ) => Promise<unknown>;
};

/**
 * True only when at least one previously live Attempt/Experiment ID disappeared
 * from the control plane's authoritative live set (shrunk or replaced). Pure
 * additive live-set growth creates no orphans and must not stall claims behind
 * a privileged runtime recovery pass.
 */
export function hasRemovedLiveIds(
  previous: ReadonlySet<string>,
  next: ReadonlySet<string>,
): boolean {
  for (const id of previous) {
    if (!next.has(id)) return true;
  }
  return false;
}

/**
 * Reconciles a Linux Firecracker runtime before the Worker advertises itself
 * or enters the claim loop. The socket is the local capability boundary: all
 * Linux archives carry the CLI, but Docker-only hosts do not run the privileged
 * service, while a provisioned Firecracker host keeps the socket even when its
 * last Profile was removed and old orphan state still needs cleanup.
 */
export async function recoverFirecrackerOrphans(
  profiles: readonly ProfileSpec[],
  liveAttemptIds: Iterable<string>,
  options: RecoveryOptions = {},
) {
  if ((options.platform ?? process.platform) !== "linux") return false;

  const socket = runtimeSocketPath();
  if (!(await (options.socketAvailable ?? isRuntimeSocket)(socket))) return false;

  const live = [...new Set(liveAttemptIds)];
  const binary = runtimeBinary();
  if (options.run !== undefined) {
    await options.run(binary, ["recover"], {
      input: JSON.stringify(live),
      timeout: RECOVERY_TIMEOUT_MS,
    });
  } else {
    try {
      await callRuntimeSocket(socket, "/v1/recover", { liveAttemptIds: live }, RECOVERY_TIMEOUT_MS);
    } catch (error) {
      if (!(error instanceof RuntimeSocketError) || !error.fallbackEligible) throw error;
      await execa(binary, ["recover"], {
        input: JSON.stringify(live),
        timeout: RECOVERY_TIMEOUT_MS,
      });
    }
  }
  const firecrackerProfiles = profiles.filter((profile) => profile.executor === "firecracker");
  console.log(
    `Firecracker recovery: preserved ${live.length} server-live execution(s); ` +
      `${firecrackerProfiles.length} compatible Profile(s) discovered`,
  );
  return true;
}
