// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

import { createServer, type IncomingHttpHeaders, type Server } from "node:http";
import type { AddressInfo } from "node:net";

import { afterAll, afterEach, beforeAll, describe, expect, it } from "vitest";

import { Config } from "../src/config.js";
import { ApiError } from "../src/exceptions.js";
import { NEVER_TIMEOUT, Sandbox } from "../src/index.js";
import { stubCubeEnv } from "./_env.js";

stubCubeEnv();

const SANDBOX_ID = "sb-test-001";
const DOMAIN = "cube.app";
const SANDBOX_DATA = {
  sandboxID: SANDBOX_ID,
  templateID: "tpl-test",
  domain: DOMAIN,
  state: "running",
};

interface RecordedRequest {
  method: string;
  pathname: string;
  url: URL;
  headers: IncomingHttpHeaders;
  body: Buffer;
}

interface MockResponse {
  status?: number;
  json?: unknown;
  text?: string;
  headers?: Record<string, string>;
}

type Handler = (req: RecordedRequest) => MockResponse | Promise<MockResponse>;

let server: Server;
let port: number;
let requests: RecordedRequest[] = [];
let handler: Handler = () => ({ status: 201, json: SANDBOX_DATA });

function setHandler(h: Handler): void {
  handler = h;
}

function makeConfig(): Config {
  return new Config({
    apiUrl: `http://127.0.0.1:${port}`,
    templateId: "tpl-test",
    proxyNodeIp: "127.0.0.1",
    proxyPort: port,
    sandboxDomain: DOMAIN,
  });
}

beforeAll(async () => {
  server = createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", async () => {
      const url = new URL(req.url ?? "/", "http://localhost");
      const record: RecordedRequest = {
        method: req.method ?? "",
        pathname: url.pathname,
        url,
        headers: req.headers,
        body: Buffer.concat(chunks),
      };
      requests.push(record);
      let out: MockResponse;
      try {
        out = await handler(record);
      } catch {
        out = { status: 500, json: { message: "handler threw" } };
      }
      const headers: Record<string, string> = { ...(out.headers ?? {}) };
      let payload = "";
      if (out.text !== undefined) {
        payload = out.text;
      } else if (out.json !== undefined) {
        payload = JSON.stringify(out.json);
        headers["content-type"] ??= "application/json";
      }
      res.writeHead(out.status ?? 200, headers);
      res.end(payload);
    });
  });
  await new Promise<void>((resolve) => server.listen(0, resolve));
  port = (server.address() as AddressInfo).port;
});

afterAll(() => {
  server.close();
});

afterEach(() => {
  requests = [];
});

async function createSandbox(): Promise<Sandbox> {
  setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
  const sb = await Sandbox.create({ config: makeConfig() });
  requests = [];
  return sb;
}

describe("Sandbox.createSnapshot", () => {
  it("round-trips TTL and expiration without changing existing calls", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      expect(JSON.parse(req.body.toString())).toEqual({ name: "ttl", ttlSeconds: 60 });
      return { json: { snapshotID: "snap-ttl", expiresAt: "2030-01-01T00:00:00Z" } };
    });
    const snap = await sb.createSnapshot("ttl", { ttlSeconds: 60 });
    expect(snap.expiresAt).toBe("2030-01-01T00:00:00Z");
    const before = requests.length;
    for (const ttlSeconds of [-1, 1.5, NaN, Infinity, 9_223_372_037]) {
      await expect(sb.createSnapshot(undefined, { ttlSeconds })).rejects.toThrow(RangeError);
    }
    expect(requests.length).toBe(before);
    sb.close();
  });

  it("POSTs a name and parses the SnapshotInfo response", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      expect(req.method).toBe("POST");
      expect(req.pathname).toBe(`/sandboxes/${SANDBOX_ID}/snapshots`);
      expect(JSON.parse(req.body.toString())).toEqual({ name: "snap-1" });
      return { status: 200, json: { snapshotID: "snap-abc", names: ["snap-1"] } };
    });
    const snap = await sb.createSnapshot("snap-1");
    expect(snap.snapshotId).toBe("snap-abc");
    expect(snap.names).toEqual(["snap-1"]);
    sb.close();
  });

  it("sends an empty body when no name is given", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      expect(JSON.parse(req.body.toString())).toEqual({});
      return { status: 200, json: { snapshotID: "snap-noname" } };
    });
    const snap = await sb.createSnapshot();
    expect(snap.snapshotId).toBe("snap-noname");
    expect(snap.names).toEqual([]);
    sb.close();
  });
});

