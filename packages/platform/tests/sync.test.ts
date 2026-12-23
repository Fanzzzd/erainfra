// Convex's own ConvexClient, connected to a SyncSession through an in-process WebSocket. If these
// pass, the dashboard and the Action Runner Agent can use the Cloudflare platform unmodified.

import { ConvexClient } from "convex/browser";
import {
  actionGeneric,
  defineSchema,
  defineTable,
  makeFunctionReference,
  mutationGeneric,
  queryGeneric,
} from "convex/server";
import { ConvexError, v } from "convex/values";
import { afterEach, describe, expect, test } from "vitest";

import { Runtime } from "../src/runtime/runtime.ts";
import { schemaInfo } from "../src/store/store.ts";
import { SyncServer, type SyncSession } from "../src/sync/session.ts";
import { nodeSql } from "../src/testing/nodeSql.ts";

const schema = defineSchema({
  notes: defineTable({
    text: v.string(),
    group: v.optional(v.string()),
    targetId: v.optional(v.id("notes")),
  }).index("by_group", ["group"]),
  other: defineTable({ n: v.number() }),
});

let listRuns = 0;
const groupRuns = new Map<string, number>();
const getRuns = new Map<string, number>();
let followRuns = 0;
const modules = {
  notes: {
    list: queryGeneric({
      args: {},
      handler: async (ctx) => {
        listRuns++;
        return (await ctx.db.query("notes").collect()).map((n) => n.text);
      },
    }),
    byGroup: queryGeneric({
      args: { group: v.string() },
      handler: async (ctx, { group }) => {
        groupRuns.set(group, (groupRuns.get(group) ?? 0) + 1);
        return (
          await ctx.db
            .query("notes")
            .withIndex("by_group", (q) => q.eq("group", group))
            .collect()
        ).map((n) => n.text);
      },
    }),
    byId: queryGeneric({
      args: { id: v.id("notes") },
      handler: async (ctx, { id }) => {
        getRuns.set(id, (getRuns.get(id) ?? 0) + 1);
        return (await ctx.db.get(id))?.text ?? null;
      },
    }),
    followTarget: queryGeneric({
      args: { pointerId: v.id("notes") },
      handler: async (ctx, { pointerId }) => {
        followRuns++;
        const pointer = await ctx.db.get(pointerId);
        if (!pointer?.targetId) return null;
        return (await ctx.db.get(pointer.targetId))?.text ?? null;
      },
    }),
    whoami: queryGeneric({
      args: {},
      handler: async (ctx) => (await ctx.auth.getUserIdentity())?.subject ?? null,
    }),
    failing: queryGeneric({
      args: {},
      handler: async () => {
        throw new ConvexError({ code: "nope" });
      },
    }),
    add: mutationGeneric({
      args: { text: v.string(), group: v.optional(v.string()) },
      handler: async (ctx, { text, group }) =>
        ctx.db.insert("notes", group === undefined ? { text } : { text, group }),
    }),
    patchNote: mutationGeneric({
      args: {
        id: v.id("notes"),
        text: v.optional(v.string()),
        group: v.optional(v.string()),
        targetId: v.optional(v.id("notes")),
      },
      handler: async (ctx, { id, text, group, targetId }) => {
        const patch: Record<string, string> = {};
        if (text !== undefined) patch.text = text;
        if (group !== undefined) patch.group = group;
        if (targetId !== undefined) patch.targetId = targetId;
        await ctx.db.patch(id, patch);
      },
    }),
    removeNote: mutationGeneric({
      args: { id: v.id("notes") },
      handler: async (ctx, { id }) => {
        await ctx.db.delete(id);
      },
    }),
    addOther: mutationGeneric({
      args: {},
      handler: async (ctx) => {
        await ctx.db.insert("other", { n: 1 });
      },
    }),
    noop: mutationGeneric({ args: {}, handler: async () => "nothing written" }),
    echo: actionGeneric({ args: { x: v.number() }, handler: async (_ctx, { x }) => x * 2 }),
  },
};

