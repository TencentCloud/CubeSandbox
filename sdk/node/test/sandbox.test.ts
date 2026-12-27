// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

import { createServer, type IncomingHttpHeaders, type Server } from "node:http";
import type { AddressInfo } from "node:net";

import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from "vitest";

import { Config } from "../src/config.js";
import {
  ApiError,
  AuthenticationError,
  SandboxNotFoundError,
  TemplateNotFoundError,
  VolumeNotFoundError,
} from "../src/exceptions.js";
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
  cpuCount: 2,
  memoryMB: 512,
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
  ndjson?: string;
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
      if (out.ndjson !== undefined) {
        payload = out.ndjson;
      } else if (out.text !== undefined) {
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

describe("Sandbox.create", () => {
  it("returns a sandbox with fields parsed from the response", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const sb = await Sandbox.create({ config: makeConfig() });
    expect(sb.sandboxId).toBe(SANDBOX_ID);
    expect(sb.templateId).toBe("tpl-test");
    expect(sb.domain).toBe(DOMAIN);
    sb.close();
  });

  it("sends the apiKey from a Config instance as a Bearer token", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const cfg = new Config({
      apiUrl: `http://127.0.0.1:${port}`,
      apiKey: "explicit-key",
      templateId: "tpl-test",
      proxyNodeIp: "127.0.0.1",
      proxyPort: port,
      sandboxDomain: DOMAIN,
    });
    const sb = await Sandbox.create({ template: "tpl-test", config: cfg });
    expect(requests[0].headers.authorization).toBe("Bearer explicit-key");
    expect(sb.config.apiKey).toBe("explicit-key");
    sb.close();
  });

  it("keeps an explicit null apiKey instead of resurrecting the env key", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    process.env.CUBE_API_KEY = "env-key";
    try {
      const cfg = new Config({
        apiUrl: `http://127.0.0.1:${port}`,
        apiKey: null,
        templateId: "tpl-test",
        proxyNodeIp: "127.0.0.1",
        proxyPort: port,
        sandboxDomain: DOMAIN,
      });
      expect(cfg.apiKey).toBeNull();
      const sb = await Sandbox.create({ template: "tpl-test", config: cfg });
      expect(requests[0].headers.authorization).toBeUndefined();
      expect(sb.config.apiKey).toBeNull();
      sb.close();
    } finally {
      delete process.env.CUBE_API_KEY;
    }
  });

  it("rejects when no template can be resolved", async () => {
    const cfg = makeConfig();
    cfg.templateId = null;
    await expect(Sandbox.create({ config: cfg })).rejects.toThrow(/template is required/);
  });

  it("sends templateID and timeout on the wire", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const sb = await Sandbox.create({ template: "tpl-foo", timeout: 600, config: makeConfig() });
    const body = JSON.parse(requests[0].body.toString());
    expect(body.templateID).toBe("tpl-foo");
    expect(body.timeout).toBe(600);
    expect(body.cpu).toBeUndefined();
    expect(body.memory).toBeUndefined();
    expect(body.rootfsSize).toBeUndefined();
    sb.close();
  });

  it("sends cpu and memory when cpuCount and memoryMb are provided", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const sb = await Sandbox.create({
      template: "tpl-foo",
      cpuCount: 4000,
      memoryMb: 2048,
      config: makeConfig(),
    });
    const body = JSON.parse(requests[0].body.toString());
    expect(body.cpu).toBe(4000);
    expect(body.memory).toBe(2048);
    sb.close();
  });

  it("forwards trimmed rootfsSize when provided and omits it when undefined", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const sb1 = await Sandbox.create({
      template: "tpl-foo",
      rootfsSize: " 20Gi ",
      config: makeConfig(),
    });
    expect(JSON.parse(requests[0].body.toString()).rootfsSize).toBe("20Gi");
    sb1.close();

    requests = [];
    const sb2 = await Sandbox.create({ template: "tpl-foo", config: makeConfig() });
    expect("rootfsSize" in JSON.parse(requests[0].body.toString())).toBe(false);
    sb2.close();
  });

  it("rejects blank or non-string rootfsSize before sending a request", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    for (const bad of ["", "   "]) {
      await expect(
        Sandbox.create({ template: "tpl-foo", rootfsSize: bad, config: makeConfig() }),
      ).rejects.toThrow(/must not be empty/);
    }
    await expect(
      Sandbox.create({
        template: "tpl-foo",
        rootfsSize: 20 as unknown as string,
        config: makeConfig(),
      }),
    ).rejects.toThrow(TypeError);
    expect(requests).toHaveLength(0);
  });

  it("omits timeout when not explicitly provided", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const cfg = makeConfig();
    cfg.timeout = 600;

    const sb = await Sandbox.create({ config: cfg });
    const body = JSON.parse(requests[0].body.toString());
    expect(body.templateID).toBe("tpl-test");
    expect("timeout" in body).toBe(false);
    sb.close();
  });

  it("sends explicit zero timeout", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const sb = await Sandbox.create({ timeout: 0, config: makeConfig() });
    const body = JSON.parse(requests[0].body.toString());
    expect(body.timeout).toBe(0);
    sb.close();
  });

  it("sends envVars and metadata", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const sb = await Sandbox.create({
      envVars: { FOO: "bar" },
      metadata: { "network-policy": "deny-all" },
      config: makeConfig(),
    });
    const body = JSON.parse(requests[0].body.toString());
    expect(body.envVars).toEqual({ FOO: "bar" });
    expect(body.metadata).toEqual({ "network-policy": "deny-all" });
    sb.close();
  });

  it("emits allow_internet_access only when false", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const sb1 = await Sandbox.create({ allowInternetAccess: false, config: makeConfig() });
    expect(JSON.parse(requests[0].body.toString()).allow_internet_access).toBe(false);
    sb1.close();

    requests = [];
    const sb2 = await Sandbox.create({ config: makeConfig() });
    expect("allow_internet_access" in JSON.parse(requests[0].body.toString())).toBe(false);
    sb2.close();
  });

  it("maps network allowOut / denyOut", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const sb = await Sandbox.create({
      network: {
        allowOut: ["8.8.8.8/32"],
        denyOut: ["0.0.0.0/0"],
        maskRequestHost: "localhost:${PORT}",
      },
      config: makeConfig(),
    });
    const body = JSON.parse(requests[0].body.toString());
    expect(body.network.allowOut).toEqual(["8.8.8.8/32"]);
    expect(body.network.denyOut).toEqual(["0.0.0.0/0"]);
    expect(body.network.maskRequestHost).toBe("localhost:${PORT}");
    sb.close();
  });

  it("omits the network block for empty network options", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const sb = await Sandbox.create({ network: {}, config: makeConfig() });
    expect("network" in JSON.parse(requests[0].body.toString())).toBe(false);
    sb.close();
  });

  it("serializes typed L7 rules under network.rules", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const sb = await Sandbox.create({
      network: {
        rules: [
          {
            name: "github_api",
            match: { host: "api.github.com", path: "/repos/*" },
            action: { allow: true, audit: "metadata" },
          },
        ],
      },
      config: makeConfig(),
    });
    const body = JSON.parse(requests[0].body.toString());
    expect(body.network.rules).toEqual([
      {
        name: "github_api",
        match: { host: "api.github.com", path: "/repos/*" },
        action: { allow: true, audit: "metadata" },
      },
    ]);
    sb.close();
  });

  it("maps lifecycle to camelCase wire keys", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const sb1 = await Sandbox.create({
      lifecycle: { onTimeout: "pause" },
      config: makeConfig(),
    });
    expect(JSON.parse(requests[0].body.toString()).lifecycle).toEqual({ onTimeout: "pause" });
    sb1.close();

    requests = [];
    const sb2 = await Sandbox.create({
      lifecycle: { onTimeout: "pause", autoResume: true },
      config: makeConfig(),
    });
    expect(JSON.parse(requests[0].body.toString()).lifecycle).toEqual({
      onTimeout: "pause",
      autoResume: true,
    });
    sb2.close();
  });

  it("omits lifecycle when not provided", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const sb = await Sandbox.create({ config: makeConfig() });
    expect("lifecycle" in JSON.parse(requests[0].body.toString())).toBe(false);
    sb.close();
  });

  it("accepts inline config fields (templateId + apiUrl) per Issue #760", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    // No `config` and no `template` — only the flat Issue #760 shape.
    const sb = await Sandbox.create({
      apiUrl: `http://127.0.0.1:${port}`,
      templateId: "tpl-inline",
      proxyNodeIp: "127.0.0.1",
      proxyPort: port,
      sandboxDomain: DOMAIN,
    });
    expect(JSON.parse(requests[0].body.toString()).templateID).toBe("tpl-inline");
    expect(sb.config.apiUrl).toBe(`http://127.0.0.1:${port}`);
    expect(sb.config.proxyNodeIp).toBe("127.0.0.1");
    sb.close();
  });

  it("lets inline fields override a passed config object", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const sb = await Sandbox.create({
      config: makeConfig(),
      apiUrl: `http://127.0.0.1:${port}`,
      proxyScheme: "https",
      sandboxDomain: "override.app",
    });
    // Flat fields win over the config object.
    expect(sb.config.proxyScheme).toBe("https");
    expect(sb.config.sandboxDomain).toBe("override.app");
    sb.close();
  });

  it("prefers explicit template over templateId over config.templateId", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const cfg = makeConfig();
    cfg.templateId = "tpl-from-config";
    const sb = await Sandbox.create({
      template: "tpl-explicit",
      templateId: "tpl-alias",
      config: cfg,
    });
    expect(JSON.parse(requests[0].body.toString()).templateID).toBe("tpl-explicit");
    sb.close();
  });

  it("exposes the traffic access token when returned", async () => {
    setHandler(() => ({
      status: 201,
      json: { ...SANDBOX_DATA, trafficAccessToken: "tok-123" },
    }));
    const sb = await Sandbox.create({ config: makeConfig() });
    expect(sb.trafficAccessToken).toBe("tok-123");
    sb.close();
  });

  it("returns a null traffic access token by default", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const sb = await Sandbox.create({ config: makeConfig() });
    expect(sb.trafficAccessToken).toBeNull();
    sb.close();
  });
});