describe("Sandbox.listSnapshots", () => {
  it("forwards query params and reads the next-token header", async () => {
    setHandler((req) => {
      expect(req.pathname).toBe("/snapshots");
      expect(req.url.searchParams.get("sandboxID")).toBe(SANDBOX_ID);
      expect(req.url.searchParams.get("limit")).toBe("10");
      expect(req.url.searchParams.get("nextToken")).toBe("tok-in");
      expect(req.url.searchParams.get("name")).toBe("prod");
      return {
        status: 200,
        json: [{ snapshotID: "s1" }, { snapshotID: "s2", names: ["b"] }],
        headers: { "x-next-token": "tok-out" },
      };
    });
    const { snapshots, nextToken } = await Sandbox.listSnapshots({
      sandboxId: SANDBOX_ID,
      limit: 10,
      nextToken: "tok-in",
      name: "prod",
      config: makeConfig(),
    });
    expect(snapshots.map((s) => s.snapshotId)).toEqual(["s1", "s2"]);
    expect(snapshots[1].names).toEqual(["b"]);
    expect(nextToken).toBe("tok-out");
  });

  it("returns a null next token when the header is absent", async () => {
    setHandler(() => ({ status: 200, json: [] }));
    const { snapshots, nextToken } = await Sandbox.listSnapshots({ config: makeConfig() });
    expect(snapshots).toEqual([]);
    expect(nextToken).toBeNull();
  });
});

describe("Sandbox.deleteSnapshot", () => {
  it("DELETEs the snapshot's template id and returns true", async () => {
    setHandler((req) => {
      expect(req.method).toBe("DELETE");
      expect(req.pathname).toBe("/templates/snap-abc");
      expect(req.url.searchParams.get("snapshot_only")).toBe("true");
      return { status: 204 };
    });
    const deleted = await Sandbox.deleteSnapshot("snap-abc", { config: makeConfig() });
    expect(deleted).toBe(true);
    expect(requests).toHaveLength(1);
  });

  it("percent-encodes the name in the URL path", async () => {
    setHandler((req) => {
      expect(req.pathname).toBe("/templates/team%2Fapp%3Av1%3Fx%23y%2541");
      expect(req.url.searchParams.get("snapshot_only")).toBe("true");
      return { status: 204 };
    });
    expect(await Sandbox.deleteSnapshot("team/app:v1?x#y%41", { config: makeConfig() })).toBe(true);
  });

  it("returns false when the snapshot does not exist", async () => {
    setHandler((req) => {
      expect(req.pathname).toBe("/templates/missing");
      expect(req.url.searchParams.get("snapshot_only")).toBe("true");
      return { status: 404, body: { message: "snapshot missing not found" } };
    });
    const deleted = await Sandbox.deleteSnapshot("missing", { config: makeConfig() });
    expect(deleted).toBe(false);
  });
});

describe("Sandbox.rollback", () => {
  it("POSTs the snapshot id and returns the result body", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      expect(req.method).toBe("POST");
      expect(req.pathname).toBe(`/sandboxes/${SANDBOX_ID}/rollback`);
      expect(JSON.parse(req.body.toString())).toEqual({ snapshotID: "snap-abc" });
      return { status: 200, json: { ok: true } };
    });
    const result = await sb.rollback("snap-abc");
    expect(result.ok).toBe(true);
    sb.close();
  });
});

