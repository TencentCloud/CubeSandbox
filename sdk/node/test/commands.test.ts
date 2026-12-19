// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

import { createServer, type IncomingHttpHeaders, type Server } from "node:http";
import type { AddressInfo } from "node:net";

import { afterAll, afterEach, beforeAll, describe, expect, it } from "vitest";

import { Config } from "../src/config.js";
import { ApiError, CommandHandle, CubeSandboxError, NEVER_TIMEOUT, Sandbox } from "../src/index.js";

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
  headers: IncomingHttpHeaders;
  body: Buffer;
}

interface MockResponse {
  status?: number;
  json?: unknown;
  buffer?: Buffer;
  headers?: Record<string, string>;
}

type Handler = (req: RecordedRequest) => MockResponse;

let server: Server;
let port: number;
let requests: RecordedRequest[] = [];
let handler: Handler = () => ({ status: 201, json: SANDBOX_DATA });

/** Build a single Connect protocol envelope: [flags:1][len:4 BE][payload]. */
function connectFrame(flags: number, payload: string): Buffer {
  const raw = Buffer.from(payload, "utf-8");
  const header = Buffer.alloc(5);
  header.writeUInt8(flags, 0);
  header.writeUInt32BE(raw.length, 1);
  return Buffer.concat([header, raw]);
}

