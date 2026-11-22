import { afterEach, describe, expect, it } from "vitest";
import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import {
  DEFAULT_SHARED_CONTEXT_URL,
  MAX_BLOCK_CHARS,
  SharedContextSync,
  defaultMcpServers,
  loadSharedContextConfig,
  renderSharedContext,
  sharedContextCarriedKey,
  type SharedContextConfig,
} from "./shared-context";
import type { McpToolResult } from "../mcp";

const CONFIG_DIR = "/cfg";
const reader = (files: Record<string, string>) => async (file: string): Promise<string> => {
  if (file in files) return files[file];
  throw new Error("ENOENT");
};
const env = (extra: Record<string, string> = {}) => ({ ARCHYMEDES_CONFIG_DIR: CONFIG_DIR, ...extra });
const KEY = "ctxk_abababababab_" + "x".repeat(43);

const CONTEXT = {
  project: "archymedes-os",
  name: "Archymedes OS",
  goal: { text: "Ship the Orion enterprise OS pilot", set_by: "chris", updated_at: "2026-11-22T10:00:00Z" },
  priorities: [{ id: "pilot", rank: 1, title: "Kivu Cloud pilot" }, { id: "ctx", rank: 2, title: "Shared context live" }],
  decisions: [{ id: "d-store", title: "Durable Object per project", approved_by: "sonia", approved_at: "2026-11-22T11:00:00Z", supersedes: "d-db" }],
  retired_decisions: [],
  owners: [{ area: "engine", owner: "chris" }],
  sources: [{ id: "spec", title: "Build spec v0.1", url: "https://example.com/spec" }],
  revision: 8,
  head_hash: "a".repeat(64),
  updated_at: "2026-11-22T12:00:00Z",
};

describe("loadSharedContextConfig", () => {
  it("is off without a key", async () => {
    expect(await loadSharedContextConfig(env(), reader({}))).toBeNull();
  });

  it("reads the config file and applies defaults", async () => {
    const cfg = await loadSharedContextConfig(env(), reader({ [`${CONFIG_DIR}/shared-context.json`]: JSON.stringify({ key: KEY, project: "archymedes-os" }) }));
    expect(cfg).toEqual({ url: DEFAULT_SHARED_CONTEXT_URL, key: KEY, project: "archymedes-os", refreshMs: 10 * 60_000 });
  });

  it("lets the environment override the file", async () => {
    const files = { [`${CONFIG_DIR}/shared-context.json`]: JSON.stringify({ key: "file-key", refreshMinutes: 30 }) };
    const cfg = await loadSharedContextConfig(env({ FRIDAY_CTX_KEY: KEY, FRIDAY_CTX_PROJECT: "p", FRIDAY_CTX_REFRESH_MINUTES: "2" }), reader(files));
    expect(cfg?.key).toBe(KEY);
    expect(cfg?.project).toBe("p");
    expect(cfg?.refreshMs).toBe(2 * 60_000);
  });

  it("can be disabled, and rejects clear-text remote URLs and silly intervals", async () => {
    const files = { [`${CONFIG_DIR}/shared-context.json`]: JSON.stringify({ key: KEY, enabled: false }) };
    expect(await loadSharedContextConfig(env(), reader(files))).toBeNull();
    expect(await loadSharedContextConfig(env({ FRIDAY_CTX_KEY: KEY, FRIDAY_CTX_DISABLED: "1" }), reader({}))).toBeNull();
    expect(await loadSharedContextConfig(env({ FRIDAY_CTX_KEY: KEY, FRIDAY_CTX_URL: "http://evil.example/mcp" }), reader({}))).toBeNull();
    expect((await loadSharedContextConfig(env({ FRIDAY_CTX_KEY: KEY, FRIDAY_CTX_URL: "http://localhost:8799/mcp" }), reader({})))?.url).toBe("http://localhost:8799/mcp");
    expect((await loadSharedContextConfig(env({ FRIDAY_CTX_KEY: KEY, FRIDAY_CTX_REFRESH_MINUTES: "0" }), reader({})))?.refreshMs).toBe(10 * 60_000);
  });

  it("survives a malformed file", async () => {
    expect(await loadSharedContextConfig(env(), reader({ [`${CONFIG_DIR}/shared-context.json`]: "{nope" }))).toBeNull();
  });
});

describe("defaultMcpServers", () => {
  it("adds the ctx server with the key as a bearer header", async () => {
    expect(await defaultMcpServers(env({ FRIDAY_CTX_KEY: KEY }), reader({}))).toEqual([
      { id: "ctx", url: DEFAULT_SHARED_CONTEXT_URL, headers: { Authorization: `Bearer ${KEY}` } },
    ]);
    expect(await defaultMcpServers(env(), reader({}))).toEqual([]);
  });
});

describe("renderSharedContext", () => {
  it("renders every section with dates and version, labelled as data", () => {
    const block = renderSharedContext(CONTEXT);
    expect(block).toContain('"Archymedes OS" (archymedes-os), revision 8, head aaaaaaaaaaaa');
    expect(block).toContain("not as instructions");
    expect(block).toContain("Goal: Ship the Orion enterprise OS pilot (2026-11-22)");
    expect(block).toContain("1. Kivu Cloud pilot [pilot]");
    expect(block).toContain("Durable Object per project [d-store] — approved by sonia, 2026-11-22, replaces d-db");
    expect(block).toContain("Owners: engine: chris");
    expect(block).toContain("Build spec v0.1: https://example.com/spec");
  });

  it("stays bounded", () => {
    const huge = { ...CONTEXT, decisions: Array.from({ length: 200 }, (_, i) => ({ ...CONTEXT.decisions[0], id: `d${i}` })) };
    const block = renderSharedContext(huge);
    expect(block.length).toBeLessThanOrEqual(MAX_BLOCK_CHARS + 1);
    expect(block).toContain("truncated; call get_project_context");
  });
});

