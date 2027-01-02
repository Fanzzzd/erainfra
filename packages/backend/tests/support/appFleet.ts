// A fleet of Nodes driven through the operator API and the Node API, with Infra Agents simulated by
// the test. Shared by the deploy pipeline and App namespace suites, so the claim, payload and
// result protocol is written once. Nothing here reaches a network.
import { convexTest } from "convex-test";
import { expect } from "vitest";

import { api, internal } from "../../convex/_generated/api";
import type { Id } from "../../convex/_generated/dataModel";
import schema from "../../convex/schema";
import { newKey, signWithKey } from "./nodeKey";

const modules = import.meta.glob("../../convex/**/*.ts");

type Outcome = "success" | "failure" | "unknown";
type Cmd = { id: Id<"nodeCommands">; idempotencyKey: string; kind: string };

/**
 * Enrolls Nodes and returns what drives Apps onto them: an operator, and an Infra Agent simulated
 * per Node. `shopSpec` is the spec that `deployShop` has the build Node read.
 */
export async function appFleet(shopSpec: string, names = ["node-a", "node-b", "node-c"]) {
  const t = convexTest(schema, modules);
  const owner = await t.run((ctx) => ctx.db.insert("users", { email: "o@x.dev", role: "owner" }));
  const human = t.withIdentity({ subject: `${owner}|session` });
  const nodes: Record<string, { nodeId: Id<"nodes">; credential: string }> = {};
  for (const name of names) nodes[name] = await human.mutation(api.infra.nodes.enroll, { name });
  const admin = (await human.mutation(api.apiTokens.create, { name: "ci", scope: "admin" })).token;

  const beat = async (...which: string[]) => {
    for (const name of which.length ? which : names)
      await t.mutation(internal.infra.nodeState.heartbeat, {
        credential: nodes[name].credential,
        version: "test",
      });
  };
  // Let every scheduled tick and kick run. They sit on real zero-delay timers.
  const settle = () => t.finishAllScheduledFunctions(() => {});
  const nodeApi = (path: string, name: string, data?: unknown) =>
    t.fetch(`/api/v1/nodes/${path}`, {
      method: data === undefined ? "GET" : "POST",
      headers: {
        Authorization: `Bearer ${nodes[name].credential}`,
        "Content-Type": "application/json",
      },
      ...(data === undefined ? {} : { body: JSON.stringify(data) }),
    });
  const operatorApi = (method: string, path: string, token: string, data?: unknown) =>
    t.fetch(`/api/v1/${path}`, {
      method,
      headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
      ...(data === undefined ? {} : { body: JSON.stringify(data) }),
    });
  const pending = async (name: string): Promise<Cmd[]> =>
    (
      await t.query(internal.infra.nodeState.pending, {
        credential: nodes[name].credential,
        cursor: null,
      })
    ).commands;

  /**
   * One poll of a simulated Infra Agent over the real Node HTTP API: claim each unsettled command,
   * fetch its payload, let `decide` say how it went, report. Returns what it saw.
   */
  const infraAgent = async (
    name: string,
    decide: (payload: any, cmd: Cmd) => { outcome: Outcome; spec?: string } = () => ({
      outcome: "success",
    }),
  ) => {
    const seen: Array<{ cmd: Cmd; payload: any }> = [];
    for (const cmd of await pending(name)) {
      const claim = await nodeApi("commands/claim", name, { commandId: cmd.id, owner: name });
      expect(claim.status).toBe(200);
      const { epoch } = (await claim.json()) as { epoch: number };
      const body = { commandId: cmd.id, owner: name, epoch };
      const payload = await nodeApi("commands/payload", name, body);
      expect(payload.status).toBe(200);
      const p = await payload.json();
      seen.push({ cmd, payload: p });
      const result = decide(p, cmd);
      const reported = await nodeApi("commands/result", name, { ...body, ...result });
      expect(reported.status).toBe(200);
    }
    await settle();
    return seen;
  };
  const deployment = (id: string) =>
    t.run(async (ctx) => (await ctx.db.get(id as Id<"appDeployments">))!);
  const upload = async (bytes = "source-tarball") =>
    t.run((ctx) => ctx.storage.store(new Blob([bytes])));
  const startUpload = async (app: string, storageId: string, extra: object = {}) => {
    const res = await operatorApi("POST", "deployments", admin, {
      app,
      upload: storageId,
      buildNode: "node-a",
      node: "node-a",
      ...extra,
    });
    expect(res.status).toBe(202);
    const id = ((await res.json()) as { deployment: { id: string } }).deployment.id;
    await settle();
    return id;
  };

  /** Drive a full deploy of the shop App from an upload to `done`. */
  const deployShop = async () => {
    const id = await startUpload("shop", await upload());
    await infraAgent("node-a", () => ({ outcome: "success", spec: shopSpec }));
    await infraAgent("node-a"); // build web
    await infraAgent("node-a"); // deploy web
    await infraAgent("node-b"); // deploy db
    return id;
  };
  /** Give a Node a proven mesh endpoint, as connect-convex Nodes publish one. Returns its id. */
  const prove = async (name: string) => {
    const key = await newKey();
    const address = { id: key.id, relay_urls: [], direct_addrs: ["127.0.0.1:4433"] };
    const res = await nodeApi("endpoint/challenge", name, { address });
    expect(res.status).toBe(200);
    const { challengeId, message } = (await res.json()) as {
      challengeId: string;
      message: string;
    };
    const published = await nodeApi("endpoint", name, {
      challengeId,
      signature: await signWithKey(key, message),
    });
    expect(published.status).toBe(200);
    return key.id;
  };
  return {
    t,
    human,
    nodes,
    admin,
    beat,
    settle,
    nodeApi,
    operatorApi,
    pending,
    infraAgent,
    deployment,
    upload,
    startUpload,
    deployShop,
    prove,
  };
}