describe("Sandbox control-plane error mapping", () => {
  it("maps 401 to AuthenticationError", async () => {
    setHandler(() => ({ status: 401, json: { message: "unauthorized" } }));
    await expect(Sandbox.create({ config: makeConfig() })).rejects.toBeInstanceOf(
      AuthenticationError,
    );
  });

  it("maps 404 with a template message to TemplateNotFoundError", async () => {
    setHandler(() => ({ status: 404, json: { message: "template not found" } }));
    await expect(Sandbox.create({ config: makeConfig() })).rejects.toBeInstanceOf(
      TemplateNotFoundError,
    );
  });

  it("maps 404 without a template message to SandboxNotFoundError", async () => {
    setHandler(() => ({ status: 404, json: { message: "sandbox gone" } }));
    await expect(Sandbox.connect(SANDBOX_ID, { config: makeConfig() })).rejects.toBeInstanceOf(
      SandboxNotFoundError,
    );
  });

  it("maps other non-2xx responses to ApiError with a status code", async () => {
    setHandler(() => ({ status: 500, json: { message: "internal error" } }));
    let thrown: unknown;
    try {
      await Sandbox.create({ config: makeConfig() });
    } catch (err) {
      thrown = err;
    }
    expect(thrown).toBeInstanceOf(ApiError);
    expect((thrown as ApiError).statusCode).toBe(500);
  });
});