describe("Sandbox.clone", () => {
  it("snapshots, creates n siblings, then deletes the snapshot", async () => {
    const sb = await createSandbox();
    const createdIds: string[] = [];
    let snapshotDeleted = false;
    setHandler((req) => {
      if (req.method === "POST" && req.pathname.endsWith("/snapshots")) {
        return { status: 200, json: { snapshotID: "snap-clone" } };
      }
      if (req.method === "POST" && req.pathname === "/sandboxes") {
        expect(JSON.parse(req.body.toString()).templateID).toBe("snap-clone");
        const id = `sb-clone-${createdIds.length}`;
        createdIds.push(id);
        return { status: 201, json: { ...SANDBOX_DATA, sandboxID: id } };
      }
      if (req.method === "DELETE" && req.pathname.startsWith("/sandboxes/")) {
        return { status: 204 };
      }
      if (req.method === "DELETE" && req.pathname === "/templates/snap-clone") {
        snapshotDeleted = true;
        return { status: 204 };
      }
      return { status: 500, json: { message: "unexpected" } };
    });

    const clones = await sb.clone(2);
    expect(clones.map((c) => c.sandboxId)).toEqual(["sb-clone-0", "sb-clone-1"]);
    expect(snapshotDeleted).toBe(false);
    await clones[0].kill();
    expect(snapshotDeleted).toBe(false);
    await clones[1].kill();
    expect(snapshotDeleted).toBe(true);
    await clones[1].kill();
    expect(snapshotDeleted).toBe(true);
    clones.forEach((c) => c.close());
    sb.close();
  });

  it("caps in-flight creates at `concurrency`", async () => {
    const sb = await createSandbox();
    let inFlight = 0;
    let maxInFlight = 0;
    let created = 0;
    setHandler(async (req) => {
      if (req.method === "POST" && req.pathname.endsWith("/snapshots")) {
        return { status: 200, json: { snapshotID: "snap-clone" } };
      }
      if (req.method === "POST" && req.pathname === "/sandboxes") {
        inFlight += 1;
        maxInFlight = Math.max(maxInFlight, inFlight);
        await new Promise((r) => setTimeout(r, 50));
        inFlight -= 1;
        return { status: 201, json: { ...SANDBOX_DATA, sandboxID: `sb-clone-${created++}` } };
      }
      if (req.method === "DELETE" && req.pathname === "/templates/snap-clone") {
        return { status: 204 };
      }
      return { status: 500, json: { message: "unexpected" } };
    });

    const clones = await sb.clone(6, { concurrency: 2 });
    expect(clones).toHaveLength(6);
    // Never more than the requested concurrency in flight, but actually parallel.
    expect(maxInFlight).toBeLessThanOrEqual(2);
    expect(maxInFlight).toBeGreaterThan(1);
    clones.forEach((c) => c.close());
    sb.close();
  });

  it("kills successful siblings and rethrows when a create fails", async () => {
    const sb = await createSandbox();
    let createCount = 0;
    const killed: string[] = [];
    let snapshotDeleted = false;
    setHandler((req) => {
      if (req.method === "POST" && req.pathname.endsWith("/snapshots")) {
        return { status: 200, json: { snapshotID: "snap-clone" } };
      }
      if (req.method === "POST" && req.pathname === "/sandboxes") {
        createCount += 1;
        if (createCount === 1) {
          return { status: 201, json: { ...SANDBOX_DATA, sandboxID: "sb-clone-0" } };
        }
        return { status: 500, json: { message: "boom" } };
      }
      if (req.method === "DELETE" && req.pathname.startsWith("/sandboxes/")) {
        killed.push(req.pathname);
        return { status: 500, json: { message: "transient kill failure" } };
      }
      if (req.method === "DELETE" && req.pathname === "/templates/snap-clone") {
        snapshotDeleted = true;
        return { status: 204 };
      }
      return { status: 500, json: { message: "unexpected" } };
    });

    await expect(sb.clone(2)).rejects.toThrow(/boom/);
    expect(killed).toContain("/sandboxes/sb-clone-0");
    expect(snapshotDeleted).toBe(true);
    sb.close();
  });

  it("rejects a non-positive-integer n before creating a snapshot", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      if (req.method === "POST" && req.pathname.endsWith("/snapshots")) {
        return { status: 200, json: { snapshotID: "snap-clone" } };
      }
      if (req.method === "POST" && req.pathname === "/sandboxes") {
        return { status: 201, json: { ...SANDBOX_DATA, sandboxID: "sb-clone-x" } };
      }
      return { status: 204 };
    });
    for (const n of [0, -1, 2.5, NaN, Infinity]) {
      await expect(sb.clone(n)).rejects.toThrow(RangeError);
      await expect(sb.clone(n)).rejects.toThrow(/n must be a positive integer/);
    }
    expect(requests).toHaveLength(0);
    sb.close();
  });

  it("rejects a non-positive-integer concurrency before creating a snapshot", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      if (req.method === "POST" && req.pathname.endsWith("/snapshots")) {
        return { status: 200, json: { snapshotID: "snap-clone" } };
      }
      if (req.method === "POST" && req.pathname === "/sandboxes") {
        return { status: 201, json: { ...SANDBOX_DATA, sandboxID: "sb-clone-x" } };
      }
      return { status: 204 };
    });
    for (const concurrency of [0, -1, 1.5, NaN, Infinity]) {
      await expect(sb.clone(2, { concurrency })).rejects.toThrow(RangeError);
      await expect(sb.clone(2, { concurrency })).rejects.toThrow(
        /concurrency must be a positive integer/,
      );
    }
    expect(requests).toHaveLength(0);
    sb.close();
  });
});