// Typed loosely: these tests check the wire protocol, not the generated API types.
const ref = <T extends "query" | "mutation" | "action">(_kind: T, name: string) =>
  makeFunctionReference<T, Record<string, unknown>, never>(name);

// A WebSocket whose other end is a SyncSession in the same process.
function socketClass(server: SyncServer, connections: SyncSession[]) {
  return class FakeWebSocket {
    static readonly CONNECTING = 0;
    static readonly OPEN = 1;
    static readonly CLOSING = 2;
    static readonly CLOSED = 3;
    readyState = 0;
    onopen: (() => void) | null = null;
    onmessage: ((e: { data: string }) => void) | null = null;
    onclose: ((e: { code: number; reason: string }) => void) | null = null;
    onerror: ((e: unknown) => void) | null = null;
    private readonly session: SyncSession;

    constructor(_url: string) {
      this.session = server.connect({
        send: (data) => setTimeout(() => this.onmessage?.({ data })),
        close: (code = 1000, reason = "") => this.finish(code, reason),
      });
      connections.push(this.session);
      setTimeout(() => {
        this.readyState = 1;
        this.onopen?.();
      });
    }

    send(data: string) {
      void this.session.receive(data);
    }

    close() {
      this.finish(1000, "");
    }

    private finish(code: number, reason: string) {
      if (this.readyState === 3) return;
      this.readyState = 3;
      this.session.close();
      setTimeout(() => this.onclose?.({ code, reason }));
    }
  };
}

const clients: ConvexClient[] = [];
afterEach(async () => {
  await Promise.all(clients.splice(0).map((c) => c.close()));
});

function setup(verify: SyncServer["verify"] = null) {
  const runtime = new Runtime({ modules, schema: schemaInfo(schema), sql: nodeSql() });
  const server = new SyncServer(runtime, verify);
  const connections: SyncSession[] = [];
  const client = new ConvexClient("https://cp.example", {
    webSocketConstructor: socketClass(server, connections) as never,
    unsavedChangesWarning: false,
  });
  clients.push(client);
  return { runtime, server, client, connections };
}

// Resolves with the first value from `onUpdate` that satisfies `ok`.
function nextValue<T>(
  client: ConvexClient,
  name: string,
  ok: (value: T) => boolean = () => true,
  args: Record<string, unknown> = {},
): Promise<T> {
  return new Promise((resolve, reject) => {
    const unsubscribe = client.onUpdate(
      ref("query", name),
      args,
      (value: T) => {
        if (!ok(value)) return;
        unsubscribe();
        resolve(value);
      },
      reject,
    );
  });
}