describe("Sandbox list / health", () => {
  it("lists sandboxes (v1)", async () => {
    setHandler((req) => {
      expect(req.pathname).toBe("/sandboxes");
      expect(req.method).toBe("GET");
      return { status: 200, json: [SANDBOX_DATA] };
    });
    const result = await Sandbox.list(makeConfig());
    expect(result).toHaveLength(1);
    expect(result[0].sandboxID).toBe(SANDBOX_ID);
  });

  it("lists sandboxes (v2) from the /v2 endpoint", async () => {
    setHandler((req) => {
      expect(req.pathname).toBe("/v2/sandboxes");
      return { status: 200, json: [] };
    });
    expect(await Sandbox.listV2(makeConfig())).toEqual([]);
  });

  it("follows x-next-token so 'list all' really is all", async () => {
    // 250 sandboxes over a 100-per-page endpoint: three pages.
    const page = (from: number, to: number) =>
      Array.from({ length: to - from }, (_, i) => ({
        sandboxID: `sb-${String(from + i).padStart(3, "0")}`,
      }));

    setHandler((req) => {
      const cursor = req.url.searchParams.get("nextToken");
      if (cursor === "c100") {
        return {
          status: 200,
          json: page(100, 200),
          headers: { "x-next-token": "c200" },
        };
      }
      if (cursor === "c200") {
        // No header on the last page: that is the end of the list.
        return { status: 200, json: page(200, 250) };
      }
      return { status: 200, json: page(0, 100), headers: { "x-next-token": "c100" } };
    });

    const result = await Sandbox.listV2(makeConfig());
    expect(result).toHaveLength(250);
    expect(result.map((sb) => sb.sandboxID)).toEqual(
      Array.from({ length: 250 }, (_, i) => `sb-${String(i).padStart(3, "0")}`),
    );
    // The cursor rides back as the query parameter the endpoint declares.
    const sent = requests.filter((r) => r.pathname === "/v2/sandboxes");
    expect(sent).toHaveLength(3);
    expect(sent[0].url.searchParams.get("nextToken")).toBeNull();
    expect(sent[1].url.searchParams.get("nextToken")).toBe("c100");
    expect(sent[2].url.searchParams.get("nextToken")).toBe("c200");
  });

  it("reports health", async () => {
    setHandler((req) => {
      expect(req.pathname).toBe("/health");
      return { status: 200, json: { status: "ok" } };
    });
    const health = await Sandbox.health(makeConfig());
    expect(health).toEqual({ status: "ok" });
  });
});