/** Decode the JSON payload out of a data (flags=0) Connect envelope. */
function decodeConnectPayload(raw: Buffer): Record<string, unknown> {
  expect(raw.length).toBeGreaterThanOrEqual(5);
  const flags = raw.readUInt8(0);
  const size = raw.readUInt32BE(1);
  expect(flags).toBe(0);
  expect(raw.length).toBe(5 + size);
  return JSON.parse(raw.slice(5, 5 + size).toString("utf-8"));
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

async function createSandbox(): Promise<Sandbox> {
  handler = () => ({ status: 201, json: SANDBOX_DATA });
  const sb = await Sandbox.create({ config: makeConfig() });
  requests = [];
  return sb;
}

beforeAll(async () => {
  server = createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      const url = new URL(req.url ?? "/", "http://localhost");
      const record: RecordedRequest = {
        method: req.method ?? "",
        pathname: url.pathname,
        headers: req.headers,
        body: Buffer.concat(chunks),
      };
      requests.push(record);
      const out = handler(record);
      const headers: Record<string, string> = { ...(out.headers ?? {}) };
      let payload: string | Buffer = "";
      if (out.buffer !== undefined) {
        payload = out.buffer;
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

describe("Commands.run", () => {
  it("decodes base64 stdout and reports a zero exit code", async () => {
    const sb = await createSandbox();
    const stdout = Buffer.from("hello\nworld\n").toString("base64");
    handler = (req) => {
      expect(req.method).toBe("POST");
      expect(req.pathname).toBe("/process.Process/Start");
      expect(req.headers.host).toBe(`49983-${SANDBOX_ID}.${DOMAIN}`);
      expect(req.headers.authorization).toBe("Basic cm9vdDo=");
      const payload = decodeConnectPayload(req.body) as {
        process: { cmd: string; args: string[]; envs: Record<string, string>; cwd?: string };
      };
      expect(payload.process.cmd).toBe("/bin/bash");
      expect(payload.process.args).toEqual(["-l", "-c", "echo hello"]);
      expect(payload.process.envs).toEqual({ A: "B" });
      expect(payload.process.cwd).toBe("/work");
      const body = Buffer.concat([
        connectFrame(0, '{"event":{"start":{"pid":123}}}'),
        connectFrame(0, JSON.stringify({ event: { data: { stdout } } })),
        connectFrame(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
        connectFrame(0x02, "{}"),
      ]);
      return { status: 200, buffer: body };
    };

    const result = await sb.commands.run("echo hello", { cwd: "/work", envs: { A: "B" } });
    expect(result.stdout).toBe("hello\nworld\n");
    expect(result.stderr).toBe("");
    expect(result.exitCode).toBe(0);
    sb.close();
  });

  // envd reads Connect-Timeout-Ms as a hard wall-clock deadline, so a
  // non-positive one has already passed and the request is never answered.
  // Both values below arrive in ordinary use: 0 is how the e2b SDK spells "no
  // deadline", and NEVER_TIMEOUT is how this one does.
  it.each([
    ["zero", 0],
    ["NEVER_TIMEOUT", NEVER_TIMEOUT],
  ])("sends no Connect-Timeout-Ms for a %s timeout", async (_label, timeoutMs) => {
    const sb = await createSandbox();
    handler = (req) => {
      expect(req.headers["connect-timeout-ms"]).toBeUndefined();
      return {
        status: 200,
        buffer: Buffer.concat([
          connectFrame(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
          connectFrame(0x02, "{}"),
        ]),
      };
    };

    const result = await sb.commands.run("echo hi", { timeoutMs });
    expect(result.exitCode).toBe(0);
    sb.close();
  });

  it("still sends Connect-Timeout-Ms for a positive timeout", async () => {
    const sb = await createSandbox();
    handler = (req) => {
      expect(req.headers["connect-timeout-ms"]).toBe("30000");
      return {
        status: 200,
        buffer: Buffer.concat([
          connectFrame(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
          connectFrame(0x02, "{}"),
        ]),
      };
    };

    const result = await sb.commands.run("echo hi", { timeoutMs: 30_000 });
    expect(result.exitCode).toBe(0);
    sb.close();
  });

  it("decodes base64 stderr", async () => {
    const sb = await createSandbox();
    const stderr = Buffer.from("warn\nerror\n").toString("base64");
    handler = () => ({
      status: 200,
      buffer: Buffer.concat([
        connectFrame(0, JSON.stringify({ event: { data: { stderr } } })),
        connectFrame(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
        connectFrame(0x02, "{}"),
      ]),
    });

    const result = await sb.commands.run("echo warn >&2");
    expect(result.stdout).toBe("");
    expect(result.stderr).toBe("warn\nerror\n");
    expect(result.exitCode).toBe(0);
    sb.close();
  });

  it("preserves UTF-8 output split across data events", async () => {
    const sb = await createSandbox();
    const output = Buffer.concat([Buffer.alloc(32767, "a"), Buffer.from("\u4e2d", "utf-8")]);
    const stdout = [
      output.subarray(0, 32768).toString("base64"),
      output.subarray(32768).toString("base64"),
    ];
    const stderr = stdout.map((chunk) => chunk);
    handler = () => ({
      status: 200,
      buffer: Buffer.concat([
        connectFrame(0, JSON.stringify({ event: { data: { stdout: stdout[0] } } })),
        connectFrame(0, JSON.stringify({ event: { data: { stderr: stderr[0] } } })),
        connectFrame(0, JSON.stringify({ event: { data: { stdout: stdout[1] } } })),
        connectFrame(0, JSON.stringify({ event: { data: { stderr: stderr[1] } } })),
        connectFrame(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
        connectFrame(0x02, "{}"),
      ]),
    });

    const result = await sb.commands.run("printf data");
    const expected = "a".repeat(32767) + "\u4e2d";
    expect(result.stdout).toBe(expected);
    expect(result.stderr).toBe(expected);
    expect(result.stdout).not.toContain("\ufffd");
    expect(result.stderr).not.toContain("\ufffd");
    sb.close();
  });

  it("replaces genuinely invalid UTF-8", async () => {
    const sb = await createSandbox();
    const stdout = Buffer.from([0x6f, 0x6b, 0xff, 0xfe]).toString("base64");
    const stderr = Buffer.from([0xe4, 0xb8]).toString("base64");
    handler = () => ({
      status: 200,
      buffer: Buffer.concat([
        connectFrame(0, JSON.stringify({ event: { data: { stdout, stderr } } })),
        connectFrame(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
        connectFrame(0x02, "{}"),
      ]),
    });

    const result = await sb.commands.run("printf data");
    expect(result.stdout).toBe("ok\uFFFD\uFFFD");
    expect(result.stderr).toBe("\uFFFD");
    sb.close();
  });

  it("reports a non-zero exit code", async () => {
    const sb = await createSandbox();
    handler = () => ({
      status: 200,
      buffer: Buffer.concat([
        connectFrame(0, '{"event":{"end":{"exitCode":1,"exited":true}}}'),
        connectFrame(0x02, "{}"),
      ]),
    });
    const result = await sb.commands.run("false");
    expect(result.exitCode).toBe(1);
    sb.close();
  });

  it("propagates an error delivered on the end-of-stream frame", async () => {
    const sb = await createSandbox();
    handler = () => ({
      status: 200,
      buffer: connectFrame(
        0x02,
        '{"error":{"code":"internal","message":"boom"}}',
      ),
    });
    await expect(sb.commands.run("boom")).rejects.toThrow(/boom/);
    sb.close();
  });

  it("streams foreground stdout/stderr callbacks and forwards stdin", async () => {
    const sb = await createSandbox();
    const outs: string[] = [];
    const errs: string[] = [];
    handler = (req) => {
      const payload = decodeConnectPayload(req.body);
      expect(payload.stdin).toBe(true);
      return {
        status: 200,
        buffer: Buffer.concat([
          connectFrame(0, '{"event":{"start":{"pid":11}}}'),
          connectFrame(
            0,
            JSON.stringify({ event: { data: { stdout: Buffer.from("out\n").toString("base64") } } }),
          ),
          connectFrame(
            0,
            JSON.stringify({ event: { data: { stderr: Buffer.from("err\n").toString("base64") } } }),
          ),
          connectFrame(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
          connectFrame(0x02, "{}"),
        ]),
      };
    };

    const result = await sb.commands.run("echo out", {
      stdin: true,
      onStdout: (c) => outs.push(c),
      onStderr: (c) => errs.push(c),
    });
    expect(result).toEqual({ stdout: "out\n", stderr: "err\n", exitCode: 0 });
    expect(outs).toEqual(["out\n"]);
    expect(errs).toEqual(["err\n"]);
    sb.close();
  });
});

describe("Commands background & process control", () => {
  it("runs a background command, streams chunks, and collects CommandResult on wait", async () => {
    const sb = await createSandbox();
    const handleOut: string[] = [];
    const waitOut: string[] = [];
    const stderrOut: string[] = [];

    handler = (req) => {
      expect(req.pathname).toBe("/process.Process/Start");
      expect(req.headers["connect-timeout-ms"]).toBeUndefined();
      const payload = decodeConnectPayload(req.body) as {
        stdin: boolean;
        process: { cmd: string; args: string[]; envs: Record<string, string>; cwd?: string };
      };
      expect(payload.stdin).toBe(true);
      expect(payload.process.cwd).toBe("/work");
      expect(payload.process.envs).toEqual({ FOO: "bar" });
      return {
        status: 200,
        buffer: Buffer.concat([
          connectFrame(0, '{"event":{"start":{"pid":4242}}}'),
          connectFrame(
            0,
            JSON.stringify({ event: { data: { stdout: Buffer.from("hello ").toString("base64") } } }),
          ),
          connectFrame(
            0,
            JSON.stringify({ event: { data: { stderr: Buffer.from("warn\n").toString("base64") } } }),
          ),
          connectFrame(
            0,
            JSON.stringify({ event: { data: { stdout: Buffer.from("world\n").toString("base64") } } }),
          ),
          connectFrame(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
          connectFrame(0x02, "{}"),
        ]),
      };
    };

    const handle = await sb.commands.run("echo hello world", {
      background: true,
      stdin: true,
      cwd: "/work",
      envs: { FOO: "bar" },
      onStdout: (c) => handleOut.push(c),
      onStderr: (c) => stderrOut.push(c),
    });
    expect(handle).toBeInstanceOf(CommandHandle);
    expect(handle.pid).toBe(4242);
    expect(handle.exitCode).toBeNull();

    const result = await handle.wait({ onStdout: (c) => waitOut.push(c) });
    expect(result).toEqual({ stdout: "hello world\n", stderr: "warn\n", exitCode: 0 });
    expect(handle.exitCode).toBe(0);
    expect(handleOut).toEqual(["hello ", "world\n"]);
    expect(waitOut).toEqual(["hello ", "world\n"]);
    expect(stderrOut).toEqual(["warn\n"]);
    expect(await handle.wait()).toEqual(result);
    sb.close();
  });

  it("returns non-zero exit code on wait() without throwing", async () => {
    const sb = await createSandbox();
    handler = () => ({
      status: 200,
      buffer: Buffer.concat([
        connectFrame(0, '{"event":{"start":{"pid":77}}}'),
        connectFrame(
          0,
          JSON.stringify({ event: { data: { stderr: Buffer.from("boom\n").toString("base64") } } }),
        ),
        connectFrame(0, '{"event":{"end":{"exitCode":2,"exited":true,"error":"exit status 2"}}}'),
        connectFrame(0x02, "{}"),
      ]),
    });

    const handle = await sb.commands.run("exit 2", { background: true });
    const result = await handle.wait();
    expect(result).toEqual({ stdout: "", stderr: "boom\n", exitCode: 2 });
    expect(handle.error).toBe("exit status 2");
    sb.close();
  });

  it("supports async iteration with split multi-byte UTF-8 chunks", async () => {
    const sb = await createSandbox();
    const raw = Buffer.from("中文", "utf-8");
    handler = () => ({
      status: 200,
      buffer: Buffer.concat([
        connectFrame(0, '{"event":{"start":{"pid":101}}}'),
        connectFrame(
          0,
          JSON.stringify({ event: { data: { stdout: raw.subarray(0, 2).toString("base64") } } }),
        ),
        connectFrame(
          0,
          JSON.stringify({ event: { data: { stdout: raw.subarray(2).toString("base64") } } }),
        ),
        connectFrame(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
        connectFrame(0x02, "{}"),
      ]),
    });

    const handle = await sb.commands.run("echo 中文", { background: true });
    let combined = "";
    for await (const chunk of handle) {
      combined += chunk.stdout ?? "";
    }
    expect(combined).toBe("中文");
    expect(handle.exitCode).toBe(0);
    sb.close();
  });

  it("supports list, connect, sendStdin, closeStdin, and kill", async () => {
    const sb = await createSandbox();
    handler = (req) => {
      if (req.pathname === "/process.Process/List") {
        expect(req.headers["content-type"]).toBe("application/json");
        return {
          status: 200,
          json: {
            processes: [
              {
                pid: 500,
                tag: "web",
                config: {
                  cmd: "/bin/bash",
                  args: ["-l", "-c", "python -m http.server"],
                  envs: { PORT: "8000" },
                  cwd: "/app",
                },
              },
            ],
          },
        };
      }
      if (req.pathname === "/process.Process/Connect") {
        expect(decodeConnectPayload(req.body)).toEqual({ process: { pid: 500 } });
        expect(req.headers["connect-timeout-ms"]).toBeUndefined();
        return {
          status: 200,
          buffer: Buffer.concat([
            connectFrame(0, '{"event":{"start":{"pid":500}}}'),
            connectFrame(
              0,
              JSON.stringify({ event: { data: { stdout: Buffer.from("serving\n").toString("base64") } } }),
            ),
            connectFrame(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
            connectFrame(0x02, "{}"),
          ]),
        };
      }
      if (req.pathname === "/process.Process/SendInput") {
        expect(JSON.parse(req.body.toString("utf-8"))).toEqual({
          process: { pid: 500 },
          input: { stdin: Buffer.from("hello\n").toString("base64") },
        });
        return { status: 200, json: {} };
      }
      if (req.pathname === "/process.Process/CloseStdin") {
        expect(JSON.parse(req.body.toString("utf-8"))).toEqual({ process: { pid: 500 } });
        return { status: 200, json: {} };
      }
      if (req.pathname === "/process.Process/SendSignal") {
        expect(JSON.parse(req.body.toString("utf-8"))).toEqual({
          process: { pid: 500 },
          signal: "SIGNAL_SIGKILL",
        });
        return { status: 200, json: {} };
      }
      throw new Error(`unexpected path: ${req.pathname}`);
    };

    const procs = await sb.commands.list();
    expect(procs).toEqual([
      {
        pid: 500,
        cmd: "/bin/bash",
        args: ["-l", "-c", "python -m http.server"],
        envs: { PORT: "8000" },
        cwd: "/app",
        tag: "web",
      },
    ]);

    const handle = await sb.commands.connect(500);
    expect(handle.pid).toBe(500);
    await handle.sendStdin("hello\n");
    await handle.closeStdin();
    expect(await handle.kill()).toBe(true);
    const result = await handle.wait();
    expect(result).toEqual({ stdout: "serving\n", stderr: "", exitCode: 0 });
    sb.close();
  });

  it("returns false from kill() when process is not found and throws ApiError on 500", async () => {
    const sb = await createSandbox();
    handler = () => ({
      status: 404,
      json: { code: "not_found", message: "process 999 not found" },
    });
    expect(await sb.commands.kill(999)).toBe(false);

    handler = () => ({ status: 500, json: { message: "boom" } });
    await expect(sb.commands.kill(999)).rejects.toThrow(ApiError);
    sb.close();
  });

  it("throws CubeSandboxError if background stream closes before start event", async () => {
    const sb = await createSandbox();
    handler = () => ({
      status: 200,
      buffer: connectFrame(0x02, "{}"),
    });
    await expect(sb.commands.run("echo hi", { background: true })).rejects.toThrow(
      CubeSandboxError,
    );
    sb.close();
  });

  it("does not treat a misrouted 404 HTML page as not_found in kill()", async () => {
    const sb = await createSandbox();
    handler = () => ({
      status: 404,
      headers: { "content-type": "text/html; charset=utf-8" },
      buffer: Buffer.from("<!DOCTYPE html><html><body>404 Not Found</body></html>", "utf-8"),
    });
    await expect(sb.commands.kill(999)).rejects.toThrow(/CUBE_PROXY_NODE_IP/);
    sb.close();
  });

  it("rejects a misrouted 200 HTML page in list()", async () => {
    const sb = await createSandbox();
    handler = () => ({
      status: 200,
      headers: { "content-type": "text/html; charset=utf-8" },
      buffer: Buffer.from("<!DOCTYPE html><html><body>Cube Web UI</body></html>", "utf-8"),
    });
    await expect(sb.commands.list()).rejects.toThrow(/received HTML instead of a Connect response/);
    sb.close();
  });

  it("skips leading keepalive frames before start event", async () => {
    const sb = await createSandbox();
    handler = () => ({
      status: 200,
      buffer: Buffer.concat([
        connectFrame(0, '{"event":{"keepalive":{}}}'),
        connectFrame(0, '{"event":{"start":{"pid":321}}}'),
        connectFrame(
          0,
          JSON.stringify({ event: { data: { stdout: Buffer.from("ok\n").toString("base64") } } }),
        ),
        connectFrame(0, '{"event":{"end":{"exitCode":0,"exited":true}}}'),
        connectFrame(0x02, "{}"),
      ]),
    });
    const handle = await sb.commands.run("echo ok", { background: true });
    expect(handle.pid).toBe(321);
    const result = await handle.wait();
    expect(result).toEqual({ stdout: "ok\n", stderr: "", exitCode: 0 });
    sb.close();
  });
});
