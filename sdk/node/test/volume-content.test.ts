// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

import { once } from "node:events";
import { createServer, type Server, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";

import { afterAll, beforeAll, beforeEach, describe, expect, it, onTestFinished, vi } from "vitest";

import {
  AuthenticationException,
  Config,
  Volume,
  VolumeException,
  VolumeFileType,
  VolumeNotFoundError,
  VolumeNotFoundException,
  VolumePathNotFoundException,
} from "../src/index.js";
import { stubCubeEnv } from "./_env.js";

stubCubeEnv();

const PREFIX = "volumes/vol/";
const MODIFIED = 1_700_000_000;
const DEFAULTED = new Set(["mode", "uid", "gid", "atime", "ctime"]);

type FakeObject = { data: Buffer; meta: Record<string, string> };
type SignRequest = { op: string; path: string; recursive?: boolean; continuation?: string };

const escapeXml = (s: string): string =>
  s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;").replace(/'/g, "&apos;");

async function readStreamBytes(stream: ReadableStream<Uint8Array>): Promise<Buffer> {
  const chunks: Uint8Array[] = [];
  for await (const chunk of stream) chunks.push(chunk);
  return Buffer.concat(chunks);
}

function send(res: ServerResponse, method: string | undefined, status: number, body: string | Buffer, headers: Record<string, string> = {}): void {
  const buf = typeof body === "string" ? Buffer.from(body) : body;
  res.writeHead(status, { "Content-Length": String(buf.length), ...headers });
  res.end(method === "HEAD" ? undefined : buf);
}

let server: Server;
let port: number;
let objects: Record<string, FakeObject> = {};
let signed: SignRequest[] = [];
let signStatus = 200;
let storeStatus = 200;
let emptyPages: false | "increment" | "repeat" = false;
let overrideHost: string | null = null;
let storeAuthHeaders: string[] = [];

const makeConfig = (): Config => new Config({ apiUrl: `http://127.0.0.1:${port}`, apiKey: "secret-cube-key" });
const makeVol = (): Volume => new Volume("vol", "vol", "", makeConfig());

beforeAll(async () => {
  server = createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c) => chunks.push(c as Buffer));
    req.on("end", () => {
      const url = new URL(req.url ?? "/", `http://${req.headers.host}`);

      if (req.method === "POST" && url.pathname.endsWith("/content-url")) {
        const body = JSON.parse(Buffer.concat(chunks).toString("utf-8")) as SignRequest;
        signed.push(body);
        if (signStatus !== 200) {
          return send(res, req.method, signStatus, JSON.stringify({ code: signStatus, message: "nope" }), { "Content-Type": "application/json" });
        }
        const rel = body.path.replace(/^\/+|\/+$/g, "");
        const key = PREFIX + rel;
        const base = `http://${overrideHost ?? req.headers.host}/bucket`;
        const listing = (prefix: string, maxKeys: string): string => {
          const q = new URLSearchParams({ "list-type": "2", prefix, "max-keys": maxKeys });
          if (!body.recursive) q.set("delimiter", "/");
          if (body.continuation) q.set("continuation-token", body.continuation);
          return `${base}?${q.toString()}&X-Amz-Signature=sig`;
        };
        const obj = (k: string): string => `${base}/${k.split("/").map(encodeURIComponent).join("/")}?X-Amz-Signature=sig`;
        const resp: Record<string, unknown> = { expiresAt: MODIFIED * 2 };
        if (body.op === "read") {
          resp.urls = { file: obj(key) };
        } else if (body.op === "stat") {
          resp.urls = !rel ? { dir: obj(PREFIX) } : { file: obj(key), dir: obj(`${key}/`), list: listing(`${key}/`, "1") };
        } else {
          const prefix = rel ? `${key}/` : PREFIX;
          resp.prefix = prefix;
          resp.urls = { list: listing(prefix, "2") };
        }
        return send(res, req.method, 200, JSON.stringify(resp), { "Content-Type": "application/json" });
      }

      if (req.method === "GET" && url.pathname === "/volumes") {
        return send(res, req.method, 200, JSON.stringify([{ volumeID: "vol", name: "vol" }]), { "Content-Type": "application/json" });
      }
      if (req.method === "GET" && url.pathname === "/volumes/vol") {
        return send(res, req.method, 200, JSON.stringify({ volumeID: "vol", name: "vol", token: "tok-123" }), { "Content-Type": "application/json" });
      }

      if (req.headers.authorization) storeAuthHeaders.push(req.headers.authorization);
      if (storeStatus !== 200) {
        return send(res, req.method, storeStatus, "<Error><Message>Request has expired</Message></Error>");
      }
      if (url.pathname.endsWith("/truncated.bin")) {
        res.writeHead(200, { "Content-Length": "1000" });
        res.write("x".repeat(10), () => res.socket?.destroy());
        return;
      }
      if (url.pathname.endsWith("/slow.bin")) {
        res.writeHead(200, { "Content-Type": "text/plain" });
        let sent = 0;
        const timer = setInterval(() => {
          if (res.destroyed) {
            clearInterval(timer);
            return;
          }
          res.write("chunk-");
          if (++sent === 6) {
            clearInterval(timer);
            res.end();
          }
        }, 60);
        res.on("close", () => clearInterval(timer));
        return;
      }
      if (url.pathname.endsWith("/stalled.bin") || url.pathname.endsWith("/pending.bin")) {
        if (url.pathname.endsWith("/stalled.bin")) {
          res.writeHead(200, { "Content-Type": "text/plain" });
          res.write("head");
        }
        server.emit("storePending", res);
        return;
      }
      if (url.pathname !== "/bucket") {
        const entry = objects[decodeURIComponent(url.pathname.slice("/bucket/".length))];
        if (!entry) return send(res, req.method, 404, "<Error><Message>The specified key does not exist.</Message></Error>");
        const headers: Record<string, string> = { "Last-Modified": new Date(MODIFIED * 1000).toUTCString() };
        for (const [k, v] of Object.entries(entry.meta)) headers[`x-amz-meta-${k}`] = v;
        return send(res, req.method, 200, entry.data, headers);
      }

      const prefix = url.searchParams.get("prefix") ?? "";
      const delimiter = url.searchParams.get("delimiter");
      const start = Number.parseInt(url.searchParams.get("continuation-token") ?? "0", 10);
      if (emptyPages) {
        const token = emptyPages === "repeat" ? 1 : start + 1;
        return send(res, req.method, 200, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>${token}</NextContinuationToken></ListBucketResult>`);
      }

      const items: Array<["p" | "k", string]> = [];
      const seen = new Set<string>();
      for (const key of Object.keys(objects).sort()) {
        if (!key.startsWith(prefix)) continue;
        const rest = key.slice(prefix.length);
        if (delimiter && rest.includes(delimiter)) {
          const common = prefix + rest.slice(0, rest.indexOf(delimiter) + 1);
          if (!seen.has(common)) {
            seen.add(common);
            items.push(["p", common]);
          }
          continue;
        }
        items.push(["k", key]);
      }

      const maxKeys = Number.parseInt(url.searchParams.get("max-keys") ?? "1000", 10);
      const page = items.slice(start, start + maxKeys);
      const more = start + page.length < items.length;
      const xml = [
        `<ListBucketResult xmlns='http://s3.amazonaws.com/doc/2006-03-01/'><IsTruncated>${String(more)}</IsTruncated>`,
        ...(more ? [`<NextContinuationToken>${start + page.length}</NextContinuationToken>`] : []),
        ...page.map(([kind, value]) =>
          kind === "p"
            ? `<CommonPrefixes><Prefix>${escapeXml(value)}</Prefix></CommonPrefixes>`
            : `<Contents><Key>${escapeXml(value)}</Key><Size>${objects[value].data.length}</Size><LastModified>2023-11-14T22:13:20.000Z</LastModified></Contents>`,
        ),
        "</ListBucketResult>",
      ].join("");
      send(res, req.method, 200, xml);
    });
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  port = (server.address() as AddressInfo).port;
});

afterAll(async () => {
  await new Promise((resolve) => server.close(resolve));
});

beforeEach(() => {
  objects = {
    [PREFIX]: { data: Buffer.alloc(0), meta: { mode: String(0o40755), uid: "0", gid: "0", mtime: String(MODIFIED) } },
    [`${PREFIX}note.txt`]: {
      data: Buffer.from("héllo", "utf-8"),
      meta: { mode: String(0o100644), uid: "1000", gid: "1000", mtime: "1600000000", atime: "1600000001", ctime: "1600000002" },
    },
    [`${PREFIX}plain.bin`]: { data: Buffer.from([0x00, 0x01]), meta: {} },
    [`${PREFIX}dir/`]: { data: Buffer.alloc(0), meta: {} },
    [`${PREFIX}dir/a.txt`]: { data: Buffer.from("a"), meta: {} },
    [`${PREFIX}dir/sub/b.txt`]: { data: Buffer.from("bb"), meta: {} },
    [`${PREFIX}implicit/c.txt`]: { data: Buffer.from("c"), meta: {} },
  };
  signed = [];
  signStatus = 200;
  storeStatus = 200;
  emptyPages = false;
  overrideHost = null;
  storeAuthHeaders = [];
});

describe("Volume content (presigned direct reads)", () => {
  it("reads files in text, bytes, and lazy stream formats", async () => {
    const vol = makeVol();
    expect(await vol.readFile("/note.txt")).toBe("héllo");
    expect(await vol.readFile("/plain.bin", { format: "bytes" })).toEqual(new Uint8Array([0x00, 0x01]));

    const stream = await vol.readFile("/dir/sub/b.txt", { format: "stream" });
    expect(signed[signed.length - 1].path).toBe("/plain.bin"); // lazy open
    expect((await readStreamBytes(stream)).toString("utf-8")).toBe("bb");
    expect(signed[signed.length - 1]).toEqual({ op: "read", path: "/dir/sub/b.txt" });
    expect(storeAuthHeaders).toEqual([]);

    const missingErr = await vol.readFile("/missing.txt").catch((e) => e);
    expect(missingErr).toBeInstanceOf(VolumePathNotFoundException);
    expect(missingErr).not.toBeInstanceOf(VolumeException);
  });

  it("skips the store GET when cancelled during signing", async () => {
    const vol = makeVol();
    const requests = vol as unknown as { sign(): Promise<unknown>; fetchStore(): Promise<unknown> };
    const sign = vi.spyOn(requests, "sign");
    const store = vi.spyOn(requests, "fetchStore");
    const reader = (await vol.readFile("/note.txt", { format: "stream" })).getReader();
    const signing = once(server, "request");
    const pending = reader.read();
    await signing;
    await reader.cancel();
    await sign.mock.results[0].value;
    expect(store).not.toHaveBeenCalled();
    expect((await pending).done).toBe(true);
  });

  it.each(["/pending.bin", "/stalled.bin"])("closes the store request on cancellation of %s", async (path) => {
    const stream = await makeVol().readFile(path, { format: "stream", streamIdleTimeoutMs: 0 });
    const reader = stream.getReader();
    const started = once(server, "storePending");
    let pending = reader.read();
    const [res] = await started;
    onTestFinished(() => { res.destroy(); });
    const closed = once(res, "close");
    if (path === "/stalled.bin") {
      expect((await pending).done).toBe(false);
      pending = reader.read();
    }
    await reader.cancel();
    expect((await pending).done).toBe(true);
    await closed;
  });

  it("reports an idle timeout while waiting for stream headers", async () => {
    const stream = await makeVol().readFile("/pending.bin", { format: "stream", streamIdleTimeoutMs: 150 });
    await expect(stream.getReader().read()).rejects.toBeInstanceOf(VolumeException);
  });

  it("hides the signed URL when a stream is cut mid-transfer", async () => {
    const vol = makeVol();
    const err = await readStreamBytes(await vol.readFile("/truncated.bin", { format: "stream" })).catch((e) => e);
    expect(err).toBeInstanceOf(VolumeException);
    expect(String(err)).toContain("127.0.0.1");
    expect(String(err)).not.toContain("Signature");
  });

  it("keeps static methods for volume management and instance methods for content", async () => {
    const cfg = makeConfig();
    expect((await Volume.list({ config: cfg })).map((v) => v.volumeId)).toEqual(["vol"]);
    const vol = await Volume.connect("vol", { config: cfg });
    expect((await vol.list("/")).slice(0, 1).map((e) => e.path)).toEqual(["/dir"]);
    await expect((vol as unknown as { list: () => Promise<unknown> }).list()).rejects.toThrow(TypeError);
  });

  it("uses s3fs metadata in getInfo and names defaulted fields", async () => {
    const vol = makeVol();

    const note = await vol.getInfo("/note.txt");
    expect([note.type, note.size, note.mode, note.uid]).toEqual([VolumeFileType.FILE, 6, 0o644, 1000]);
    expect(note.defaulted).toEqual(new Set());
    expect([note.mtime.getTime() / 1000, note.ctime.getTime() / 1000]).toEqual([1600000000, 1600000002]);

    const plain = await vol.getInfo("/plain.bin");
    expect([plain.mode, plain.uid]).toEqual([0o640, 0]);
    expect(plain.defaulted).toEqual(DEFAULTED);
    expect([plain.mtime.getTime() / 1000, plain.atime.getTime() / 1000]).toEqual([MODIFIED, MODIFIED]);

    const root = await vol.getInfo("/");
    expect([root.name, root.path, root.type, root.mode]).toEqual(["/", "/", VolumeFileType.DIRECTORY, 0o755]);
    expect(root.defaulted).toEqual(new Set(["atime", "ctime"]));

    expect((await vol.getInfo("/dir")).type).toBe(VolumeFileType.DIRECTORY);

    const implicit = await vol.getInfo("/implicit");
    expect([implicit.type, implicit.mode]).toEqual([VolumeFileType.DIRECTORY, 0o750]);
    expect(implicit.defaulted).toEqual(new Set([...DEFAULTED, "mtime"]));

    expect(await vol.exists("/dir/a.txt")).toBe(true);
    expect(await vol.exists("/nope")).toBe(false);
  });

  it("lists across pages, respects depth, and validates paths/depth", async () => {
    const vol = makeVol();
    const top = await vol.list("/");
    expect(top.map((e) => [e.path, e.type])).toEqual([
      ["/dir", VolumeFileType.DIRECTORY],
      ["/implicit", VolumeFileType.DIRECTORY],
      ["/note.txt", VolumeFileType.FILE],
      ["/plain.bin", VolumeFileType.FILE],
    ]);
    expect(top[2].defaulted).toEqual(DEFAULTED);
    expect(top[2].size).toBe(6);
    expect(signed.filter((r) => r.op === "list")).toHaveLength(3);

    const deep = await vol.list("/dir", { depth: 2 });
    expect(deep.map((e) => e.path)).toEqual(["/dir/a.txt", "/dir/sub", "/dir/sub/b.txt"]);
    expect(signed[signed.length - 1].recursive).toBe(true);

    expect((await vol.list("/implicit"))[0].path).toBe("/implicit/c.txt");
    await expect(vol.list("/note.txt")).rejects.toThrow(/not a directory/);
    await expect(vol.list("/nope")).rejects.toBeInstanceOf(VolumePathNotFoundException);
    await expect(vol.list("/", { depth: 4 })).rejects.toThrow(/depth/);
    await expect(vol.list("/", { depth: 0 })).rejects.toThrow(/depth/);
  });

  it("unescapes XML entities in listing keys", async () => {
    objects[`${PREFIX}a&b<1>.txt`] = { data: Buffer.from("ok"), meta: {} };
    expect((await makeVol().list("/")).map((e) => e.path)).toContain("/a&b<1>.txt");
  });

  it("stops listing on empty truncated pages and repeated continuation tokens", async () => {
    const vol = makeVol();
    emptyPages = "increment";
    await expect(vol.list("/")).rejects.toThrow(/listing pages/);
    expect(signed.filter((r) => r.op === "list")).toHaveLength(20);

    emptyPages = "repeat";
    signed = [];
    await expect(vol.list("/")).rejects.toThrow(/repeated/);
    expect(signed).toHaveLength(2);
  });

  it("maps control-plane, store, network, and read-only errors", async () => {
    const vol = makeVol();

    signStatus = 404;
    const readErr = await vol.readFile("/note.txt").catch((e) => e);
    expect(readErr).toBeInstanceOf(VolumeNotFoundError);
    expect(readErr).toBeInstanceOf(VolumeNotFoundException);
    expect(readErr).toBeInstanceOf(VolumePathNotFoundException);
    expect(readErr).not.toBeInstanceOf(VolumeException);
    await expect(vol.getInfo("/note.txt")).rejects.toBeInstanceOf(VolumePathNotFoundException);
    expect(await vol.exists("/note.txt")).toBe(false);

    signStatus = 501;
    const err501 = await vol.readFile("/note.txt").catch((e) => e);
    expect(err501).toBeInstanceOf(VolumeException);
    expect(err501.statusCode).toBe(501);

    signStatus = 200;
    storeStatus = 403;
    await expect(vol.readFile("/note.txt")).rejects.toThrow(AuthenticationException);
    await expect(vol.readFile("/note.txt")).rejects.toThrow(/Request has expired/);

    storeStatus = 200;
    overrideHost = "127.0.0.1:1";
    const netErr = await vol.readFile("/note.txt").catch((e) => e);
    expect(netErr).toBeInstanceOf(VolumeException);
    expect(String(netErr)).toContain("127.0.0.1:1");
    expect(String(netErr)).not.toContain("Signature");

    overrideHost = null;
    await expect(new Volume("../escape", "bad", "", makeConfig()).readFile("/note.txt")).rejects.toThrow(/volumeId/);

    for (const call of [
      () => vol.writeFile("/a", new Uint8Array()),
      () => vol.makeDir("/d"),
      () => vol.updateMetadata("/a"),
      () => vol.remove("/a"),
    ]) {
      await expect(call()).rejects.toThrow(/read-only/);
    }
  });

  it("uses idle timeout for non-stream reads and clones defaulted Date instances", async () => {
    const vol = makeVol();
    // 6 chunks x 60ms = 360ms > 200ms requestTimeoutMs, but each chunk resets the idle timer.
    expect(await vol.readFile("/slow.bin", { requestTimeoutMs: 200 })).toBe("chunk-".repeat(6));
    await expect(vol.readFile("/stalled.bin", { requestTimeoutMs: 150 })).rejects.toBeInstanceOf(VolumeException);

    const a = await vol.getInfo("/implicit");
    a.mtime.setTime(123456);
    expect(a.atime.getTime()).toBe(0);
    expect(a.ctime.getTime()).toBe(0);
    const b = await vol.getInfo("/implicit");
    expect(b.mtime.getTime()).toBe(0);
  });
});
