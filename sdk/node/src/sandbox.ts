// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

import { randomUUID } from "node:crypto";

import { fetch, type Dispatcher } from "undici";

import { Commands, ENVD_PORT } from "./commands.js";
import { Config, NEVER_TIMEOUT, resolveConfig, type ConfigOptions } from "./config.js";
import {
  ApiError,
  AuthenticationError,
  CubeSandboxError,
  SandboxNotFoundError,
  TemplateNotFoundError,
  VolumeNotFoundError,
} from "./exceptions.js";
import { Filesystem } from "./filesystem.js";
import { Execution, SnapshotInfo } from "./models.js";
import {
  normalizeRulesArg,
  serializeRule,
  validateAllowOutDomainsRequireDenyAll,
  type NetworkRules,
} from "./policy.js";
import { Pty } from "./pty.js";
import { createIdleTimeout, parseNdjsonStream, type RunCodeCallbacks } from "./stream.js";
import { buildDataDispatcher, controlFetch, dataScheme } from "./transport.js";
import {
  resolveVolumeId,
  serializeVolumeMounts,
  validateMountPath,
  type VolumeMountsArg,
} from "./volume.js";

export const JUPYTER_PORT = 49999;
/** Port the in-sandbox ``mcp-gateway`` listens on (E2B-compatible). */
export const MCP_PORT = 50005;
export const MCP_TOKEN_PATH = "/etc/mcp-gateway/.token";
/**
 * How long `mcp-gateway --config` may take, in seconds, matching the E2B
 * SDK's default command timeout. Pre-install servers in the template.
 */
export const MCP_STARTUP_TIMEOUT_S = 60;

/**
 * E2B-compatible MCP server configuration keyed by server name, e.g.
 * ``{ duckduckgo: {}, arxiv: { storagePath: "/" } }``. Keys of the form
 * ``github/<owner>/<repo>`` take a {@link GitHubMcpServerConfig}.
 */
export type McpServer = Record<string, Record<string, unknown> | GitHubMcpServerConfig>;

/** Configuration for a server cloned from GitHub (``github/<owner>/<repo>``). */
export interface GitHubMcpServerConfig {
  /** Command that starts a stdio MCP server, run in the repository root. */
  runCmd: string;
  /** Command that installs dependencies, run once in the repository root. */
  installCmd?: string;
  /** Environment variables for the MCP server process. */
  envs?: Record<string, string>;
}