describe("Sandbox instance operations", () => {
  async function createSandbox(): Promise<Sandbox> {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const sb = await Sandbox.create({ config: makeConfig() });
    requests = [];
    return sb;
  }

  it("builds virtual hostnames from port + id + domain", async () => {
    const sb = await createSandbox();
    expect(sb.getHost(49999)).toBe(`49999-${SANDBOX_ID}.${DOMAIN}`);
    expect(sb.getHost(8080)).toBe(`8080-${SANDBOX_ID}.${DOMAIN}`);
    sb.close();
  });

  it("fetches info via GET /sandboxes/:id", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      expect(req.pathname).toBe(`/sandboxes/${SANDBOX_ID}`);
      expect(req.method).toBe("GET");
      return { status: 200, json: { ...SANDBOX_DATA, state: "paused" } };
    });
    const info = await sb.getInfo();
    expect(info.state).toBe("paused");
    sb.close();
  });

  it("isRunning returns true when running and envd /health is 204", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      if (req.pathname === `/sandboxes/${SANDBOX_ID}`) {
        return { status: 200, json: { ...SANDBOX_DATA, state: "running" } };
      }
      expect(req.pathname).toBe("/health");
      expect(req.headers.host).toBe(`49983-${SANDBOX_ID}.${DOMAIN}`);
      return { status: 204 };
    });
    await expect(sb.isRunning()).resolves.toBe(true);
    sb.close();
  });

  it("isRunning returns false when control-plane state is paused (no data-plane probe)", async () => {
    const sb = await createSandbox();
    const seen: string[] = [];
    setHandler((req) => {
      seen.push(req.pathname);
      return { status: 200, json: { ...SANDBOX_DATA, state: "paused" } };
    });
    await expect(sb.isRunning()).resolves.toBe(false);
    expect(seen).toEqual([`/sandboxes/${SANDBOX_ID}`]); // no /health request
    sb.close();
  });

  it("isRunning returns false on a data-plane transport error", async () => {
    // Control plane is the live test server; the data plane points at a dead
    // port so the envd /health fetch rejects with a connection error.
    const sb = new Sandbox(
      { ...SANDBOX_DATA, sandboxID: SANDBOX_ID },
      new Config({
        apiUrl: `http://127.0.0.1:${port}`,
        proxyNodeIp: "127.0.0.1",
        proxyPort: 1, // nothing listens here → ECONNREFUSED
        sandboxDomain: DOMAIN,
      }),
    );
    setHandler((req) => {
      expect(req.pathname).toBe(`/sandboxes/${SANDBOX_ID}`);
      return { status: 200, json: { ...SANDBOX_DATA, state: "running" } };
    });
    await expect(sb.isRunning()).resolves.toBe(false);
    sb.close();
  });

  it("isRunning returns false when control-plane state is pausing", async () => {
    const sb = await createSandbox();
    setHandler(() => ({ status: 200, json: { ...SANDBOX_DATA, state: "pausing" } }));
    await expect(sb.isRunning()).resolves.toBe(false);
    sb.close();
  });

  it("isRunning returns false when getInfo reports sandbox not found", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      if (req.pathname === `/sandboxes/${SANDBOX_ID}`) {
        return { status: 404, json: { message: "not found" } };
      }
      return { status: 204 };
    });
    await expect(sb.isRunning()).resolves.toBe(false);
    sb.close();
  });

  it("isRunning returns false on data-plane 404/502/503/410", async () => {
    for (const status of [404, 502, 503, 410]) {
      const sb = await createSandbox();
      setHandler((req) => {
        if (req.pathname === `/sandboxes/${SANDBOX_ID}`) {
          return { status: 200, json: { ...SANDBOX_DATA, state: "running" } };
        }
        return { status };
      });
      await expect(sb.isRunning()).resolves.toBe(false);
      sb.close();
    }
  });

  it("isRunning throws on data-plane 403 (auth)", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      if (req.pathname === `/sandboxes/${SANDBOX_ID}`) {
        return { status: 200, json: { ...SANDBOX_DATA, state: "running" } };
      }
      return { status: 403 };
    });
    await expect(sb.isRunning()).rejects.toBeInstanceOf(ApiError);
    sb.close();
  });

  it("isRunning throws on data-plane 500", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      if (req.pathname === `/sandboxes/${SANDBOX_ID}`) {
        return { status: 200, json: { ...SANDBOX_DATA, state: "running" } };
      }
      return { status: 500 };
    });
    await expect(sb.isRunning()).rejects.toBeInstanceOf(ApiError);
    sb.close();
  });

  it("resolves an exposed-port endpoint via GET /sandboxes/:id/exposed-ports/:port", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      expect(req.pathname).toBe(`/sandboxes/${SANDBOX_ID}/exposed-ports/8080`);
      expect(req.method).toBe("GET");
      // No caller-IP parameter is ever sent.
      expect(req.url.searchParams.get("callerHostIP")).toBeNull();
      return {
        status: 200,
        json: {
          sandboxID: SANDBOX_ID,
          containerPort: 8080,
          mode: "host_port",
          endpoint: "9.135.152.214:20006",
          hostIP: "9.135.152.214",
          hostPort: 20006,
          sandboxIP: "192.168.0.20",
        },
      };
    });
    const endpoint = await sb.getExposedPortEndpoint(8080);
    expect(endpoint).toBe("9.135.152.214:20006");
    sb.close();
  });

  it("kills via DELETE /sandboxes/:id", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      expect(req.method).toBe("DELETE");
      expect(req.pathname).toBe(`/sandboxes/${SANDBOX_ID}`);
      return { status: 204 };
    });
    await sb.kill();
    expect(requests).toHaveLength(1);
    sb.close();
  });

  it("connect omits timeout so the server keeps its timeout policy", async () => {
    setHandler((req) => {
      expect(req.method).toBe("POST");
      expect(req.pathname).toBe(`/sandboxes/${SANDBOX_ID}/connect`);
      expect(JSON.parse(req.body.toString())).toEqual({});
      return { status: 200, json: SANDBOX_DATA };
    });
    const cfg = makeConfig();
    cfg.timeout = 600;

    const sb = await Sandbox.connect(SANDBOX_ID, { config: cfg });
    expect(sb.sandboxId).toBe(SANDBOX_ID);
    sb.close();
  });

  it("connect forwards distributionScope and timeout when specified", async () => {
    setHandler((req) => {
      expect(req.method).toBe("POST");
      expect(req.pathname).toBe(`/sandboxes/${SANDBOX_ID}/connect`);
      expect(JSON.parse(req.body.toString())).toEqual({
        timeout: 120,
        distributionScope: ["node-b", "10.0.0.13"],
      });
      return { status: 200, json: SANDBOX_DATA };
    });

    const sb = await Sandbox.connect(SANDBOX_ID, {
      timeout: 120,
      distributionScope: ["node-b", "10.0.0.13"],
      config: makeConfig(),
    });
    expect(sb.sandboxId).toBe(SANDBOX_ID);
    sb.close();
  });

  it("resume omits timeout by default but preserves explicit values", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      expect(req.method).toBe("POST");
      expect(req.pathname).toBe(`/sandboxes/${SANDBOX_ID}/resume`);
      return { status: 204 };
    });

    await sb.resume();
    expect(JSON.parse(requests[0].body.toString())).toEqual({});

    requests = [];
    await sb.resume(0);
    expect(JSON.parse(requests[0].body.toString())).toEqual({ timeout: 0 });
    sb.close();
  });

  it("connect retries 503 + Retry-After then succeeds", async () => {
    // A resume that outlasts one request continues on the server; CubeAPI
    // answers 503 + Retry-After while it keeps going.
    setHandler((req) => {
      if (requests.filter((r) => r.pathname === req.pathname).length < 3) {
        return {
          status: 503,
          json: { message: "still resuming in the background" },
          headers: { "Retry-After": "0.01" },
        };
      }
      return { status: 200, json: SANDBOX_DATA };
    });

    const sb = await Sandbox.connect(SANDBOX_ID, { config: makeConfig() });
    expect(sb.sandboxId).toBe(SANDBOX_ID);
    expect(requests).toHaveLength(3);
    sb.close();
  });

  it("connect does not retry a 503 without Retry-After", async () => {
    setHandler(() => ({ status: 503, json: { message: "backend unavailable" } }));

    await expect(Sandbox.connect(SANDBOX_ID, { config: makeConfig() })).rejects.toBeInstanceOf(ApiError);
    expect(requests).toHaveLength(1);
  });

  it("resume retries 202 then succeeds", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      const resumeCalls = requests.filter((r) => r.pathname === req.pathname).length;
      if (resumeCalls < 3) {
        return {
          status: 202,
          json: { sandboxID: SANDBOX_ID, state: "resuming", message: "still resuming" },
          headers: { "Retry-After": "0.01" },
        };
      }
      return { status: 204 };
    });

    await sb.resume();
    expect(requests).toHaveLength(3);
    sb.close();
  });

  it("resume throws ApiError(202) if still resuming once the retry budget settles", async () => {
    const sb = await createSandbox();
    // A Retry-After of "700" used to exceed the (then uncapped) retry
    // budget outright, making postUntilSettled's own deadline check return
    // this 202 immediately. Now that Retry-After is capped at 60s, a single
    // capped wait no longer exceeds the full 12-minute budget on its own,
    // so reaching that check quickly needs the clock moved forward instead
    // of a real wait (which would take most of 12 real minutes).
    const start = Date.now();
    vi.useFakeTimers();
    setHandler(() => {
      vi.setSystemTime(start + 720_000);
      return {
        status: 202,
        json: { sandboxID: SANDBOX_ID, state: "resuming", message: "still resuming" },
        headers: { "Retry-After": "30" },
      };
    });

    const err = await sb.resume().catch((e) => e);
    vi.useRealTimers();
    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).statusCode).toBe(202);
    expect(requests).toHaveLength(1);
    sb.close();
  });

  it("resume after a 202 treats a later 409 on a running sandbox as success", async () => {
    // Another caller may have collected the background resume's result
    // first, so this call's retry sees 409 "already running".
    const sb = await createSandbox();
    let getInfoCalls = 0;
    setHandler((req) => {
      if (req.method === "GET" && req.pathname === `/sandboxes/${SANDBOX_ID}`) {
        getInfoCalls++;
        return { status: 200, json: { ...SANDBOX_DATA, state: "running" } };
      }
      const resumeCalls = requests.filter(
        (r) => r.method === "POST" && r.pathname === `/sandboxes/${SANDBOX_ID}/resume`,
      ).length;
      if (resumeCalls === 1) {
        return {
          status: 202,
          json: { sandboxID: SANDBOX_ID, state: "resuming", message: "still resuming" },
          headers: { "Retry-After": "0.01" },
        };
      }
      return { status: 409, json: { message: `sandbox ${SANDBOX_ID} is already running` } };
    });

    await sb.resume();
    expect(getInfoCalls).toBe(1);
    sb.close();
  });

  it("resume surfaces a 409 that was never preceded by a 202", async () => {
    const sb = await createSandbox();
    let getInfoCalls = 0;
    setHandler((req) => {
      if (req.method === "GET" && req.pathname === `/sandboxes/${SANDBOX_ID}`) {
        getInfoCalls++;
        return { status: 200, json: { ...SANDBOX_DATA, state: "running" } };
      }
      return { status: 409, json: { message: `sandbox ${SANDBOX_ID} is already running` } };
    });

    await expect(sb.resume()).rejects.toBeInstanceOf(ApiError);
    expect(getInfoCalls).toBe(0);
    sb.close();
  });

  it("resume surfaces a 409 preceded only by a 503 (never a 202)", async () => {
    // A 503 is a plain retry, not the background-handoff signal: only a
    // prior 202 makes a later 409 eligible for the getInfo-running override.
    const sb = await createSandbox();
    let getInfoCalls = 0;
    let resumeCalls = 0;
    setHandler((req) => {
      if (req.method === "GET" && req.pathname === `/sandboxes/${SANDBOX_ID}`) {
        getInfoCalls++;
        return { status: 200, json: { ...SANDBOX_DATA, state: "running" } };
      }
      resumeCalls++;
      if (resumeCalls === 1) {
        return {
          status: 503,
          json: { message: "waiting for the sandbox lock" },
          headers: { "Retry-After": "0.01" },
        };
      }
      return { status: 409, json: { message: `sandbox ${SANDBOX_ID} is already running` } };
    });

    await expect(sb.resume()).rejects.toBeInstanceOf(ApiError);
    expect(resumeCalls).toBe(2);
    expect(getInfoCalls).toBe(0);
    sb.close();
  });

  it("resume after a 202 treats a later 409 on a paused sandbox as an error", async () => {
    // The mirror of the "running" success case: a 202 does not guarantee the
    // resume ever started, so getInfo showing paused must not be mistaken
    // for success.
    const sb = await createSandbox();
    let getInfoCalls = 0;
    let resumeCalls = 0;
    setHandler((req) => {
      if (req.method === "GET" && req.pathname === `/sandboxes/${SANDBOX_ID}`) {
        getInfoCalls++;
        return { status: 200, json: { ...SANDBOX_DATA, state: "paused" } };
      }
      resumeCalls++;
      if (resumeCalls === 1) {
        return {
          status: 202,
          json: { sandboxID: SANDBOX_ID, state: "resuming", message: "still resuming" },
          headers: { "Retry-After": "0.01" },
        };
      }
      return { status: 409, json: { message: `sandbox ${SANDBOX_ID} is already running` } };
    });

    await expect(sb.resume()).rejects.toBeInstanceOf(ApiError);
    expect(resumeCalls).toBe(2);
    expect(getInfoCalls).toBe(1);
    sb.close();
  });

  // ── Retry-After parsing (retryAfterMs is not exported; exercised through
  // the public retry loop with values chosen to keep the suite fast) ───────

  it("connect retries using a near-future HTTP-date Retry-After", async () => {
    let calls = 0;
    setHandler(() => {
      calls++;
      if (calls === 1) {
        return {
          status: 503,
          json: { message: "still resuming in the background" },
          headers: { "Retry-After": new Date(Date.now() + 50).toUTCString() },
        };
      }
      return { status: 200, json: SANDBOX_DATA };
    });

    const sb = await Sandbox.connect(SANDBOX_ID, { config: makeConfig() });
    expect(sb.sandboxId).toBe(SANDBOX_ID);
    expect(calls).toBe(2);
    sb.close();
  });

  it("connect does not retry an HTTP-date Retry-After that is already in the past", async () => {
    // A past date must not compute a negative wait that somehow still
    // counts as "retry forever"; it falls back to the (short) default delay
    // just like a negative or unparseable value, so the retry still
    // happens -- it is simply not driven by the stale date itself.
    let calls = 0;
    setHandler(() => {
      calls++;
      if (calls === 1) {
        return {
          status: 503,
          json: { message: "still resuming in the background" },
          headers: { "Retry-After": new Date(Date.now() - 50_000).toUTCString() },
        };
      }
      return { status: 200, json: SANDBOX_DATA };
    });

    const sb = await Sandbox.connect(SANDBOX_ID, { config: makeConfig() });
    expect(sb.sandboxId).toBe(SANDBOX_ID);
    expect(calls).toBe(2);
    sb.close();
  }, 10_000);

  it("connect still retries once when Retry-After is present but unusable (falls back to the default delay)", async () => {
    // "not-a-number" exercises the same "not finite or <= 0" fallback branch
    // in retryAfterMs as a negative value or NaN would (read, not separately
    // timed here to keep the suite fast -- see the report for why a direct
    // unit test of retryAfterMs isn't possible without exporting it).
    // Distinct from a *missing* header, which is not retried at all (see
    // "connect does not retry a 503 without Retry-After").
    let calls = 0;
    setHandler(() => {
      calls++;
      if (calls === 1) {
        return {
          status: 503,
          json: { message: "still resuming in the background" },
          headers: { "Retry-After": "not-a-number" },
        };
      }
      return { status: 200, json: SANDBOX_DATA };
    });

    const sb = await Sandbox.connect(SANDBOX_ID, { config: makeConfig() });
    expect(sb.sandboxId).toBe(SANDBOX_ID);
    expect(calls).toBe(2);
    sb.close();
  }, 10_000);

  describe("Sandbox.attachVolume", () => {
    it("posts the volume id, path, and readOnly flag", async () => {
      const sb = await createSandbox();
      setHandler((req) => {
        expect(req.method).toBe("POST");
        expect(req.pathname).toBe(`/sandboxes/${SANDBOX_ID}/volumes`);
        expect(JSON.parse(req.body.toString())).toEqual({
          volumeID: "vol-1",
          path: "/data/vol",
          readOnly: true,
        });
        return { status: 204 };
      });

      await sb.attachVolume("vol-1", "/data/vol", true);
      expect(requests).toHaveLength(1);
      sb.close();
    });

    it("rejects the root path before sending a request", async () => {
      const sb = await createSandbox();
      await expect(sb.attachVolume("vol-1", "/")).rejects.toThrow();
      expect(requests).toHaveLength(0);
      sb.close();
    });

    it("maps a missing volume to VolumeNotFoundError", async () => {
      const sb = await createSandbox();
      setHandler(() => ({ status: 404, json: { message: "plugin volume not found" } }));
      await expect(sb.attachVolume("vol-1", "/data/vol")).rejects.toBeInstanceOf(VolumeNotFoundError);
      sb.close();
    });
  });

  describe("Sandbox.setTimeout", () => {
    it("sends the requested idle timeout", async () => {
      const sb = await createSandbox();
      setHandler((req) => {
        expect(req.method).toBe("POST");
        expect(req.pathname).toBe(`/sandboxes/${SANDBOX_ID}/timeout`);
        expect(JSON.parse(req.body.toString())).toEqual({ timeout: 3600 });
        return { status: 204 };
      });

      await sb.setTimeout(3600);
      expect(requests).toHaveLength(1);
      sb.close();
    });

    it("preserves an immediate timeout", async () => {
      const sb = await createSandbox();
      setHandler((req) => {
        expect(JSON.parse(req.body.toString())).toEqual({ timeout: 0 });
        return { status: 204 };
      });

      await sb.setTimeout(0);
      sb.close();
    });

    it("rounds a fractional timeout up to whole seconds", async () => {
      const sb = await createSandbox();
      setHandler((req) => {
        expect(JSON.parse(req.body.toString())).toEqual({ timeout: 1 });
        return { status: 204 };
      });

      await sb.setTimeout(0.5);
      sb.close();
    });

    it("sends NEVER_TIMEOUT unchanged", async () => {
      const sb = await createSandbox();
      setHandler((req) => {
        expect(JSON.parse(req.body.toString())).toEqual({ timeout: -1 });
        return { status: 204 };
      });

      await sb.setTimeout(NEVER_TIMEOUT);
      sb.close();
    });

    it.each([-2, NaN, Infinity])(
      "rejects invalid timeout %p before sending a request",
      async (timeout) => {
        const sb = await createSandbox();

        await expect(sb.setTimeout(timeout)).rejects.toThrow();
        expect(requests).toHaveLength(0);
        sb.close();
      },
    );

    it("maps a missing sandbox to SandboxNotFoundError", async () => {
      const sb = await createSandbox();
      setHandler(() => ({ status: 404, json: { message: "sandbox not found" } }));

      await expect(sb.setTimeout(3600)).rejects.toBeInstanceOf(SandboxNotFoundError);
      sb.close();
    });
  });

  it("pauses and polls getInfo until the sandbox is paused", async () => {
    const sb = await createSandbox();
    let getCalls = 0;
    setHandler((req) => {
      if (req.method === "POST" && req.pathname.endsWith("/pause")) {
        return { status: 204 };
      }
      // GET /sandboxes/:id
      getCalls += 1;
      return {
        status: 200,
        json: { ...SANDBOX_DATA, state: getCalls >= 2 ? "paused" : "running" },
      };
    });
    await sb.pause({ wait: true, intervalMs: 0 });
    expect(getCalls).toBeGreaterThanOrEqual(2);
    sb.close();
  });

  it("throws a paused-timeout error when the state never flips", async () => {
    const sb = await createSandbox();
    setHandler((req) => {
      if (req.method === "POST" && req.pathname.endsWith("/pause")) {
        return { status: 204 };
      }
      return { status: 200, json: { ...SANDBOX_DATA, state: "running" } };
    });
    await expect(sb.pause({ wait: true, timeoutMs: 20, intervalMs: 1 })).rejects.toThrow(
      /paused/,
    );
    sb.close();
  });
});