describe("the sync protocol with Convex's ConvexClient", () => {
  test("a subscription sees its first value, then a mutation's write", async () => {
    const { client } = setup();
    const seen: string[][] = [];
    client.onUpdate(ref("query", "notes:list"), {}, (value: string[]) => seen.push(value));
    await nextValue<string[]>(client, "notes:list");
    const id = await client.mutation(ref("mutation", "notes:add"), { text: "hello" });
    expect(typeof id).toBe("string");
    await nextValue<string[]>(client, "notes:list", (value) => value.length === 1);
    expect(seen.at(-1)).toEqual(["hello"]);
  });

  test("a write from another client reaches this one", async () => {
    const { client, server } = setup();
    const other = new ConvexClient("https://cp.example", {
      webSocketConstructor: socketClass(server, []) as never,
      unsavedChangesWarning: false,
    });
    clients.push(other);
    await nextValue<string[]>(client, "notes:list");
    await other.mutation(ref("mutation", "notes:add"), { text: "from other" });
    expect(await nextValue<string[]>(client, "notes:list", (value) => value.length === 1)).toEqual([
      "from other",
    ]);
  });

  test("a write to a table the query did not read does not re-run it", async () => {
    const { client } = setup();
    client.onUpdate(ref("query", "notes:list"), {}, () => {});
    await nextValue<string[]>(client, "notes:list");
    const before = listRuns;
    await client.mutation(ref("mutation", "notes:addOther"), {});
    await client.mutation(ref("mutation", "notes:add"), { text: "x" });
    await nextValue<string[]>(client, "notes:list", (value) => value.length === 1);
    expect(listRuns - before).toBe(1);
  });

  test("a mutation that writes nothing still resolves", async () => {
    const { client } = setup();
    expect(await client.mutation(ref("mutation", "notes:noop"), {})).toBe("nothing written");
  });

  test("an action returns its result", async () => {
    const { client } = setup();
    expect(await client.action(ref("action", "notes:echo"), { x: 21 })).toBe(42);
  });

  test("a failing query reports its ConvexError data", async () => {
    const { client } = setup();
    const err = await nextValue(client, "notes:failing").catch((e: unknown) => e);
    expect((err as ConvexError<{ code: string }>).data).toEqual({ code: "nope" });
  });

  test("a failing mutation rejects with the validator's message", async () => {
    const { client } = setup();
    await expect(client.mutation(ref("mutation", "notes:add"), { text: 1 })).rejects.toThrow(
      /ArgumentValidationError/,
    );
  });

  test("a verified token sets the identity and confirms auth", async () => {
    const { client } = setup(async (token) => {
      if (token !== "good") throw new Error("Invalid JWT");
      return { issuer: "https://cp.example", subject: "user1", tokenIdentifier: "x|user1" };
    });
    const authed = new Promise<boolean>((resolve) => {
      client.setAuth(async () => "good", resolve);
    });
    expect(await authed).toBe(true);
    expect(await nextValue<string | null>(client, "notes:whoami", (value) => value !== null)).toBe(
      "user1",
    );
  });

  test("a rejected token reports signed out", async () => {
    const { client } = setup(async () => {
      throw new Error("Invalid JWT");
    });
    const authed = new Promise<boolean>((resolve) => {
      client.setAuth(async () => "bad", resolve);
    });
    expect(await authed).toBe(false);
  });

  test("a closed connection leaves the server", async () => {
    const { client, server } = setup();
    await nextValue<string[]>(client, "notes:list");
    expect(server.size).toBe(1);
    await client.close();
    clients.length = 0;
    expect(server.size).toBe(0);
  });

  test("range-scoped invalidation skips disjoint index ranges and tracks cross-range moves", async () => {
    const { client } = setup();
    groupRuns.clear();
    client.onUpdate(ref("query", "notes:byGroup"), { group: "a" }, () => {});
    client.onUpdate(ref("query", "notes:byGroup"), { group: "b" }, () => {});
    await nextValue<string[]>(client, "notes:byGroup", () => true, { group: "a" });
    await nextValue<string[]>(client, "notes:byGroup", () => true, { group: "b" });

    const aRunsBefore = groupRuns.get("a") ?? 0;
    const bRunsBefore = groupRuns.get("b") ?? 0;

    // Insert into group "b": only "b" re-runs, never "a".
    const idB = (await client.mutation(ref("mutation", "notes:add"), {
      text: "b1",
      group: "b",
    })) as string;
    await nextValue<string[]>(client, "notes:byGroup", (value) => value.includes("b1"), {
      group: "b",
    });
    expect(groupRuns.get("a") ?? 0).toBe(aRunsBefore);
    expect((groupRuns.get("b") ?? 0) - bRunsBefore).toBeGreaterThanOrEqual(1);

    // Patch non-indexed field `text` on doc in group "b": still re-runs "b", not "a".
    const aRunsBeforePatch = groupRuns.get("a") ?? 0;
    await client.mutation(ref("mutation", "notes:patchNote"), { id: idB, text: "b1-edited" });
    await nextValue<string[]>(client, "notes:byGroup", (value) => value.includes("b1-edited"), {
      group: "b",
    });
    expect(groupRuns.get("a") ?? 0).toBe(aRunsBeforePatch);

    // Move doc from group "b" to group "a": BOTH ranges must update (oldKey and newKey).
    await client.mutation(ref("mutation", "notes:patchNote"), { id: idB, group: "a" });
    expect(
      await nextValue<string[]>(client, "notes:byGroup", (value) => value.includes("b1-edited"), {
        group: "a",
      }),
    ).toEqual(["b1-edited"]);
    expect(
      await nextValue<string[]>(client, "notes:byGroup", (value) => value.length === 0, {
        group: "b",
      }),
    ).toEqual([]);
  });

  test("point-get invalidation skips writes to other IDs in the same table", async () => {
    const { client } = setup();
    getRuns.clear();
    const idA = (await client.mutation(ref("mutation", "notes:add"), { text: "alpha" })) as string;
    const idB = (await client.mutation(ref("mutation", "notes:add"), { text: "beta" })) as string;

    client.onUpdate(ref("query", "notes:byId"), { id: idA }, () => {});
    client.onUpdate(ref("query", "notes:byId"), { id: idB }, () => {});
    expect(
      await nextValue<string | null>(client, "notes:byId", (value) => value === "alpha", {
        id: idA,
      }),
    ).toBe("alpha");
    expect(
      await nextValue<string | null>(client, "notes:byId", (value) => value === "beta", {
        id: idB,
      }),
    ).toBe("beta");

    const aRunsBefore = getRuns.get(idA) ?? 0;
    // Patching idB must not re-run the idA subscription.
    await client.mutation(ref("mutation", "notes:patchNote"), { id: idB, text: "beta-2" });
    expect(
      await nextValue<string | null>(client, "notes:byId", (value) => value === "beta-2", {
        id: idB,
      }),
    ).toBe("beta-2");
    expect(getRuns.get(idA) ?? 0).toBe(aRunsBefore);

    // Deleting idA must re-run idA and deliver null.
    await client.mutation(ref("mutation", "notes:removeNote"), { id: idA });
    expect(
      await nextValue<string | null>(client, "notes:byId", (value) => value === null, { id: idA }),
    ).toBeNull();
  });

  test("dynamic read-set updates re-index subscriptions and disconnect releases all buckets", async () => {
    const { client, server } = setup();
    followRuns = 0;

    const targetA = (await client.mutation(ref("mutation", "notes:add"), { text: "A" })) as string;
    const targetB = (await client.mutation(ref("mutation", "notes:add"), { text: "B" })) as string;
    const pointer = (await client.mutation(ref("mutation", "notes:add"), {
      text: "ptr",
    })) as string;
    await client.mutation(ref("mutation", "notes:patchNote"), { id: pointer, targetId: targetA });

    const unsub = client.onUpdate(
      ref("query", "notes:followTarget"),
      { pointerId: pointer },
      () => {},
    );
    expect(
      await nextValue<string | null>(client, "notes:followTarget", (value) => value === "A", {
        pointerId: pointer,
      }),
    ).toBe("A");
    expect(server.subscriptionStats().docIds).toBe(2); // pointer + targetA

    // Re-point from targetA to targetB: read set must drop targetA and track targetB.
    await client.mutation(ref("mutation", "notes:patchNote"), { id: pointer, targetId: targetB });
    expect(
      await nextValue<string | null>(client, "notes:followTarget", (value) => value === "B", {
        pointerId: pointer,
      }),
    ).toBe("B");
    expect(server.subscriptionStats().docIds).toBe(2); // pointer + targetB

    // Mutating old targetA must no longer re-run followTarget.
    const runsAfterRepoint = followRuns;
    await client.mutation(ref("mutation", "notes:patchNote"), { id: targetA, text: "A-ignored" });
    expect(followRuns).toBe(runsAfterRepoint);

    // Mutating new targetB immediately re-runs followTarget.
    await client.mutation(ref("mutation", "notes:patchNote"), { id: targetB, text: "B-updated" });
    expect(
      await nextValue<string | null>(
        client,
        "notes:followTarget",
        (value) => value === "B-updated",
        { pointerId: pointer },
      ),
    ).toBe("B-updated");

    // Unsubscribing and closing the client leaves zero entries in every bucket.
    unsub();
    await client.close();
    clients.length = 0;
    expect(server.size).toBe(0);
    expect(server.subscriptionStats()).toEqual({
      entries: 0,
      docIds: 0,
      exactIndexKeys: 0,
      indexRanges: 0,
      tableScans: 0,
      trackedIndexes: 0,
    });
  });
});