function shellQuote(value: string): string {
  return `'${value.replace(/'/g, `'\\''`)}'`;
}

/** Egress network policy passed to {@link Sandbox.create}. */
export interface NetworkOptions {
  /**
   * Allowed outbound targets: IPv4 addresses/CIDRs, domains, or entries limited
   * to one port and protocol (`"<ip|domain>:<port>:tcp"`, `":udp"`,
   * `"<ip|domain>:icmp"`; a CubeSandbox extension). Domains, port-scoped ones
   * included, require deny-all.
   */
  allowOut?: string[];
  denyOut?: string[];
  allowPublicTraffic?: boolean;
  /** Host authority forwarded to user services. `${PORT}` expands per request. */
  maskRequestHost?: string;
  rules?: NetworkRules;
}

/** Sandbox auto-resume lifecycle, mirroring the e2b SDK's ``lifecycle``. */
export interface LifecycleOptions {
  onTimeout?: "kill" | "pause";
  autoResume?: boolean;
}

/** Options for {@link Sandbox.create}. */
/**
 * Desired egress policy for {@link Sandbox.updateNetwork}, carrying
 * `allowInternetAccess` alongside the rest rather than beside the object.
 *
 * This mirrors E2B's `SandboxNetworkUpdate` so code written against either SDK
 * works unchanged. It differs from {@link CreateOptions}, where the flag is a
 * sibling of `network` — E2B's create draws the same line, and following it
 * matters more than being internally symmetric.
 *
 * The whole object is the desired state, not a patch: an omitted field is
 * cleared rather than left as it was. `allowInternetAccess` is presence-based —
 * omitting it is not the same as sending `true`.
 */
export interface UpdateNetworkOptions extends NetworkOptions {
  allowInternetAccess?: boolean;
}

export interface CreateOptions {
  template?: string;
  /** Alias for {@link CreateOptions.template}, matching the Issue #760 / E2B shape. */
  templateId?: string;
  timeout?: number;
  envVars?: Record<string, string>;
  metadata?: Record<string, string>;
  allowInternetAccess?: boolean;
  network?: NetworkOptions;
  lifecycle?: LifecycleOptions;
  /**
   * Persistent volumes to mount at creation — an e2b-style mapping of mount
   * path → volume (a `Volume`/`VolumeInfo` instance or volume-ID string, or a
   * `VolumeMount` wrapper for the read-only Cube extension):
   *
   * ```ts
   * volumeMounts: { "/workspace": vol, "/dataset": new VolumeMount(vol2, { readOnly: true }) }
   * ```
   */
  volumeMounts?: VolumeMountsArg;
  /**
   * MCP servers to start inside the sandbox through ``mcp-gateway``. When set
   * without ``template``, ``config.mcpTemplateId`` (``mcp-gateway``) is tried
   * first and ``config.templateId`` is used only if that template does not exist.
   * Connect with {@link Sandbox.getMcpUrl} and {@link Sandbox.getMcpToken}.
   */
  mcp?: McpServer;
  /**
   * Optional requested CPU in **millicores** (NOT vCPU count — e.g. `4000` = 4 vCPUs;
   * must be a whole vCPU multiple of `1000` within template `[cpu, maxCpu]`, x86_64 only).
   */
  cpuCount?: number;
  /** Optional requested memory in MiB (within template `[memory, maxMemory]`, 128 MiB step, x86_64 only). */
  memoryMb?: number;
  /**
   * Optional target rootfs size as a Kubernetes quantity string in 512 MiB
   * steps, up to 1 PiB (e.g. `"2560Mi"`, `"20Gi"`). Scale-up only against the
   * template or snapshot baseline; shrinking is rejected. Sent as CubeAPI
   * `rootfsSize`.
   */
  rootfsSize?: string;
  config?: Config | ConfigOptions;
  /** Extra fields forwarded verbatim into the create request body. */
  extra?: Record<string, unknown>;

  // ── Inline config overrides ───────────────────────────────────────────────
  // Convenience fields so callers can pass connection settings directly on
  // `create` (as shown in Issue #760) instead of nesting them under `config`.
  // Precedence: these flat fields > `config` > `CUBE_*` env vars.
  /** CubeAPI management-plane address. Overrides ``config``/``CUBE_API_URL``. */
  apiUrl?: string;
  /** CubeProxy node IP; bypasses DNS for ``*.cube.app``. Overrides ``config``/``CUBE_PROXY_NODE_IP``. */
  proxyNodeIp?: string | null;
  /** CubeProxy HTTP port. Overrides ``config``/``CUBE_PROXY_PORT_HTTP``. */
  proxyPort?: number;
  /** Data-plane scheme (``http`` / ``https``). Overrides ``config``/``CUBE_PROXY_SCHEME``. */
  proxyScheme?: string;
  /** Sandbox domain suffix. Overrides ``config``/``CUBE_SANDBOX_DOMAIN``. */
  sandboxDomain?: string;
  /** Per-request connect timeout in milliseconds. Overrides ``config``. */
  requestTimeoutMs?: number;
}

/** Options for {@link Sandbox.runCode}. */
export interface RunCodeOptions extends RunCodeCallbacks {
  language?: string;
  envs?: Record<string, string>;
  /**
   * Idle (read) timeout in milliseconds. The timer resets on every chunk
   * received, so long-running executions that keep producing output are not
   * aborted — only a stream that goes silent for longer than this is. Mirrors
   * the Python SDK's read timeout. Default: no timeout.
   */
  timeoutMs?: number;
  /**
   * Alias for {@link RunCodeOptions.timeoutMs} (also milliseconds), matching
   * the Issue #760 / E2B shape. {@link RunCodeOptions.timeoutMs} wins when both
   * are set.
   */
  timeout?: number;
}

/** Options for {@link Sandbox.pause}. */
export interface PauseOptions {
  wait?: boolean;
  timeoutMs?: number;
  intervalMs?: number;
}

/** Options for {@link Sandbox.waitPauseRemoteReady}. */
export interface WaitPauseRemoteReadyOptions {
  timeoutMs?: number;
  intervalMs?: number;
}

/** Options for {@link Sandbox.listSnapshots}. */
export interface ListSnapshotsOptions {
  sandboxId?: string;
  limit?: number;
  nextToken?: string;
  name?: string;
  config?: Config | ConfigOptions;
}

/** Options for {@link Sandbox.waitSnapshotRemoteReady}. */
export interface WaitSnapshotRemoteReadyOptions {
  timeoutMs?: number;
  pollIntervalMs?: number;
  config?: Config | ConfigOptions;
}

export interface CreateSnapshotOptions {
  /** Lifetime from READY, in seconds. Zero or omitted means no expiration. */
  ttlSeconds?: number;
}

const VALID_ON_TIMEOUT = ["kill", "pause"] as const;

/** Fork request budget: CubeAPI's FORK_ROUTE_TIMEOUT (1560 s) plus headroom. */
const FORK_REQUEST_TIMEOUT_MS = 1_600_000;

function serializeLifecycle(lifecycle: LifecycleOptions): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  if (lifecycle.onTimeout !== undefined) {
    if (!VALID_ON_TIMEOUT.includes(lifecycle.onTimeout)) {
      throw new Error(
        `lifecycle.onTimeout must be one of ${JSON.stringify(VALID_ON_TIMEOUT)}, ` +
          `got ${JSON.stringify(lifecycle.onTimeout)}`,
      );
    }
    out.onTimeout = lifecycle.onTimeout;
  }
  if (lifecycle.autoResume !== undefined) {
    out.autoResume = Boolean(lifecycle.autoResume);
  }
  return out;
}

function normalizeRootfsSize(rootfsSize: unknown): string | undefined {
  if (rootfsSize === undefined) {
    return undefined;
  }
  if (typeof rootfsSize !== "string") {
    throw new TypeError(`rootfsSize must be a string, got ${typeof rootfsSize}`);
  }
  const trimmed = rootfsSize.trim();
  if (!trimmed) {
    throw new Error("rootfsSize must not be empty");
  }
  return trimmed;
}

async function errorMessageFromResponse(resp: {
  status: number;
  text: () => Promise<string>;
}): Promise<string> {
  let text = "";
  try {
    text = await resp.text();
  } catch {
    text = "";
  }
  if (text) {
    try {
      const body = JSON.parse(text);
      const msg = body?.message ?? body?.detail;
      if (typeof msg === "string" && msg) {
        return msg;
      }
    } catch {
      // not JSON — fall through to raw (truncated) text
    }
    // Cap non-JSON bodies (HTML error pages, stack traces, internal IPs) so an
    // opaque upstream response can't bloat or leak into the thrown message.
    const trimmed = text.trim();
    const capped = trimmed.length > 500 ? `${trimmed.slice(0, 500)}… (truncated)` : trimmed;
    return capped ? `HTTP ${resp.status}: ${capped}` : `HTTP ${resp.status}`;
  }
  return `HTTP ${resp.status}`;
}

async function checkControlResponse(resp: {
  ok: boolean;
  status: number;
  text: () => Promise<string>;
}): Promise<void> {
  if (resp.ok) {
    return;
  }
  const msg = await errorMessageFromResponse(resp);
  const code = resp.status;
  if (code === 401 || code === 403) {
    throw new AuthenticationError(msg, code);
  }
  if (code === 404) {
    const lower = msg.toLowerCase();
    if (lower.includes("template")) {
      throw new TemplateNotFoundError(msg, code);
    }
    if (lower.includes("volume not found")) {
      throw new VolumeNotFoundError(msg, code);
    }
    throw new SandboxNotFoundError(msg, code);
  }
  throw new ApiError(msg, code);
}

function isTemplateNotFound(status: number, body: string): boolean {
  // Older CubeAPI builds relay CubeMaster's 130404 without mapping it to 404.
  const text = body.toLowerCase();
  return (status === 404 && text.includes("template")) || text.includes("130404");
}

/**
 * Translate NetworkOptions into the API's camelCase network object, running the
 * same client-side validation the server applies. Shared by sandbox creation
 * and `Sandbox.updateNetwork` so both accept identical input.
 */
function buildNetworkPayload(
  net: NetworkOptions,
  internetAccessDisabled: boolean,
): Record<string, unknown> {
  validateAllowOutDomainsRequireDenyAll(net.allowOut, net.denyOut, internetAccessDisabled);
  const wire: Record<string, unknown> = {};
  if (net.allowOut !== undefined) wire.allowOut = net.allowOut;
  if (net.denyOut !== undefined) wire.denyOut = net.denyOut;
  if (net.allowPublicTraffic !== undefined) {
    wire.allowPublicTraffic = net.allowPublicTraffic;
  }
  if (net.maskRequestHost !== undefined) {
    wire.maskRequestHost = net.maskRequestHost;
  }
  if (net.rules) {
    const normalized = normalizeRulesArg(net.rules);
    if (normalized.length > 0) {
      wire.rules = normalized.map((rule, index) => serializeRule(rule, index));
    }
  }
  return wire;
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

/**
 * How long connect() and resume() keep calling while a resume continues on
 * the server. It outlasts the server's resume budget (create_timeout_insec,
 * 600s by default, starting once the per-sandbox lock is acquired) plus a
 * lock wait (one in-flight resume or pause, at most that same budget) and
 * bookkeeping. An operator who raises create_timeout_insec above ~600s
 * should pass their own deadline of about twice that value; no request runs
 * past this budget.
 */
const RESUME_RETRY_BUDGET_MS = 720_000;
/**
 * One pause/resume/connect/volume-attach call outlasts CubeAPI's 120s
 * lifecycle route budget (110s resume budget), with the same headroom Python uses.
 */
const LIFECYCLE_REQUEST_TIMEOUT_MS = 160_000;
/** Delay used when Retry-After is missing or unusable, and its cap. */
const DEFAULT_RETRY_AFTER_MS = 2_000;
const MAX_RETRY_AFTER_MS = 60_000;

/**
 * Delay CubeAPI asks for before the next call, or undefined for a final
 * answer. It asks with 503 + Retry-After (connect: the resume continues on
 * the server, or another lifecycle operation holds the sandbox) and, for
 * resume, with 202. Retry-After may be seconds or an HTTP date; it is capped
 * at 60s, and a missing, invalid, negative or past value means 2s.
 */
function retryAfterMs(
  resp: { status: number; headers: { get(name: string): string | null } },
  acceptedPending: boolean,
): number | undefined {
  const header = resp.headers.get("retry-after");
  if (!((acceptedPending && resp.status === 202) || (resp.status === 503 && header !== null))) {
    return undefined;
  }
  const value = (header ?? "").trim();
  let ms = value === "" ? Number.NaN : Number(value) * 1000;
  if (Number.isNaN(ms)) {
    ms = Date.parse(value) - Date.now();
  }
  if (!Number.isFinite(ms) || ms <= 0) {
    return DEFAULT_RETRY_AFTER_MS;
  }
  return Math.min(ms, MAX_RETRY_AFTER_MS);
}

/**
 * POSTs a resume or connect until CubeAPI's answer is final; see retryAfterMs.
 * No request runs past the retry budget, and when the next wait would not fit
 * the last answer is returned as is. sawAccepted reports any 202.
 */
async function postUntilSettled(
  cfg: Config,
  url: string,
  body: unknown,
  acceptedPending: boolean,
): Promise<{ resp: Awaited<ReturnType<typeof controlFetch>>; sawAccepted: boolean }> {
  const deadline = Date.now() + RESUME_RETRY_BUDGET_MS;
  let sawAccepted = false;
  for (;;) {
    const remaining = deadline - Date.now();
    const resp = await controlFetch(cfg, url, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
      signal: AbortSignal.timeout(
        Math.max(Math.min(Math.max(cfg.requestTimeoutMs, LIFECYCLE_REQUEST_TIMEOUT_MS), remaining), 100),
      ),
    });
    if (resp.status === 202) {
      sawAccepted = true;
    }
    const wait = retryAfterMs(resp, acceptedPending);
    if (wait === undefined || Date.now() + wait >= deadline) {
      return { resp, sawAccepted };
    }
    await resp.text().catch(() => "");
    await sleep(wait);
  }
}

class CloneCleanup {
  private readonly released = new Set<string>();
  private cleanupStarted = false;

  constructor(
    private readonly snapshotId: string,
    private remaining: number,
    private readonly config: Config,
  ) {}

  async release(sandboxId: string): Promise<void> {
    if (this.released.has(sandboxId)) return;
    this.released.add(sandboxId);
    this.remaining -= 1;
    if (this.remaining !== 0) return;
    await this.cleanup();
  }

  async cleanup(): Promise<void> {
    if (this.cleanupStarted) return;
    this.cleanupStarted = true;
    try {
      await Sandbox.deleteSnapshot(this.snapshotId, { config: this.config });
    } catch {
      // best-effort snapshot cleanup
    }
  }
}

/**
 * Resolve the effective {@link Config} for {@link Sandbox.create}, merging the
 * inline config overrides on {@link CreateOptions} over ``options.config`` over
 * the ``CUBE_*`` environment defaults. Flat fields win when defined.
 */
function resolveCreateConfig(options: CreateOptions): Config {
  const base: ConfigOptions =
    options.config instanceof Config
      ? {
          apiUrl: options.config.apiUrl,
          apiKey: options.config.apiKey,
          templateId: options.config.templateId,
          mcpTemplateId: options.config.mcpTemplateId,
          proxyNodeIp: options.config.proxyNodeIp,
          proxyPort: options.config.proxyPort,
          proxyScheme: options.config.proxyScheme,
          sandboxDomain: options.config.sandboxDomain,
          timeout: options.config.timeout,
          requestTimeoutMs: options.config.requestTimeoutMs,
        }
      : { ...(options.config ?? {}) };

  if (options.apiUrl !== undefined) base.apiUrl = options.apiUrl;
  if (options.proxyNodeIp !== undefined) base.proxyNodeIp = options.proxyNodeIp;
  if (options.proxyPort !== undefined) base.proxyPort = options.proxyPort;
  if (options.proxyScheme !== undefined) base.proxyScheme = options.proxyScheme;
  if (options.sandboxDomain !== undefined) base.sandboxDomain = options.sandboxDomain;
  if (options.requestTimeoutMs !== undefined) base.requestTimeoutMs = options.requestTimeoutMs;

  return new Config(base);
}

/**
 * A CubeSandbox code-execution environment.
 *
 * Example:
 * ```ts
 * const sb = await Sandbox.create();
 * await sb.runCode("x = 1");
 * const result = await sb.runCode("x + 1");
 * console.log(result.text); // "2"
 * await sb.kill();
 * ```
 */
export class Sandbox {
  /** Raw create/connect response payload (backend wire shape). */
  private readonly _data: Record<string, any>;
  readonly config: Config;

  private _dataDispatcher: Dispatcher | undefined;
  private _dataDispatcherBuilt = false;
  private readonly _commands: Commands;
  private readonly _files: Filesystem;
  private readonly _pty: Pty;
  private _cloneCleanup: CloneCleanup | undefined;
  private _mcpToken: string | undefined;

  constructor(data: Record<string, any>, config: Config) {
    this._data = data;
    this.config = config;
    this._commands = new Commands(this);
    this._files = new Filesystem(this);
    this._pty = new Pty(this);
  }

  get sandboxId(): string {
    return this._data.sandboxID;
  }

  get templateId(): string {
    return this._data.templateID;
  }

  get domain(): string {
    return this._data.domain || this.config.sandboxDomain;
  }

  /**
   * Per-sandbox token returned when ``network.allowPublicTraffic=false``. Sent
   * as both the ``e2b-traffic-access-token`` and ``cube-traffic-access-token``
   * headers on every request to the sandbox's public URL (CubeProxy accepts
   * either). ``null`` for publicly reachable sandboxes.
   */
  get trafficAccessToken(): string | null {
    return this._data.trafficAccessToken || null;
  }

  get envdAccessToken(): string | undefined {
    return this._data.envdAccessToken;
  }

  get commands(): Commands {
    return this._commands;
  }

  get files(): Filesystem {
    return this._files;
  }

  /** PTY (pseudo-terminal) namespace: ``create``/``connect``/``kill``/… */
  get pty(): Pty {
    return this._pty;
  }

  /** Return the virtual hostname for a sandbox port, e.g. ``49999-<id>.cube.app``. */
  getHost(port: number): string {
    return `${port}-${this.sandboxId}.${this.domain}`;
  }

  /** Data-plane URL for an envd/jupyter port and path. */
  dataUrl(port: number, path: string): string {
    return `${dataScheme(this.config)}://${this.getHost(port)}${path}`;
  }

  /** Lazily-built undici dispatcher for data-plane (CubeProxy) requests. */
  get dataDispatcher(): Dispatcher | undefined {
    if (!this._dataDispatcherBuilt) {
      this._dataDispatcher = buildDataDispatcher(this.config);
      this._dataDispatcherBuilt = true;
    }
    return this._dataDispatcher;
  }

  /** Headers required on every CubeProxy data-plane request. */
  trafficTokenHeaders(): Record<string, string> {
    const token = this.trafficAccessToken;
    return token
      ? { "e2b-traffic-access-token": token, "cube-traffic-access-token": token }
      : {};
  }

  // ── Class methods ─────────────────────────────────────────────────────────

  /** POST /sandboxes — create a new sandbox. */
  static async create(options: CreateOptions = {}): Promise<Sandbox> {
    const cfg = resolveCreateConfig(options);
    const explicit = options.template || options.templateId;
    // A templateID in `extra` is an explicit choice: it is sent verbatim,
    // without the MCP template fallback.
    const extraTemplate = options.extra !== undefined && "templateID" in options.extra;
    const fallback = !explicit && !extraTemplate && options.mcp !== undefined;
    const templates = explicit
      ? [explicit]
      : [...new Set((fallback ? [cfg.mcpTemplateId, cfg.templateId] : [cfg.templateId]).filter(Boolean))];
    if (templates.length === 0) {
      throw new Error(
        "template is required. Set CUBE_TEMPLATE_ID or pass template/templateId",
      );
    }

    const payload: Record<string, unknown> = { templateID: templates[0] };
    if (options.timeout !== undefined) {
      payload.timeout = options.timeout;
    }
    if (options.envVars) {
      payload.envVars = options.envVars;
    }
    if (options.metadata) {
      payload.metadata = options.metadata;
    }
    if (options.allowInternetAccess === false) {
      payload.allow_internet_access = false;
    }
    if (options.network) {
      const wire = buildNetworkPayload(options.network, options.allowInternetAccess === false);
      if (Object.keys(wire).length > 0) {
        payload.network = wire;
      }
    }
    if (options.lifecycle) {
      payload.lifecycle = serializeLifecycle(options.lifecycle);
    }
    if (options.volumeMounts && Object.keys(options.volumeMounts).length > 0) {
      payload.volumeMounts = serializeVolumeMounts(options.volumeMounts);
    }
    if (options.mcp !== undefined) {
      payload.mcp = options.mcp;
    }
    if (options.cpuCount !== undefined) {
      payload.cpu = options.cpuCount;
    }
    if (options.memoryMb !== undefined) {
      payload.memory = options.memoryMb;
    }
    const normalizedRootfsSize = normalizeRootfsSize(options.rootfsSize);
    if (normalizedRootfsSize !== undefined) {
      payload.rootfsSize = normalizedRootfsSize;
    }
    let resp: Response | undefined;
    for (const tpl of templates) {
      const attempt = await controlFetch(cfg, `${cfg.apiUrl}/sandboxes`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ ...payload, templateID: tpl, ...options.extra }),
      });
      if (attempt.ok || !fallback) {
        resp = attempt;
        break;
      }
      const body = await attempt.text();
      if (!isTemplateNotFound(attempt.status, body)) {
        await checkControlResponse({ ok: false, status: attempt.status, text: async () => body });
      }
    }
    if (!resp) {
      throw new TemplateNotFoundError(
        `no template for mcp: tried ${templates.map((t) => `"${t}"`).join(", ")}. ` +
          "Build a template that provides mcp-gateway (see docs/guide/mcp-gateway.md), " +
          "then pass template or set CUBE_MCP_TEMPLATE_ID",
        404,
      );
    }
    await checkControlResponse(resp);
    const sandbox = new Sandbox((await resp.json()) as Record<string, any>, cfg);
    if (options.mcp !== undefined) {
      try {
        await sandbox.startMcpGateway(options.mcp);
      } catch (err) {
        await sandbox.kill().catch(() => undefined);
        throw err;
      }
    }
    return sandbox;
  }

  private async startMcpGateway(mcp: McpServer): Promise<void> {
    const token = randomUUID();
    const result = await this.commands.run(
      `mcp-gateway --config ${shellQuote(JSON.stringify(mcp))}`,
      {
        user: "root",
        envs: { GATEWAY_ACCESS_TOKEN: token },
        timeoutMs: MCP_STARTUP_TIMEOUT_S * 1000,
      },
    );
    if (result.exitCode !== 0) {
      let detail = (result.stderr || result.stdout).trim();
      if (result.exitCode === 127) {
        detail = `template "${this.templateId}" does not provide mcp-gateway (see docs/guide/mcp-gateway.md): ${detail}`;
      }
      throw new CubeSandboxError(`Failed to start MCP gateway: ${detail}`);
    }
    this._mcpToken = token;
  }

  /**
   * Streamable-HTTP URL of the sandbox MCP gateway. Send
   * ``Authorization: Bearer <getMcpToken()>`` with every request.
   */
  getMcpUrl(): string {
    return this.dataUrl(MCP_PORT, "/mcp");
  }

  /**
   * MCP gateway bearer token, or ``undefined`` if MCP is not enabled. Cached on
   * the instance that started the gateway; other instances read it from the
   * sandbox.
   */
  async getMcpToken(): Promise<string | undefined> {
    if (this._mcpToken === undefined && (await this.files.exists(MCP_TOKEN_PATH))) {
      this._mcpToken = (await this.files.read(MCP_TOKEN_PATH, { user: "root" })).trim();
    }
    return this._mcpToken;
  }

  /**
   * POST /sandboxes/:id/connect — connect (auto-resumes if paused).
   *
   * A resume that takes longer than one request continues on the server;
   * CubeAPI then answers 503 + Retry-After, and connect keeps calling for up
   * to about 12 minutes.
   */
  static async connect(
    sandboxId: string,
    options: {
      timeout?: number;
      distributionScope?: string[];
      config?: Config | ConfigOptions;
    } = {},
  ): Promise<Sandbox> {
    const cfg = resolveConfig(options.config);
    const body: Record<string, unknown> = {};
    if (options.timeout !== undefined) {
      body.timeout = options.timeout;
    }
    if (options.distributionScope && options.distributionScope.length > 0) {
      body.distributionScope = options.distributionScope;
    }
    const { resp } = await postUntilSettled(cfg, `${cfg.apiUrl}/sandboxes/${sandboxId}/connect`, body, false);
    await checkControlResponse(resp);
    return new Sandbox((await resp.json()) as Record<string, any>, cfg);
  }

  /** GET /sandboxes — list all running sandboxes (v1). */
  static async list(config?: Config | ConfigOptions): Promise<Record<string, any>[]> {
    const cfg = resolveConfig(config);
    const resp = await controlFetch(cfg, `${cfg.apiUrl}/sandboxes`);
    await checkControlResponse(resp);
    return (await resp.json()) as Record<string, any>[];
  }

  /**
   * GET /v2/sandboxes — list sandboxes in the E2B view (v2).
   *
   * Returns running and paused sandboxes; `unknown` (exited, still creating)
   * is omitted unless the server is asked for it, which this method does not
   * do. Use `list()` for the Cube-native view that includes `unknown`.
   *
   * The endpoint answers one page at a time (`limit`, 100 by default) and
   * reports the next page's position in the `x-next-token` response header.
   * This follows that cursor until it is absent, so the result is every
   * matching sandbox rather than only the first page.
   */
  static async listV2(config?: Config | ConfigOptions): Promise<Record<string, any>[]> {
    const cfg = resolveConfig(config);
    const collected: Record<string, any>[] = [];
    // `nextToken` is the query parameter the endpoint declares; the first
    // request carries none, which is what fetches page one.
    let nextToken: string | null = null;
    do {
      const url = new URL(`${cfg.apiUrl}/v2/sandboxes`);
      if (nextToken) url.searchParams.set("nextToken", nextToken);
      const resp = await controlFetch(cfg, url.toString());
      await checkControlResponse(resp);
      collected.push(...((await resp.json()) as Record<string, any>[]));
      // Absent (or blank) header means the last page has been returned.
      nextToken = resp.headers.get("x-next-token") || null;
    } while (nextToken);
    return collected;
  }

  /** GET /health — check the health of the CubeAPI service. */
  static async health(config?: Config | ConfigOptions): Promise<Record<string, any>> {
    const cfg = resolveConfig(config);
    const resp = await controlFetch(cfg, `${cfg.apiUrl}/health`);
    await checkControlResponse(resp);
    return (await resp.json()) as Record<string, any>;
  }

  /** GET /snapshots — list snapshots with pagination. */
  static async listSnapshots(
    options: ListSnapshotsOptions = {},
  ): Promise<{ snapshots: SnapshotInfo[]; nextToken: string | null }> {
    const cfg = resolveConfig(options.config);
    const params = new URLSearchParams();
    if (options.sandboxId !== undefined) params.set("sandboxID", options.sandboxId);
    if (options.limit !== undefined) params.set("limit", String(options.limit));
    if (options.nextToken !== undefined) params.set("nextToken", options.nextToken);
    if (options.name !== undefined) params.set("name", options.name);
    const query = params.toString();
    const resp = await controlFetch(cfg, `${cfg.apiUrl}/snapshots${query ? `?${query}` : ""}`);
    await checkControlResponse(resp);
    const items = ((await resp.json()) as Record<string, any>[]) || [];
    const snapshots = items.map((d) => SnapshotInfo.fromDict(d));
    const nextToken = resp.headers.get("x-next-token") || null;
    return { snapshots, nextToken };
  }

  /** Look up a single snapshot by its snapshot ID via GET /snapshots. */
  static async getSnapshot(
    snapshotId: string,
    options: { config?: Config | ConfigOptions } = {},
  ): Promise<SnapshotInfo | null> {
    const id = (snapshotId ?? "").trim();
    if (!id) {
      return null;
    }
    const { snapshots } = await Sandbox.listSnapshots({
      name: id,
      limit: 100,
      config: options.config,
    });
    return snapshots.find((s) => s.snapshotId === id) ?? null;
  }

  /**
   * Poll {@link Sandbox.getSnapshot} until ``remoteStatus`` reaches ``"ready"``.
   * Throws when the snapshot is missing, has no ``remoteStatus`` (e.g. local-only
   * backend), reports ``"failed"``, or times out.
   */
  static async waitSnapshotRemoteReady(
    snapshotId: string,
    options: WaitSnapshotRemoteReadyOptions = {},
  ): Promise<SnapshotInfo> {
    const timeoutMs =
      options.timeoutMs !== undefined && options.timeoutMs > 0 ? options.timeoutMs : 300_000;
    const pollIntervalMs =
      options.pollIntervalMs !== undefined && options.pollIntervalMs > 0
        ? options.pollIntervalMs
        : 1000;
    const deadline = Date.now() + timeoutMs;
    let lastStatus: string | undefined;

    while (true) {
      const info = await Sandbox.getSnapshot(snapshotId, { config: options.config });
      if (!info) {
        throw new Error(`Snapshot ${snapshotId} not found`);
      }
      const status = (info.remoteStatus ?? "").trim().toLowerCase();
      if (!status) {
        throw new Error(
          `Snapshot ${snapshotId} has no remoteStatus (backend=${info.backend ?? ""}); remote snapshot replication may be unavailable`,
        );
      }
      if (status === "ready") {
        return info;
      }
      if (status === "failed") {
        throw new Error(`Snapshot ${snapshotId} remote upload failed`);
      }
      lastStatus = status;
      const remaining = deadline - Date.now();
      if (remaining <= 0) {
        throw new Error(
          `Snapshot ${snapshotId} remoteStatus did not reach 'ready' within ${timeoutMs}ms (last status: ${lastStatus})`,
        );
      }
      await sleep(Math.min(pollIntervalMs, remaining));
    }
  }

  /** DELETE /templates/:id?snapshot_only=true — delete a snapshot by ID or name; false when absent. */
  static async deleteSnapshot(
    snapshotId: string,
    options: { config?: Config | ConfigOptions } = {},
  ): Promise<boolean> {
    const cfg = resolveConfig(options.config);
    const resp = await controlFetch(cfg, `${cfg.apiUrl}/templates/${encodeURIComponent(snapshotId)}?snapshot_only=true`, {
      method: "DELETE",
    });
    if (resp.status === 404) {
      return false;
    }
    await checkControlResponse(resp);
    return true;
  }

  // ── Instance methods ────────────────────────────────────────────────────────

  /** POST /execute — execute code inside the sandbox (streams ndjson). */
  async runCode(code: string, options: RunCodeOptions = {}): Promise<Execution> {
    const url = this.dataUrl(JUPYTER_PORT, "/execute");
    const payload = {
      code,
      language: options.language ?? null,
      env_vars: options.envs ?? null,
    };
    const execution = new Execution();

    const idleMs = options.timeoutMs ?? options.timeout;
    const idle = createIdleTimeout(idleMs);
    let resp: Awaited<ReturnType<typeof fetch>>;
    try {
      resp = await fetch(url, {
        method: "POST",
        headers: { "Content-Type": "application/json", ...this.trafficTokenHeaders() },
        body: JSON.stringify(payload),
        dispatcher: this.dataDispatcher,
        signal: idle.signal,
      });
    } catch (err) {
      idle.clear();
      if (idle.firedRef.current) {
        throw new ApiError(`runCode timed out after ${idleMs}ms of inactivity`);
      }
      throw err;
    }
    if (resp.status >= 400) {
      idle.clear();
      void resp.body?.cancel().catch(() => undefined);
      throw new ApiError(`execute failed: HTTP ${resp.status}`, resp.status);
    }
    try {
      if (resp.body) {
        await parseNdjsonStream(
          resp.body as ReadableStream<Uint8Array>,
          execution,
          options,
          idle.reset,
        );
      }
    } catch (err) {
      if (idle.firedRef.current) {
        throw new ApiError(`runCode timed out after ${idleMs}ms of inactivity`);
      }
      throw err;
    } finally {
      idle.clear();
    }
    return execution;
  }

  /** GET /sandboxes/:id — get sandbox detail. */
  async getInfo(): Promise<Record<string, any>> {
    const resp = await controlFetch(this.config, `${this.config.apiUrl}/sandboxes/${this.sandboxId}`);
    await checkControlResponse(resp);
    return (await resp.json()) as Record<string, any>;
  }

  /**
   * Report whether the sandbox is currently running (matches E2B's API).
   * Checks control-plane state first so a paused sandbox is answered without
   * a data-plane probe (which could wake it). The envd /health
   * probe runs only for running/unknown states.
   */
  async isRunning(options: { requestTimeoutMs?: number } = {}): Promise<boolean> {
    let state: unknown;
    try {
      state = (await this.getInfo()).state;
    } catch (err) {
      if (err instanceof SandboxNotFoundError) {
        return false;
      }
      throw err;
    }
    if (state === "paused" || state === "pausing") {
      return false;
    }

    const url = this.dataUrl(ENVD_PORT, "/health");
    const signal = AbortSignal.timeout(options.requestTimeoutMs ?? this.config.requestTimeoutMs);
    let resp: Awaited<ReturnType<typeof fetch>>;
    try {
      // envd /health is unauthenticated, so no X-Access-Token is sent.
      resp = await fetch(url, {
        headers: this.trafficTokenHeaders(),
        dispatcher: this.dataDispatcher,
        signal,
      });
    } catch {
      // Unreachable proxy / stale socket — sandbox not reachable.
      return false;
    }
    // Only the status matters; cancel the body so the connection returns to
    // the pool instead of leaking across a polling loop.
    void resp.body?.cancel().catch(() => undefined);
    if (resp.status === 404 || resp.status === 502 || resp.status === 503 || resp.status === 410) {
      return false;
    }
    if (resp.status >= 400) {
      throw new ApiError(`isRunning failed: HTTP ${resp.status}`, resp.status);
    }
    return true;
  }

  /**
   * GET /sandboxes/:id/exposed-ports/:port — return the hostIP:hostPort
   * endpoint of a template-declared exposed port. The endpoint works
   * identically for off-node, host-side, and in-sandbox callers (same-node
   * sandbox callers are served by CubeVS hairpin). The deployment must enable
   * host-port endpoint lookup (CUBE_API_ALLOW_GET_HOST_PORT=true); it is off by
   * default and the call then throws AuthenticationError (HTTP 403).
   * Rejects with a not-found error while the sandbox has no endpoint (paused,
   * or its address was reassigned). The endpoint changes on every
   * pause/resume and after a node restart, so do not cache it. Dialing it
   * directly bypasses CubeProxy's routing and traffic-token checks;
   * authenticate at the application layer.
   */
  async getExposedPortEndpoint(port: number): Promise<string> {
    const resp = await controlFetch(
      this.config,
      `${this.config.apiUrl}/sandboxes/${this.sandboxId}/exposed-ports/${port}`,
    );
    await checkControlResponse(resp);
    return ((await resp.json()) as { endpoint: string }).endpoint;
  }

  /** POST /sandboxes/:id/pause — pause a sandbox (preserves memory snapshot). */
  async pause(options: PauseOptions = {}): Promise<void> {
    const wait = options.wait ?? true;
    const timeoutMs = options.timeoutMs ?? 30000;
    const intervalMs = options.intervalMs ?? 1000;

    const resp = await controlFetch(this.config, `${this.config.apiUrl}/sandboxes/${this.sandboxId}/pause`, {
      method: "POST",
    });
    await checkControlResponse(resp);

    if (!wait) {
      return;
    }
    const deadline = Date.now() + timeoutMs;
    while (Date.now() < deadline) {
      const info = await this.getInfo();
      if (info.state === "paused") {
        return;
      }
      await sleep(intervalMs);
    }
    throw new Error(
      `Sandbox ${this.sandboxId} did not reach 'paused' state within ${timeoutMs}ms`,
    );
  }

  /**
   * Poll {@link Sandbox.getInfo} until the paused sandbox's ``pauseRemoteStatus``
   * becomes ``"ready"``.
   */
  async waitPauseRemoteReady(
    options: WaitPauseRemoteReadyOptions = {},
  ): Promise<Record<string, any>> {
    const timeoutMs =
      options.timeoutMs !== undefined && options.timeoutMs > 0 ? options.timeoutMs : 300_000;
    const intervalMs =
      options.intervalMs !== undefined && options.intervalMs > 0 ? options.intervalMs : 1000;
    const deadline = Date.now() + timeoutMs;
    let lastStatus: string | undefined;

    while (true) {
      const info = await this.getInfo();
      if (info.state === "paused") {
        const status = String(info.pauseRemoteStatus ?? "").trim().toLowerCase();
        if (!status) {
          throw new Error(
            `Sandbox ${this.sandboxId} is paused without pauseRemoteStatus (backend=${info.backend ?? ""}); remote pause replication may be unavailable`,
          );
        }
        if (status === "ready") {
          return info;
        }
        if (status === "failed") {
          throw new Error(
            `Sandbox ${this.sandboxId} pause remote upload failed (pauseSnapshotID=${info.pauseSnapshotID ?? ""})`,
          );
        }
        lastStatus = status;
      } else if (info.state === "pausing") {
        lastStatus = "pausing";
      } else {
        throw new Error(
          `Sandbox ${this.sandboxId} is in state ${String(info.state)}, expected 'paused' or 'pausing'`,
        );
      }

      const remaining = deadline - Date.now();
      if (remaining <= 0) {
        throw new Error(
          `Sandbox ${this.sandboxId} pauseRemoteStatus did not reach 'ready' within ${timeoutMs}ms (last status: ${lastStatus ?? ""})`,
        );
      }
      await sleep(Math.min(intervalMs, remaining));
    }
  }

  /**
   * POST /sandboxes/:id/resume — resume a paused sandbox.
   *
   * A resume that takes longer than one request is answered 202 and
   * continues on the server; this keeps calling (each call waits for that
   * resume) for up to about 12 minutes.
   * @deprecated Use {@link Sandbox.connect} which auto-resumes and returns a
   * fresh instance.
   */
  async resume(timeout?: number): Promise<void> {
    const payload: Record<string, unknown> = {};
    if (timeout !== undefined) {
      payload.timeout = timeout;
    }
    const { resp, sawAccepted } = await postUntilSettled(
      this.config,
      `${this.config.apiUrl}/sandboxes/${this.sandboxId}/resume`,
      payload,
      true,
    );
    if (resp.status === 202) {
      await resp.text().catch(() => "");
      throw new ApiError(`sandbox ${this.sandboxId} is still resuming on the server`, 202);
    }
    if (resp.status === 409 && sawAccepted) {
      // After a 202, another caller may have collected the background result
      // first, so this call sees "already running". 409 also means no
      // capacity, so it only counts when the sandbox is running.
      const info = await this.getInfo().catch(() => undefined);
      if (info?.state === "running") {
        await resp.text().catch(() => "");
        return;
      }
    }
    await checkControlResponse(resp);
  }

  /**
   * POST /sandboxes/:id/volumes — mount an existing volume into this sandbox.
   *
   * `volume` is a Volume, VolumeInfo, or volume id. `path` is an absolute
   * container path below `/`. The same volume, path, and readOnly flag can
   * be sent again. A different path or flag is rejected.
   */
  async attachVolume(
    volume: Parameters<typeof resolveVolumeId>[0],
    path: string,
    readOnly = false,
  ): Promise<void> {
    const volumeID = resolveVolumeId(volume);
    const mountPath = validateMountPath(path);
    if (mountPath === "/") {
      throw new Error("volume mount path must be below '/'");
    }
    const resp = await controlFetch(
      this.config,
      `${this.config.apiUrl}/sandboxes/${this.sandboxId}/volumes`,
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ volumeID, path: mountPath, readOnly }),
        signal: AbortSignal.timeout(LIFECYCLE_REQUEST_TIMEOUT_MS),
      },
    );
    await checkControlResponse(resp);
  }

  /** POST /sandboxes/:id/timeout — set sandbox idle timeout. */
  async setTimeout(timeout: number): Promise<void> {
    if (!Number.isFinite(timeout)) {
      throw new Error(`timeout must be a finite number of seconds, got ${timeout}`);
    }
    if (timeout < 0 && timeout !== NEVER_TIMEOUT) {
      throw new Error(`timeout must be >= 0 or NEVER_TIMEOUT (-1), got ${timeout}`);
    }

    const seconds = Math.ceil(timeout);
    const resp = await controlFetch(
      this.config,
      `${this.config.apiUrl}/sandboxes/${this.sandboxId}/timeout`,
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ timeout: seconds }),
      },
    );
    await checkControlResponse(resp);
  }

  /**
   * PUT /sandboxes/:id/network — replace the sandbox's egress policy.
   *
   * `network` is the complete desired policy, not a patch: an omitted field
   * clears whatever the sandbox currently has. The new policy also applies to
   * established connections, which are reset if it no longer permits them.
   */
  async updateNetwork(network: UpdateNetworkOptions = {}): Promise<void> {
    const { allowInternetAccess, ...policy } = network;
    const payload: Record<string, unknown> = buildNetworkPayload(
      policy,
      allowInternetAccess === false,
    );
    if (allowInternetAccess !== undefined) {
      payload.allowInternetAccess = allowInternetAccess;
    }
    const resp = await controlFetch(
      this.config,
      `${this.config.apiUrl}/sandboxes/${this.sandboxId}/network`,
      {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      },
    );
    await checkControlResponse(resp);
  }

  /** DELETE /sandboxes/:id — destroy a sandbox. */
  async kill(): Promise<void> {
    const resp = await controlFetch(this.config, `${this.config.apiUrl}/sandboxes/${this.sandboxId}`, {
      method: "DELETE",
    });
    await checkControlResponse(resp);
    await this._cloneCleanup?.release(this.sandboxId);
  }

  /** POST /sandboxes/:id/snapshots — create a snapshot; name must not start with tpl-/snap-. */
  async createSnapshot(name?: string, options: CreateSnapshotOptions = {}): Promise<SnapshotInfo> {
    const payload: Record<string, unknown> = {};
    if (options.ttlSeconds !== undefined) {
      if (!Number.isSafeInteger(options.ttlSeconds) || options.ttlSeconds < 0 || options.ttlSeconds > 9_223_372_036) {
        throw new RangeError("ttlSeconds must be an integer between 0 and 9223372036");
      }
      payload.ttlSeconds = options.ttlSeconds;
    }
    if (name !== undefined) {
      payload.name = name;
    }
    const resp = await controlFetch(this.config, `${this.config.apiUrl}/sandboxes/${this.sandboxId}/snapshots`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
    });
    await checkControlResponse(resp);
    return SnapshotInfo.fromDict((await resp.json()) as Record<string, any>);
  }

  /** POST /sandboxes/:id/rollback — roll back a sandbox to a snapshot. */
  async rollback(snapshotId: string): Promise<Record<string, any>> {
    const resp = await controlFetch(this.config, `${this.config.apiUrl}/sandboxes/${this.sandboxId}/rollback`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ snapshotID: snapshotId }),
    });
    await checkControlResponse(resp);
    const result = (await resp.json()) as Record<string, any>;
    // Rollback restarts the sandbox process — drop the pooled data-plane
    // dispatcher so the next call reconnects.
    this._resetConnections();
    return result;
  }

  /**
   * Clone this sandbox ``n`` times. The temporary snapshot is deleted after
   * the last clone is killed through this SDK process.
   *
   * ``concurrency`` caps how many ``Sandbox.create`` calls run in parallel at
   * ``min(n, concurrency)`` (default 1 = sequential), mirroring the Python
   * (``ThreadPoolExecutor``) and Go (semaphore) SDKs. If any create fails, all
   * successful siblings are killed and the first error is re-thrown.
   */
  async clone(n = 1, options: { concurrency?: number } = {}): Promise<Sandbox[]> {
    if (!Number.isSafeInteger(n) || n < 1) {
      throw new RangeError(`n must be a positive integer, got ${n}`);
    }
    const concurrency = options.concurrency ?? 1;
    if (!Number.isSafeInteger(concurrency) || concurrency < 1) {
      throw new RangeError(`concurrency must be a positive integer, got ${concurrency}`);
    }
    const snapshot = await this.createSnapshot();
    const snapId = snapshot.snapshotId;
    const cfg = this.config;

    const createOne = (): Promise<Sandbox> => Sandbox.create({ template: snapId, config: cfg });

    const sandboxes: Sandbox[] = [];
    let firstError: unknown = null;

    if (concurrency <= 1 || n <= 1) {
      for (let i = 0; i < n; i++) {
        try {
          sandboxes.push(await createOne());
        } catch (err) {
          firstError = err;
          break;
        }
      }
    } else {
      // Bounded fan-out: at most min(n, concurrency) create calls are in
      // flight at once (workers pull from a shared cursor), matching the
      // Python (ThreadPoolExecutor) and Go (semaphore) SDKs. Every task is
      // drained so a mid-fan-out failure never leaks a created sibling.
      const limit = Math.min(n, concurrency);
      let next = 0;
      const worker = async (): Promise<void> => {
        for (;;) {
          const index = next++;
          if (index >= n) {
            return;
          }
          try {
            sandboxes.push(await createOne());
          } catch (err) {
            if (firstError === null) {
              firstError = err;
            }
          }
        }
      };
      await Promise.all(Array.from({ length: limit }, () => worker()));
    }

    const cleanup = new CloneCleanup(snapId, sandboxes.length, cfg);
    sandboxes.forEach((sandbox) => {
      sandbox._cloneCleanup = cleanup;
    });

    if (firstError !== null) {
      await Promise.allSettled(sandboxes.map((sb) => sb.kill()));
      // A failed kill cannot release its ownership. Force the idempotent
      // backstop after every surviving sibling has settled.
      await cleanup.cleanup();
      throw firstError;
    }
    if (sandboxes.length === 0) {
      try {
        await Sandbox.deleteSnapshot(snapId, { config: cfg });
      } catch {
        // best-effort snapshot cleanup
      }
    }
    return sandboxes;
  }

  /**
   * Fork this sandbox ``count`` times, mirroring E2B's ``Sandbox.fork``.
   *
   * Delegates the fork to the backend: ``POST /sandboxes/{id}/fork`` asks
   * CubeMaster to snapshot this sandbox once and derive ``count`` copies in a
   * single round-trip. Each requested fork succeeds or fails independently: the
   * outcome is reported in the returned array at that fork's position — a
   * {@link Sandbox} instance or the {@link Error} that prevented it from
   * starting. Unlike {@link clone} (all-or-nothing), successful forks are kept
   * even when siblings fail. The temporary snapshot is managed by the server,
   * so no client-side cleanup is needed. Fork concurrency is bounded server-side.
   *
   * @param options ``count`` 1..100; ``timeoutMs`` optional idle TTL in
   *   milliseconds (E2B-compatible), converted to whole seconds on the wire
   *   (``NEVER_TIMEOUT`` sends ``-1``, disabling the idle timeout);
   *   ``requestTimeoutMs`` overrides the client-side request budget
   *   (default 26 min 40 s, sized to the server's fork budget).
   * @returns Exactly ``count`` entries, in request order — each a {@link Sandbox}
   *   instance (when that fork started) or an {@link Error}.
   */
  async fork(
    options: { count?: number; timeoutMs?: number; requestTimeoutMs?: number } = {},
  ): Promise<Array<Sandbox | Error>> {
    const count = options.count ?? 1;
    if (count < 1 || count > 100) {
      throw new RangeError("count must be between 1 and 100");
    }

    const payload: Record<string, unknown> = { count };
    if (options.timeoutMs !== undefined) {
      const ms = options.timeoutMs;
      if (!Number.isFinite(ms) || (ms < 0 && ms !== NEVER_TIMEOUT)) {
        throw new RangeError(`timeoutMs must be >= 0 or NEVER_TIMEOUT (-1), got ${ms}`);
      }
      // Wire timeout is integer seconds; ceil so sub-second values don't collapse to 0.
      payload.timeout = ms === NEVER_TIMEOUT ? NEVER_TIMEOUT : Math.ceil(ms / 1000);
    }

    const resp = await controlFetch(
      this.config,
      `${this.config.apiUrl}/sandboxes/${this.sandboxId}/fork`,
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
        // Fork can legally take minutes; bypass the 30 s control default.
        signal: AbortSignal.timeout(options.requestTimeoutMs ?? FORK_REQUEST_TIMEOUT_MS),
      },
    );
    await checkControlResponse(resp);

    // Body is an array with one entry per fork: {sandbox}|{error}.
    const entries = (await resp.json()) as Array<Record<string, any>>;
    if (!Array.isArray(entries) || entries.length !== count) {
      throw new ApiError(
        `fork expected ${count} results, got ${Array.isArray(entries) ? entries.length : "none"}`,
        500,
      );
    }
    return entries.map((entry): Sandbox | Error => {
      if (entry?.sandbox) {
        return new Sandbox(entry.sandbox, this.config);
      }
      const err = entry?.error ?? {};
      return new ApiError(err?.message ?? "fork failed", undefined, err?.code);
    });
  }

  /** Close pooled HTTP connections without destroying the sandbox. */
  close(): void {
    this._resetConnections();
  }

  private _resetConnections(): void {
    if (this._dataDispatcher) {
      void this._dataDispatcher.close().catch(() => undefined);
    }
    this._dataDispatcher = undefined;
    this._dataDispatcherBuilt = false;
  }

  async [Symbol.asyncDispose](): Promise<void> {
    try {
      await this.kill();
    } catch (err) {
      if (!(err instanceof CubeSandboxError)) {
        throw err;
      }
    } finally {
      this.close();
    }
  }
}