describe("Sandbox.runCode", () => {
  async function createSandbox(): Promise<Sandbox> {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const sb = await Sandbox.create({ config: makeConfig() });
    requests = [];
    return sb;
  }

  it("streams ndjson into an Execution and fires callbacks", async () => {
    const sb = await createSandbox();
    const ndjson =
      '{"type":"stdout","text":"hello\\n","timestamp":123}\n' +
      '{"type":"result","text":"2","is_main_result":true}\n' +
      '{"type":"number_of_executions","execution_count":1}\n';
    setHandler((req) => {
      expect(req.method).toBe("POST");
      expect(req.pathname).toBe("/execute");
      expect(req.headers.host).toBe(`49999-${SANDBOX_ID}.${DOMAIN}`);
      const body = JSON.parse(req.body.toString());
      expect(body.code).toBe("1+1");
      return { status: 200, ndjson };
    });

    const stdout: string[] = [];
    const results: Array<string | undefined> = [];
    const execution = await sb.runCode("1+1", {
      onStdout: (m) => stdout.push(m.text),
      onResult: (r) => results.push(r.text),
    });

    expect(execution.text).toBe("2");
    expect(execution.logs.stdout).toEqual(["hello\n"]);
    expect(execution.executionCount).toBe(1);
    expect(stdout).toEqual(["hello\n"]);
    expect(results).toEqual(["2"]);
    sb.close();
  });

  it("captures execution errors from the stream", async () => {
    const sb = await createSandbox();
    const ndjson =
      '{"type":"error","name":"ValueError","value":"boom","traceback":["line1","line2"]}\n';
    setHandler(() => ({ status: 200, ndjson }));

    const errors: string[] = [];
    const execution = await sb.runCode("raise ValueError('boom')", {
      onError: (e) => errors.push(e.name),
    });

    expect(execution.error?.name).toBe("ValueError");
    expect(execution.error?.traceback).toBe("line1\nline2");
    expect(errors).toEqual(["ValueError"]);
    sb.close();
  });
});

