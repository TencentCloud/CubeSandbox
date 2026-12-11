// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

import { createServer, type IncomingHttpHeaders, type Server } from "node:http";
import type { AddressInfo } from "node:net";

import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from "vitest";

import { Config } from "../src/config.js";
import { TemplateNotFoundError } from "../src/exceptions.js";
import { Template } from "../src/index.js";

interface RecordedRequest {
  method: string;
  pathname: string;
  headers: IncomingHttpHeaders;
  body: Buffer;
}

interface MockResponse {
  status?: number;
  json?: unknown;
  text?: string;
}

type Handler = (req: RecordedRequest) => MockResponse;

let server: Server;
let port: number;
let requests: RecordedRequest[] = [];
let handler: Handler = () => ({ status: 200, json: {} });

function makeConfig(): Config {
  return new Config({ apiUrl: `http://127.0.0.1:${port}` });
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
      const headers: Record<string, string> = {};
      let payload = "";
      if (out.text !== undefined) {
        payload = out.text;
      } else if (out.json !== undefined) {
        payload = JSON.stringify(out.json);
        headers["content-type"] = "application/json";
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

describe("Template.list", () => {
  it("returns parsed TemplateInfo objects", async () => {
    handler = (req) => {
      expect(req.method).toBe("GET");
      expect(req.pathname).toBe("/templates");
      return {
        status: 200,
        json: [{ templateID: "tpl-a", status: "READY", aliases: ["alpha"] }],
      };
    };
    const templates = await Template.list({ config: makeConfig() });
    expect(templates).toHaveLength(1);
    expect(templates[0].templateId).toBe("tpl-a");
    expect(templates[0].status).toBe("READY");
    expect(templates[0].name).toBe("alpha");
  });
});

describe("Template.get", () => {
  it.each([
    [{ envdVersion: "0.5.11" }, "0.5.11"],
    [{}, null],
  ])("preserves the optional envd version from %j", async (fields, expected) => {
    handler = () => ({ json: { templateID: "tpl-envd", status: "READY", ...fields } });
    const info = await Template.get("tpl-envd", { config: makeConfig() });
    expect(info.envdVersion).toBe(expected);
  });

  it("fetches a single template and parses network fields", async () => {
    handler = (req) => {
      expect(req.pathname).toBe("/templates/tpl-network");
      return {
        status: 200,
        json: {
          templateID: "tpl-network",
          status: "READY",
          networkType: "tap",
          allowInternetAccess: false,
        },
      };
    };
    const info = await Template.get("tpl-network", { config: makeConfig() });
    expect(info.templateId).toBe("tpl-network");
    expect(info.networkType).toBe("tap");
    expect(info.allowInternetAccess).toBe(false);
  });

  it("parses aliases and falls back to aliases[0] for name", async () => {
    handler = () => ({
      status: 200,
      json: {
        templateID: "tpl-alias",
        status: "READY",
        aliases: ["my-alias"],
      },
    });
    const info = await Template.get("tpl-alias", { config: makeConfig() });
    expect(info.name).toBe("my-alias");
  });

  it("exposes empty aliases array when server omits it", async () => {
    handler = () => ({
      status: 200,
      json: { templateID: "tpl-noalias", status: "READY" },
    });
    const info = await Template.get("tpl-noalias", { config: makeConfig() });
    expect(info.name).toBe("");
  });
});

describe("Template.build", () => {
  it("rejects when no image is provided", async () => {
    await expect(Template.build({ config: makeConfig() })).rejects.toThrow(/image/);
  });

  it("POSTs to /templates with the image and returns a build", async () => {
    handler = (req) => {
      expect(req.method).toBe("POST");
      expect(req.pathname).toBe("/templates");
      const body = JSON.parse(req.body.toString());
      expect(body.image).toBe("python:3.11-slim");
      return {
        status: 200,
        json: {
          jobID: "job-001",
          templateID: "tpl-python",
          status: "running",
          phase: "Pulling",
          progress: 10,
        },
      };
    };
    const build = await Template.build({ image: "python:3.11-slim", config: makeConfig() });
    expect(build.buildId).toBe("job-001");
    expect(build.jobId).toBe("job-001");
    expect(build.templateId).toBe("tpl-python");
    expect(build.status).toBe("running");
  });

  it("forwards name into the request body when provided", async () => {
    handler = (req) => {
      const body = JSON.parse(req.body.toString());
      expect(body.name).toBe("my-alias");
      expect(body.image).toBe("python:3.11-slim");
      return { status: 200, json: { jobID: "job-name", templateID: "tpl-name" } };
    };
    await Template.build({ image: "python:3.11-slim", name: "my-alias", config: makeConfig() });
  });

  it("omits name when undefined", async () => {
    handler = (req) => {
      const body = JSON.parse(req.body.toString());
      expect(body.name).toBeUndefined();
      return { status: 200, json: { jobID: "j", templateID: "t" } };
    };
    await Template.build({ image: "python:3.11-slim", config: makeConfig() });
  });

  it("forwards backend into the request body when provided", async () => {
    const warnSpy = vi.spyOn(process, "emitWarning").mockImplementation(() => {});
    try {
      handler = (req) => {
        const body = JSON.parse(req.body.toString());
        expect(body.backend).toBe("s3");
        return { status: 200, json: { jobID: "job-backend", templateID: "tpl-backend" } };
      };
      await Template.build({ image: "python:3.11-slim", backend: "s3", config: makeConfig() });
      expect(warnSpy).toHaveBeenCalledTimes(1);
      expect(warnSpy).toHaveBeenCalledWith(
        expect.stringContaining("v1.0.0"),
        expect.objectContaining({
          code: "CUBESANDBOX_S3_DEPRECATED",
          type: "DeprecationWarning",
        }),
      );
    } finally {
      warnSpy.mockRestore();
    }
  });

  it("warns case-insensitively on backend=' S3 ' and stays silent for backend='jfs'", async () => {
    const warnSpy = vi.spyOn(process, "emitWarning").mockImplementation(() => {});
    try {
      handler = () => ({ status: 200, json: { jobID: "job-backend", templateID: "tpl-backend" } });
      await Template.build({ image: "python:3.11-slim", backend: " S3 ", config: makeConfig() });
      expect(warnSpy).toHaveBeenCalledTimes(1);

      await Template.build({ image: "python:3.11-slim", backend: "jfs", config: makeConfig() });
      expect(warnSpy).toHaveBeenCalledTimes(1);
    } finally {
      warnSpy.mockRestore();
    }
  });

  it("forwards user into the request body when provided", async () => {
    handler = (req) => {
      const body = JSON.parse(req.body.toString());
      expect(body.user).toBe("1000:1000");
      return { status: 200, json: { jobID: "job-user", templateID: "tpl-user" } };
    };
    await Template.build({ image: "python:3.11-slim", user: "1000:1000", config: makeConfig() });
  });

  it("omits backend when undefined", async () => {
    handler = (req) => {
      const body = JSON.parse(req.body.toString());
      expect(body.backend).toBeUndefined();
      expect(body.user).toBeUndefined();
      expect(body.maxCpu).toBeUndefined();
      expect(body.maxMemory).toBeUndefined();
      return { status: 200, json: { jobID: "j", templateID: "t" } };
    };
    await Template.build({ image: "python:3.11-slim", config: makeConfig() });
  });

  it("forwards maxCpuCount and maxMemoryMb into maxCpu and maxMemory", async () => {
    handler = (req) => {
      const body = JSON.parse(req.body.toString());
      expect(body.cpu).toBe(2000);
      expect(body.memory).toBe(1024);
      expect(body.maxCpu).toBe(8000);
      expect(body.maxMemory).toBe(4096);
      return { status: 200, json: { jobID: "job-resize", templateID: "tpl-resize" } };
    };
    await Template.build({
      image: "python:3.11-slim",
      cpuCount: 2000,
      memoryMb: 1024,
      maxCpuCount: 8000,
      maxMemoryMb: 4096,
      config: makeConfig(),
    });
  });
});

describe("Template.rebuild", () => {
  it("POSTs an empty body to /templates/:id by default", async () => {
    handler = (req) => {
      expect(req.method).toBe("POST");
      expect(req.pathname).toBe("/templates/tpl-python");
      expect(JSON.parse(req.body.toString())).toEqual({});
      return {
        status: 200,
        json: { jobID: "job-002", templateID: "tpl-python", status: "running" },
      };
    };
    const build = await Template.rebuild("tpl-python", { config: makeConfig() });
    expect(build.jobId).toBe("job-002");
    expect(build.templateId).toBe("tpl-python");
    expect(build.status).toBe("running");
  });

  it("forwards extra fields into the request body", async () => {
    handler = (req) => {
      expect(JSON.parse(req.body.toString())).toEqual({ force: true });
      return { status: 200, json: { jobID: "job-003" } };
    };
    const build = await Template.rebuild("tpl-x", { extra: { force: true }, config: makeConfig() });
    expect(build.jobId).toBe("job-003");
  });

  it("maps a 404 to TemplateNotFoundError", async () => {
    handler = () => ({ status: 404, json: { message: "template not found" } });
    await expect(Template.rebuild("tpl-missing", { config: makeConfig() })).rejects.toBeInstanceOf(
      TemplateNotFoundError,
    );
  });
});

describe("Template.setAlias", () => {
  it("PUTs alias to /templates/:id/alias and parses the response", async () => {
    handler = (req) => {
      expect(req.method).toBe("PUT");
      expect(req.pathname).toBe("/templates/tpl-1/alias");
      expect(JSON.parse(req.body.toString())).toEqual({ alias: "my-alias" });
      return {
        status: 200,
        json: { templateID: "tpl-1", aliases: ["my-alias"], status: "READY" },
      };
    };
    const info = await Template.setAlias("tpl-1", "my-alias", { config: makeConfig() });
    expect(info.templateId).toBe("tpl-1");
    expect(info.name).toBe("my-alias");
  });

  it("sends an empty alias string when clearing (null)", async () => {
    handler = (req) => {
      expect(JSON.parse(req.body.toString())).toEqual({ alias: "" });
      return { status: 200, json: { templateID: "tpl-1", aliases: [] } };
    };
    const info = await Template.setAlias("tpl-1", null, { config: makeConfig() });
    expect(info.name).toBe("");
  });
});

describe("Template.getBuildLogs", () => {
  it("GETs the build logs endpoint and returns the payload", async () => {
    handler = (req) => {
      expect(req.method).toBe("GET");
      expect(req.pathname).toBe("/templates/tpl-python/builds/job-001/logs");
      return { status: 200, json: { logs: ["step 1", "step 2"] } };
    };
    const logs = await Template.getBuildLogs("tpl-python", "job-001", { config: makeConfig() });
    expect(logs.logs).toEqual(["step 1", "step 2"]);
  });
});

describe("Template.getBuildStatus", () => {
  it("GETs the build status endpoint", async () => {
    handler = (req) => {
      expect(req.pathname).toBe("/templates/tpl-python/builds/job-001/status");
      return { status: 200, json: { buildID: "job-001", status: "succeeded" } };
    };
    const build = await Template.getBuildStatus("tpl-python", "job-001", {
      config: makeConfig(),
    });
    expect(build.buildId).toBe("job-001");
    expect(build.status).toBe("succeeded");
  });
});

describe("Template.delete", () => {
  it("DELETEs the template", async () => {
    handler = (req) => {
      expect(req.method).toBe("DELETE");
      expect(req.pathname).toBe("/templates/tpl-old");
      return { status: 204 };
    };
    await Template.delete("tpl-old", { config: makeConfig() });
    expect(requests).toHaveLength(1);
  });
});