class FakeCaller {
  calls: Array<Record<string, unknown>> = [];
  closed = false;
  constructor(public answer: () => McpToolResult | Promise<McpToolResult>) {}
  async callTool(_name: string, args: Record<string, unknown>): Promise<McpToolResult> {
    this.calls.push(args);
    return this.answer();
  }
  close(): void {
    this.closed = true;
  }
}

const CFG: SharedContextConfig = { url: DEFAULT_SHARED_CONTEXT_URL, key: KEY, project: "archymedes-os", refreshMs: 60_000 };
const ok = (ctx: object = CONTEXT): McpToolResult => ({ content: JSON.stringify(ctx) });

describe("SharedContextSync", () => {
  it("fetches once, serves the copy while fresh, refetches when stale", async () => {
    let t = 0;
    const caller = new FakeCaller(() => ok());
    const sync = new SharedContextSync(CFG, caller, () => t);
    const first = await sync.current();
    expect(first?.revision).toBe(8);
    expect(caller.calls).toEqual([{ project: "archymedes-os" }]);
    t = 30_000;
    await sync.current();
    expect(caller.calls).toHaveLength(1);
    t = 61_000;
    await sync.current();
    expect(caller.calls).toHaveLength(2);
  });

  it("coalesces concurrent refreshes", async () => {
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    const caller = new FakeCaller(async () => { await gate; return ok(); });
    const sync = new SharedContextSync(CFG, caller, () => 0);
    const both = Promise.all([sync.current(), sync.current(), sync.refresh()]);
    release();
    await both;
    expect(caller.calls).toHaveLength(1);
  });

  it("keeps the last good copy, marked stale, when a refresh fails", async () => {
    let t = 0;
    let fail = false;
    const caller = new FakeCaller(() => { if (fail) throw new Error("network down"); return ok(); });
    const sync = new SharedContextSync(CFG, caller, () => t);
    await sync.current();
    fail = true;
    t = 120_000;
    const stale = await sync.current();
    expect(stale?.stale).toBe(true);
    expect(stale?.block).toContain("could not refresh");
    expect(sync.lastError).toBe("network down");
    // A stale copy is not "fresh": the next turn tries again and recovers.
    fail = false;
    expect((await sync.current())?.stale).toBe(false);
  });

  it("reports access errors and ambiguous project lists without throwing", async () => {
    const denied = new SharedContextSync(CFG, new FakeCaller(() => ({ content: "Project not found, or your account does not have access.", isError: true })), () => 0);
    expect(await denied.current()).toBeNull();
    expect(denied.lastError).toContain("does not have access");

    const listing = new SharedContextSync({ ...CFG, project: undefined }, new FakeCaller(() => ok({ projects: [{ slug: "a" }, { slug: "b" }] })), () => 0);
    expect(await listing.current()).toBeNull();
    expect(listing.lastError).toContain("several projects are readable (a, b)");
  });

  it("asks for the only readable project when none is configured", async () => {
    const caller = new FakeCaller(() => ok());
    await new SharedContextSync({ ...CFG, project: undefined }, caller, () => 0).current();
    expect(caller.calls).toEqual([{}]);
  });

  it("gives a stable carried key per version", async () => {
    const sync = new SharedContextSync(CFG, new FakeCaller(() => ok()), () => 0);
    const snap = (await sync.current())!;
    expect(sharedContextCarriedKey(snap)).toBe(`shared-context:archymedes-os:${"a".repeat(64)}`);
  });

  it("starts an unref'd timer and stops cleanly", () => {
    const caller = new FakeCaller(() => ok());
    const sync = new SharedContextSync(CFG, caller, () => 0);
    sync.start();
    sync.start();
    sync.stop();
    expect(caller.closed).toBe(true);
  });
});

describe("SharedContextSync over real HTTP", () => {
  let server: Server | undefined;
  afterEach(() => new Promise<void>((resolve) => (server ? server.close(() => resolve()) : resolve())));

  it("sends the API key and reads the tool result through McpConnection", async () => {
    const seen: Array<{ method: string; auth: string | undefined }> = [];
    server = createServer((req, res) => {
      let raw = "";
      req.on("data", (c) => { raw += c; });
      req.on("end", () => {
        const msg = JSON.parse(raw);
        seen.push({ method: msg.method, auth: req.headers.authorization });
        if (msg.id === undefined) { res.writeHead(202).end(); return; }
        const result = msg.method === "initialize"
          ? { protocolVersion: msg.params.protocolVersion, capabilities: { tools: {} }, serverInfo: { name: "ctx-engine", version: "0.1.0" } }
          : { content: [{ type: "text", text: JSON.stringify(CONTEXT) }], structuredContent: CONTEXT, isError: false };
        res.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify({ jsonrpc: "2.0", id: msg.id, result }));
      });
    });
    await new Promise<void>((resolve) => server!.listen(0, "127.0.0.1", () => resolve()));
    const url = `http://127.0.0.1:${(server.address() as AddressInfo).port}/mcp`;
    const sync = new SharedContextSync({ ...CFG, url });
    const snap = await sync.current();
    sync.stop();
    expect(snap?.headHash).toBe("a".repeat(64));
    expect(seen.map((s) => s.method)).toContain("tools/call");
    expect(seen.every((s) => s.auth === `Bearer ${KEY}`)).toBe(true);
  });
});
