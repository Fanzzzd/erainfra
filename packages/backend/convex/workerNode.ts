/**
 * The oldest Node.js major a Worker installer accepts on a host: `installScript.ts` (bash) and
 * `installScriptPowerShell.ts` (Windows) interpolate it, and install the official Node.js 22 when
 * the host has nothing this new. The Action Runner Agent's packages set the floor: execa 10 calls
 * `Set.prototype.union`, which Node.js 20 lacks, so an older Node.js stops the Agent at startup.
 * `installScript.test.ts` holds this against the Agent's package-lock.json.
 */
export const MIN_WORKER_NODE_MAJOR = 22;