describe("Sandbox.fork", () => {
  const forkPath = `/sandboxes/${SANDBOX_ID}/fork`;

  it("forks one by default, sending count=1", async () => {
    const sb = await createSandbox();
    let requestBody: string | undefined;
    setHandler((req) => {
      if (req.method === "POST" && req.pathname === forkPath) {
        requestBody = req.body.toString();
        return { status: 201, json: [{ sandbox: { ...SANDBOX_DATA, sandboxID: "sb-fork-0" } }] };
      }
      return { status: 500, json: { message: "unexpected" } };
    });

    const forks = await sb.fork();
    expect(forks).toHaveLength(1);
    expect(forks[0]).toBeInstanceOf(Sandbox);
    expect((forks[0] as Sandbox).sandboxId).toBe("sb-fork-0");
    expect(JSON.parse(requestBody ?? "{}")).toEqual({ count: 1 });
    sb.close();
  });

  it("forks count sandboxes and sends count", async () => {
    const sb = await createSandbox();
    let requestBody: string | undefined;
    setHandler((req) => {
      if (req.method === "POST" && req.pathname === forkPath) {
        requestBody = req.body.toString();
        return {
          status: 201,
          json: [0, 1, 2].map((i) => ({ sandbox: { ...SANDBOX_DATA, sandboxID: `sb-fork-${i}` } })),
        };
      }
      return { status: 500, json: { message: "unexpected" } };
    });

    const forks = await sb.fork({ count: 3 });
    expect(forks).toHaveLength(3);
    expect(forks.every((f) => f instanceof Sandbox)).toBe(true);
    expect((forks as Sandbox[]).map((f) => f.sandboxId)).toEqual([
      "sb-fork-0",
      "sb-fork-1",
      "sb-fork-2",
    ]);
    expect(JSON.parse(requestBody ?? "{}")).toEqual({ count: 3 });
    (forks as Sandbox[]).forEach((f) => f.close());
    sb.close();
  });

  it("sends timeoutMs as whole seconds in the fork payload", async () => {
    const sb = await createSandbox();
    let requestBody: string | undefined;
    setHandler((req) => {
      if (req.method === "POST" && req.pathname === forkPath) {
        requestBody = req.body.toString();
        return {
          status: 201,
          json: [0, 1].map((i) => ({ sandbox: { ...SANDBOX_DATA, sandboxID: `sb-fork-t${i}` } })),
        };
      }
      return { status: 500, json: { message: "unexpected" } };
    });
    await sb.fork({ count: 2, timeoutMs: 90_000 });
    expect(JSON.parse(requestBody ?? "{}")).toEqual({ count: 2, timeout: 90 });
    sb.close();
  });

  it("ceils sub-second timeoutMs up to 1s", async () => {
    const sb = await createSandbox();
    let requestBody: string | undefined;
    setHandler((req) => {
      if (req.method === "POST" && req.pathname === forkPath) {
        requestBody = req.body.toString();
        return { status: 201, json: [{ sandbox: { ...SANDBOX_DATA, sandboxID: "sb-fork-t" } }] };
      }
      return { status: 500, json: { message: "unexpected" } };
    });
    await sb.fork({ count: 1, timeoutMs: 1 });
    expect(JSON.parse(requestBody ?? "{}")).toEqual({ count: 1, timeout: 1 });
    sb.close();
  });

  it("omits timeout from the payload when undefined", async () => {
    const sb = await createSandbox();
    let requestBody: string | undefined;
    setHandler((req) => {
      if (req.method === "POST" && req.pathname === forkPath) {
        requestBody = req.body.toString();
        return {
          status: 201,
          json: [0, 1].map((i) => ({ sandbox: { ...SANDBOX_DATA, sandboxID: `sb-fork-0${i}` } })),
        };
      }
      return { status: 500, json: { message: "unexpected" } };
    });
    await sb.fork({ count: 2 });
    expect(JSON.parse(requestBody ?? "{}")).toEqual({ count: 2 });
    sb.close();
  });

  it("rejects invalid timeoutMs", async () => {
    const sb = await createSandbox();
    await expect(sb.fork({ timeoutMs: -5 })).rejects.toThrow(/timeoutMs/);
    await expect(sb.fork({ timeoutMs: NaN })).rejects.toThrow(/timeoutMs/);
    await expect(sb.fork({ timeoutMs: Number.POSITIVE_INFINITY })).rejects.toThrow(/timeoutMs/);
    sb.close();
  });

  it("sends NEVER_TIMEOUT as timeout: -1", async () => {
    const sb = await createSandbox();
    let requestBody: string | undefined;
    setHandler((req) => {
      if (req.method === "POST" && req.pathname === forkPath) {
        requestBody = req.body.toString();
        return {
          status: 201,
          json: [{ sandbox: { ...SANDBOX_DATA, sandboxID: "sb-fork-t" } }],
        };
      }
      return { status: 500, json: { message: "unexpected" } };
    });
    await sb.fork({ count: 1, timeoutMs: NEVER_TIMEOUT });
    expect(JSON.parse(requestBody ?? "{}")).toEqual({ count: 1, timeout: -1 });
    sb.close();
  });

  it("rejects count outside 1..100", async () => {
    const sb = await createSandbox();
    await expect(sb.fork({ count: 0 })).rejects.toThrow(/count must be between 1 and 100/);
    await expect(sb.fork({ count: 101 })).rejects.toThrow(/count must be between 1 and 100/);
    sb.close();
  });

  it("rejects a result array whose length differs from count", async () => {
    const sb = await createSandbox();
    const one = { sandbox: { ...SANDBOX_DATA, sandboxID: "sb-fork-0" } };
    for (const json of [[one], [one, one, one, one]]) {
      setHandler((req) => {
        if (req.method === "POST" && req.pathname === forkPath) {
          return { status: 201, json };
        }
        return { status: 500, json: { message: "unexpected" } };
      });
      await expect(sb.fork({ count: 3 })).rejects.toThrow(/expected 3 results/);
    }
    sb.close();
  });

  it("does not abort a slow fork on the control-plane default timeout", async () => {
    const sb = await createSandbox();
    sb.config.requestTimeoutMs = 100; // tighten the default to prove fork ignores it
    setHandler((req) => {
      if (req.method === "POST" && req.pathname === forkPath) {
        return new Promise((resolve) => {
          setTimeout(
            () =>
              resolve({
                status: 201,
                json: [{ sandbox: { ...SANDBOX_DATA, sandboxID: "sb-fork-0" } }],
              }),
            300,
          );
        });
      }
      return { status: 500, json: { message: "unexpected" } };
    });

    const forks = await sb.fork({});
    expect(forks).toHaveLength(1);
    expect(forks[0]).toBeInstanceOf(Sandbox);
    sb.close();
  });

  it("honors requestTimeoutMs on fork", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      if (req.method === "POST" && req.pathname === forkPath) {
        return new Promise((resolve) => {
          setTimeout(
            () => resolve({ status: 201, json: [{ sandbox: { ...SANDBOX_DATA } }] }),
            300,
          );
        });
      }
      return { status: 500, json: { message: "unexpected" } };
    });

    await expect(sb.fork({ requestTimeoutMs: 100 })).rejects.toThrow();
    sb.close();
  });

  it("keeps successful forks and reports per-fork failures as errors", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      if (req.method === "POST" && req.pathname === forkPath) {
        expect(JSON.parse(req.body.toString()).count).toBe(5);
        return {
          status: 201,
          json: [
            { sandbox: { ...SANDBOX_DATA, sandboxID: "sb-fork-0" } },
            { error: { code: 130409, message: "fork 1 failed" } },
            { sandbox: { ...SANDBOX_DATA, sandboxID: "sb-fork-2" } },
            { sandbox: { ...SANDBOX_DATA, sandboxID: "sb-fork-3" } },
            { error: { code: 130409, message: "fork 4 failed" } },
          ],
        };
      }
      return { status: 500, json: { message: "unexpected" } };
    });

    const forks = await sb.fork({ count: 5 });
    expect(forks).toHaveLength(5);
    const ok = forks.filter((f): f is Sandbox => f instanceof Sandbox);
    const errs = forks.filter((f): f is Error => f instanceof Error);
    expect(ok.map((f) => f.sandboxId)).toEqual(["sb-fork-0", "sb-fork-2", "sb-fork-3"]);
    expect(errs).toHaveLength(2);
    expect(errs[0].message).toMatch(/fork 1 failed/);
    expect(errs[1].message).toMatch(/fork 4 failed/);
    expect((errs[0] as ApiError).retCode).toBe(130409);
    expect((errs[0] as ApiError).statusCode).toBeUndefined();
    ok.forEach((f) => f.close());
    sb.close();
  });

  it("returns all errors when every fork fails", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      if (req.method === "POST" && req.pathname === forkPath) {
        return {
          status: 201,
          json: [0, 1, 2].map(() => ({ error: { code: 130409, message: "boom" } })),
        };
      }
      return { status: 500, json: { message: "unexpected" } };
    });

    const forks = await sb.fork({ count: 3 });
    expect(forks).toHaveLength(3);
    expect(forks.every((f) => f instanceof Error)).toBe(true);
    expect(forks.every((f) => /boom/.test((f as Error).message))).toBe(true);
    sb.close();
  });

  it("raises when the whole fork request fails", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      if (req.method === "POST" && req.pathname === forkPath) {
        return { status: 404, json: { code: 404, message: "sandbox not found" } };
      }
      return { status: 500, json: { message: "unexpected" } };
    });
    await expect(sb.fork({ count: 3 })).rejects.toThrow(/sandbox not found/);
    sb.close();
  });

});