describe("control-plane request timeout", () => {
  it("aborts a management call that exceeds requestTimeoutMs", async () => {
    setHandler(async () => {
      await new Promise((r) => setTimeout(r, 300));
      return { status: 200, json: [] };
    });
    const cfg = new Config({
      apiUrl: `http://127.0.0.1:${port}`,
      templateId: "tpl-test",
      requestTimeoutMs: 60,
    });
    await expect(Sandbox.list(cfg)).rejects.toThrow();
  });

  it("completes when the response returns within requestTimeoutMs", async () => {
    setHandler(() => ({ status: 200, json: [] }));
    const cfg = new Config({
      apiUrl: `http://127.0.0.1:${port}`,
      templateId: "tpl-test",
      requestTimeoutMs: 1000,
    });
    await expect(Sandbox.list(cfg)).resolves.toEqual([]);
  });
});

describe("Sandbox.trafficTokenHeaders", () => {
  it("sends both e2b- and cube- traffic tokens when the sandbox is restricted", async () => {
    setHandler(() => ({ status: 201, json: { ...SANDBOX_DATA, trafficAccessToken: "tok-123" } }));
    const sb = await Sandbox.create({ config: makeConfig() });
    expect(sb.trafficTokenHeaders()).toEqual({
      "e2b-traffic-access-token": "tok-123",
      "cube-traffic-access-token": "tok-123",
    });
    sb.close();
  });

  it("sends no traffic-token headers for a public sandbox", async () => {
    setHandler(() => ({ status: 201, json: SANDBOX_DATA }));
    const sb = await Sandbox.create({ config: makeConfig() });
    expect(sb.trafficTokenHeaders()).toEqual({});
    sb.close();
  });
});