describe("remoteStatus support", () => {
  it("waitSnapshotRemoteReady polls until ready and parses backend/remoteStatus", async () => {
    let polls = 0;
    setHandler((req) => {
      if (req.method === "GET" && req.pathname === "/snapshots") {
        expect(req.url.searchParams.get("name")).toBe("snap-remote-1");
        polls += 1;
        return {
          status: 200,
          json: [
            {
              snapshotID: "snap-remote-1",
              backend: "cubestor",
              remoteStatus: polls >= 2 ? "ready" : "uploading",
            },
          ],
        };
      }
      return { status: 500, json: { message: "unexpected" } };
    });

    const snap = await Sandbox.waitSnapshotRemoteReady("snap-remote-1", {
      timeoutMs: 5000,
      pollIntervalMs: 10,
      config: makeConfig(),
    });
    expect(snap.snapshotId).toBe("snap-remote-1");
    expect(snap.backend).toBe("cubestor");
    expect(snap.remoteStatus).toBe("ready");
    expect(snap.isRemoteReady).toBe(true);
    expect(polls).toBe(2);
  });

  it("getSnapshot returns metadata and waitSnapshotRemoteReady throws when remoteStatus is absent", async () => {
    setHandler((req) => {
      if (req.method === "GET" && req.pathname === "/snapshots") {
        return { status: 200, json: [{ snapshotID: "snap-local", backend: "xfs" }] };
      }
      return { status: 500, json: { message: "unexpected" } };
    });
    const snap = await Sandbox.getSnapshot("snap-local", { config: makeConfig() });
    expect(snap?.backend).toBe("xfs");
    expect(snap?.isRemoteReady).toBe(false);
    await expect(
      Sandbox.waitSnapshotRemoteReady("snap-local", {
        timeoutMs: 1000,
        pollIntervalMs: 10,
        config: makeConfig(),
      }),
    ).rejects.toThrow(/no remoteStatus/);
  });

  it("waitSnapshotRemoteReady throws on failed status", async () => {
    setHandler((req) => {
      if (req.method === "GET" && req.pathname === "/snapshots") {
        return {
          status: 200,
          json: [{ snapshotID: "snap-fail", backend: "cubestor", remoteStatus: "failed" }],
        };
      }
      return { status: 500, json: { message: "unexpected" } };
    });
    await expect(
      Sandbox.waitSnapshotRemoteReady("snap-fail", {
        timeoutMs: 2000,
        pollIntervalMs: 10,
        config: makeConfig(),
      }),
    ).rejects.toThrow(/remote upload failed/);
  });

  it("waitPauseRemoteReady polls pausing -> paused(uploading) -> paused(ready)", async () => {
    const sb = await createSandbox();
    let polls = 0;
    setHandler((req) => {
      if (req.method === "GET" && req.pathname === `/sandboxes/${SANDBOX_ID}`) {
        polls += 1;
        if (polls === 1) {
          return { status: 200, json: { ...SANDBOX_DATA, state: "pausing" } };
        }
        if (polls === 2) {
          return {
            status: 200,
            json: {
              ...SANDBOX_DATA,
              state: "paused",
              backend: "cubestor",
              pauseSnapshotID: "snap-p1",
              pauseRemoteStatus: "uploading",
            },
          };
        }
        return {
          status: 200,
          json: {
            ...SANDBOX_DATA,
            state: "paused",
            backend: "cubestor",
            pauseSnapshotID: "snap-p1",
            pauseRemoteStatus: "ready",
          },
        };
      }
      return { status: 500, json: { message: "unexpected" } };
    });

    const info = await sb.waitPauseRemoteReady({ timeoutMs: 5000, intervalMs: 10 });
    expect(polls).toBe(3);
    expect(info.pauseRemoteStatus).toBe("ready");
    expect(info.pauseSnapshotID).toBe("snap-p1");
    sb.close();
  });

  it("waitPauseRemoteReady throws when pauseRemoteStatus is absent or failed", async () => {
    const sb = await createSandbox();
    setHandler(() => ({
      status: 200,
      json: { ...SANDBOX_DATA, state: "paused", backend: "xfs" },
    }));
    await expect(sb.waitPauseRemoteReady({ timeoutMs: 1000, intervalMs: 10 })).rejects.toThrow(
      /without pauseRemoteStatus/,
    );

    setHandler(() => ({
      status: 200,
      json: {
        ...SANDBOX_DATA,
        state: "paused",
        backend: "cubestor",
        pauseSnapshotID: "snap-p-fail",
        pauseRemoteStatus: "failed",
      },
    }));
    await expect(sb.waitPauseRemoteReady({ timeoutMs: 1000, intervalMs: 10 })).rejects.toThrow(
      /pause remote upload failed \(pauseSnapshotID=snap-p-fail\)/,
    );

    setHandler(() => ({
      status: 200,
      json: { ...SANDBOX_DATA, state: "pausing" },
    }));
    await expect(sb.waitPauseRemoteReady({ timeoutMs: 25, intervalMs: 10 })).rejects.toThrow(
      /last status: pausing/,
    );

    requests = [];
    expect(await Sandbox.getSnapshot("   ", { config: makeConfig() })).toBeNull();
    expect(requests).toHaveLength(0);
    sb.close();
  });
});
