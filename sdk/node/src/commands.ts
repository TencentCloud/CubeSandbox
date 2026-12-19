// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

import { fetch } from "undici";

import {
  NOT_AN_ENVELOPE_HINT,
  htmlResponseError,
  isRoutingPage,
  streamHttpErrorDetail,
} from "./connect.js";
import { ApiError, CubeSandboxError } from "./exceptions.js";
import type { Sandbox } from "./sandbox.js";
import { createIdleTimeout } from "./stream.js";

export const ENVD_PORT = 49983;
export const CONNECT_PROTOCOL_VERSION = "1";
export const CONNECT_CONTENT_TYPE = "application/connect+json";
export const CONNECT_END_STREAM_FLAG = 0x02;
export const CONNECT_COMPRESSED_FLAG = 0x01;
export const MAX_CONNECT_ENVELOPE_SIZE = 64 * 1024 * 1024;
export const DEFAULT_ENVD_USER = "root";
const CONNECT_KNOWN_FLAGS = CONNECT_COMPRESSED_FLAG | CONNECT_END_STREAM_FLAG;
export const SIGNAL_SIGKILL = "SIGNAL_SIGKILL";

/** Result of running a shell command inside the sandbox. */
export interface CommandResult {
  stdout: string;
  stderr: string;
  exitCode: number;
}

/** Incremental stdout/stderr chunk yielded while iterating a {@link CommandHandle}. */
export interface CommandOutput {
  stdout?: string;
  stderr?: string;
}

/** Metadata for a running process returned by {@link Commands.list}. */
export interface ProcessInfo {
  pid: number;
  cmd: string;
  args: string[];
  envs: Record<string, string>;
  cwd?: string;
  tag?: string;
}

/** Callbacks accepted by {@link CommandHandle.wait}. */
export interface CommandWaitOptions {
  onStdout?: (chunk: string) => void;
  onStderr?: (chunk: string) => void;
}

/** Options for {@link Commands.connect}. */
export interface CommandConnectOptions {
  /** Timeout in milliseconds (client idle abort + ``Connect-Timeout-Ms``). Default: no timeout. */
  timeoutMs?: number;
  /** Alias for {@link CommandConnectOptions.timeoutMs}. */
  timeout?: number;
  /** Optional callback invoked with decoded stdout chunks. */
  onStdout?: (chunk: string) => void;
  /** Optional callback invoked with decoded stderr chunks. */
  onStderr?: (chunk: string) => void;
}

/** Options for {@link Commands.run}. */
export interface CommandOptions {
  /**
   * Timeout in milliseconds. Applied two ways, matching the Python SDK:
   *  - a client-side idle (read) abort that resets on every chunk received, and
   *  - sent to envd as ``Connect-Timeout-Ms``, which envd enforces as a hard
   *    wall-clock deadline for the whole command.
   *
   * A command is therefore aborted once it either goes silent for longer than
   * this OR runs longer than this in total — whichever comes first. So a
   * long-running command is not kept alive just because it keeps producing
   * output; use a larger timeout (or none) for genuinely long jobs.
   * Default: no timeout.
   */
  timeoutMs?: number;
  /**
   * Alias for {@link CommandOptions.timeoutMs} (also milliseconds), matching
   * the Issue #760 / E2B shape. {@link CommandOptions.timeoutMs} wins when both
   * are set.
   */
  timeout?: number;
  cwd?: string;
  envs?: Record<string, string>;
  /** Alias for ``envs``, matching the E2B SDK command API. */
  env?: Record<string, string>;
  /** Sandbox user for envd process auth. Defaults to ``"root"``. */
  user?: string;
  /** When ``true``, return a {@link CommandHandle} as soon as the process starts. */
  background?: boolean;
  /** Enable stdin on the started process so {@link Commands.sendStdin} can write to it. */
  stdin?: boolean;
  /** Optional callback invoked with decoded stdout chunks. */
  onStdout?: (chunk: string) => void;
  /** Optional callback invoked with decoded stderr chunks. */
  onStderr?: (chunk: string) => void;
}

/** Encode a single Connect envelope: ``[flags:1][len:4 BE][payload]``. */
export function encodeConnectEnvelope(data: Buffer, flags = 0): Buffer {
  const header = Buffer.alloc(5);
  header.writeUInt8(flags, 0);
  header.writeUInt32BE(data.length, 1);
  return Buffer.concat([header, data]);
}

/** ``Authorization: Basic base64(user:)`` header for envd. */
export function basicAuthUser(user: string): string {
  const token = Buffer.from(`${user}:`).toString("base64");
  return `Basic ${token}`;
}

export function userHeaders(user: string | undefined): Record<string, string> {
  return user ? { Authorization: basicAuthUser(user) } : {};
}

/**
 * Consume a web ``ReadableStream`` of Connect-framed bytes, yielding each
 * complete frame as ``{ flags, payload }``. Mirrors the Python/Go SDKs.
 *
 * Incoming chunks are held in a list and only copied out once a full frame is
 * available, so each received byte is copied at most once. This avoids the
 * quadratic ``Buffer.concat`` cost when a single large frame arrives split
 * across many chunks.
 */
export async function* readConnectFrames(
  body: ReadableStream<Uint8Array>,
): AsyncGenerator<{ flags: number; payload: Buffer }> {
  const reader = body.getReader();
  const chunks: Buffer[] = [];
  let buffered = 0;

  // Peek the 5-byte header without consuming it. Requires ``buffered >= 5``.
  const peekHeader = (): { flags: number; size: number } => {
    const first = chunks[0];
    if (first.length >= 5) {
      return { flags: first.readUInt8(0), size: first.readUInt32BE(1) };
    }
    const head = Buffer.allocUnsafe(5);
    let filled = 0;
    for (const chunk of chunks) {
      const copyLen = Math.min(chunk.length, 5 - filled);
      chunk.copy(head, filled, 0, copyLen);
      filled += copyLen;
      if (filled === 5) {
        break;
      }
    }
    return { flags: head.readUInt8(0), size: head.readUInt32BE(1) };
  };

  // Remove and return the first ``n`` bytes. Requires ``buffered >= n``.
  const take = (n: number): Buffer => {
    const first = chunks[0];
    if (first.length >= n) {
      buffered -= n;
      if (first.length === n) {
        chunks.shift();
        return first;
      }
      chunks[0] = first.subarray(n);
      return first.subarray(0, n);
    }
    const out = Buffer.allocUnsafe(n);
    let filled = 0;
    while (filled < n) {
      const chunk = chunks[0];
      const need = n - filled;
      if (chunk.length <= need) {
        chunk.copy(out, filled);
        filled += chunk.length;
        chunks.shift();
      } else {
        chunk.copy(out, filled, 0, need);
        chunks[0] = chunk.subarray(need);
        filled = n;
      }
    }
    buffered -= n;
    return out;
  };

  try {
    for (;;) {
      while (buffered >= 5) {
        const { flags, size } = peekHeader();
        // A misrouted HTML, JSON or gzip body would otherwise be read as an
        // envelope ("<!DOC" -> flags 0x3c, length 558124867) and reported as
        // an oversized message. Reject unknown flags before the length.
        if (flags & ~CONNECT_KNOWN_FLAGS) {
          const head = take(5).toString("hex");
          throw new Error(
            `response is not a Connect envelope (first 5 bytes: ${head}); ${NOT_AN_ENVELOPE_HINT}`,
          );
        }
        if (size > MAX_CONNECT_ENVELOPE_SIZE) {
          throw new Error(`Connect stream message too large: ${size} bytes`);
        }
        if (buffered < 5 + size) {
          break;
        }
        const frame = take(5 + size);
        yield { flags, payload: frame.subarray(5, 5 + size) };
      }
      const { done, value } = await reader.read();
      if (done) {
        break;
      }
      if (value && value.length > 0) {
        const chunk = Buffer.from(value);
        chunks.push(chunk);
        buffered += chunk.length;
      }
    }
  } finally {
    // Cancel whatever the consumer did not read (an error above, or a
    // consumer that stopped early) so the HTTP connection is released.
    await reader.cancel().catch(() => undefined);
    reader.releaseLock();
  }
  if (buffered > 0) {
    throw new Error("Connect stream ended with a partial message");
  }
}

export function raiseConnectEndStream(payload: Buffer): void {
  if (payload.length === 0) {
    return;
  }
  let data: Record<string, any>;
  try {
    data = JSON.parse(payload.toString("utf-8"));
  } catch {
    return;
  }
  const error = data?.error;
  if (!error) {
    return;
  }
  const message = String(error.message || "Connect stream error").trim();
  if (error.code) {
    throw new Error(`${error.code}: ${message}`);
  }
  throw new Error(message);
}

export function exitCodeFromStatus(status: unknown): number | null {
  if (typeof status !== "string") {
    return null;
  }
  const exitMatch = status.match(/(?:exit status|exited with code)\s+(-?\d+)/);
  if (exitMatch) {
    return parseInt(exitMatch[1], 10);
  }
  const signalMatch = status.match(/(?:signal|terminated by signal)\s+(\d+)/);
  if (signalMatch) {
    return 128 + parseInt(signalMatch[1], 10);
  }
  if (status === "exited") {
    return 0;
  }
  return null;
}

/** Drives the client-side idle timeout and manual disconnect for a Connect stream. */
export interface StreamControl {
  reset(): void;
  clearIdle(): void;
  disconnect(): void;
  readonly signal: AbortSignal;
  readonly idleFired: boolean;
  readonly disconnected: boolean;
  readonly timeoutMs: number;
}

export function createStreamControl(timeoutMs: number): StreamControl {
  const controller = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  let idleFired = false;
  let disconnected = false;

  const arm = (): void => {
    if (timeoutMs <= 0) {
      return;
    }
    timer = setTimeout(() => {
      idleFired = true;
      controller.abort();
    }, timeoutMs);
    (timer as { unref?: () => void }).unref?.();
  };
  const clearTimer = (): void => {
    if (timer !== undefined) {
      clearTimeout(timer);
      timer = undefined;
    }
  };

  arm();

  return {
    reset(): void {
      clearTimer();
      arm();
    },
    clearIdle(): void {
      clearTimer();
    },
    disconnect(): void {
      disconnected = true;
      clearTimer();
      if (!controller.signal.aborted) {
        controller.abort();
      }
    },
    signal: controller.signal,
    get idleFired() {
      return idleFired;
    },
    get disconnected() {
      return disconnected;
    },
    timeoutMs,
  };
}

/**
 * Handle to a running background or reattached command.
 *
 * Mirrors {@link PtyHandle}: iterate via ``for await`` to stream incremental
 * {@link CommandOutput} chunks, call {@link CommandHandle.wait} to collect a
 * {@link CommandResult}, or call {@link CommandHandle.disconnect} to detach
 * without killing the process inside the sandbox.
 */
export class CommandHandle {
  private readonly _pid: number;
  private readonly _events: AsyncGenerator<Record<string, any>>;
  private readonly _control: StreamControl;
  private readonly _handleKill: (requestTimeoutMs?: number) => Promise<boolean>;
  private readonly _handleSendStdin: (
    data: string | Uint8Array,
    requestTimeoutMs?: number,
  ) => Promise<void>;
  private readonly _handleCloseStdin: (requestTimeoutMs?: number) => Promise<void>;
  private readonly _onStdout?: (chunk: string) => void;
  private readonly _onStderr?: (chunk: string) => void;

  private readonly _stdoutDecoder = new TextDecoder("utf-8");
  private readonly _stderrDecoder = new TextDecoder("utf-8");
  private _stdout = "";
  private _stderr = "";
  private _exitCode: number | null = null;
  private _error: string | null = null;
  private _exited = false;

  constructor(params: {
    pid: number;
    events: AsyncGenerator<Record<string, any>>;
    control: StreamControl;
    handleKill: (requestTimeoutMs?: number) => Promise<boolean>;
    handleSendStdin: (data: string | Uint8Array, requestTimeoutMs?: number) => Promise<void>;
    handleCloseStdin: (requestTimeoutMs?: number) => Promise<void>;
    onStdout?: (chunk: string) => void;
    onStderr?: (chunk: string) => void;
  }) {
    this._pid = params.pid;
    this._events = params.events;
    this._control = params.control;
    this._handleKill = params.handleKill;
    this._handleSendStdin = params.handleSendStdin;
    this._handleCloseStdin = params.handleCloseStdin;
    this._onStdout = params.onStdout;
    this._onStderr = params.onStderr;
  }

  /** Process ID inside the sandbox. */
  get pid(): number {
    return this._pid;
  }

  /** Accumulated stdout decoded so far. */
  get stdout(): string {
    return this._stdout;
  }

  /** Accumulated stderr decoded so far. */
  get stderr(): string {
    return this._stderr;
  }

  /** Exit code once the process has finished, otherwise ``null``. */
  get exitCode(): number | null {
    return this._exitCode;
  }

  /** Error message reported by envd for the process, if any. */
  get error(): string | null {
    return this._error;
  }

  private emitOutput(stdoutText: string, stderrText: string): CommandOutput | null {
    if (stdoutText) {
      this._stdout += stdoutText;
      this._onStdout?.(stdoutText);
    }
    if (stderrText) {
      this._stderr += stderrText;
      this._onStderr?.(stderrText);
    }
    if (stdoutText || stderrText) {
      const out: CommandOutput = {};
      if (stdoutText) {
        out.stdout = stdoutText;
      }
      if (stderrText) {
        out.stderr = stderrText;
      }
      return out;
    }
    return null;
  }

  async *[Symbol.asyncIterator](): AsyncGenerator<CommandOutput> {
    try {
      for await (const event of this._events) {
        const data = event.data ?? {};
        let stdoutText = "";
        let stderrText = "";
        if (data.stdout) {
          stdoutText = this._stdoutDecoder.decode(Buffer.from(data.stdout, "base64"), {
            stream: true,
          });
        }
        if (data.stderr) {
          stderrText = this._stderrDecoder.decode(Buffer.from(data.stderr, "base64"), {
            stream: true,
          });
        }
        const chunk = this.emitOutput(stdoutText, stderrText);
        if (chunk !== null) {
          yield chunk;
        }
        const end = event.end;
        if (end !== undefined && end !== null) {
          const tail = this.emitOutput(
            this._stdoutDecoder.decode(),
            this._stderrDecoder.decode(),
          );
          if (tail !== null) {
            yield tail;
          }
          this._exitCode = extractExitCode(end);
          this._error = end.error || null;
          this._exited = true;
        }
      }
    } catch (err) {
      if (this._control.disconnected) {
        return;
      }
      if (this._control.idleFired) {
        throw new CubeSandboxError(
          `command timed out after ${this._control.timeoutMs}ms of inactivity`,
        );
      }
      throw err;
    } finally {
      this._control.clearIdle();
      try {
        await this._events.return(undefined);
      } catch {
        // best-effort cleanup
      }
    }
  }

  /**
   * Wait until the process exits and return its {@link CommandResult}.
   *
   * Matches {@link Commands.run}: a non-zero exit code is returned in
   * {@link CommandResult.exitCode} without throwing.
   */
  async wait(options: CommandWaitOptions = {}): Promise<CommandResult> {
    if (!this._exited) {
      for await (const chunk of this) {
        if (chunk.stdout !== undefined) {
          options.onStdout?.(chunk.stdout);
        }
        if (chunk.stderr !== undefined) {
          options.onStderr?.(chunk.stderr);
        }
      }
    }
    if (!this._exited) {
      throw new CubeSandboxError("process stream ended without EndEvent");
    }
    if (this._exitCode === null) {
      if (this._error) {
        throw new CubeSandboxError(`process failed: ${this._error}`);
      }
      throw new CubeSandboxError("process EndEvent missing exit code");
    }
    return {
      stdout: this._stdout,
      stderr: this._stderr,
      exitCode: this._exitCode,
    };
  }

  /** Stop receiving events without killing the process inside the sandbox. */
  disconnect(): void {
    this._control.disconnect();
    void this._events.return(undefined).catch(() => {});
  }

  /** Send ``SIGKILL`` to the process. Returns ``false`` if not found. */
  kill(requestTimeoutMs?: number): Promise<boolean> {
    return this._handleKill(requestTimeoutMs);
  }

  /** Send stdin data (UTF-8 string or bytes) to the process. */
  sendStdin(data: string | Uint8Array, requestTimeoutMs?: number): Promise<void> {
    return this._handleSendStdin(data, requestTimeoutMs);
  }

  /** Close stdin (send EOF) for the process. */
  closeStdin(requestTimeoutMs?: number): Promise<void> {
    return this._handleCloseStdin(requestTimeoutMs);
  }
}

export class Commands {
  private readonly sandbox: Sandbox;

  constructor(sandbox: Sandbox) {
    this.sandbox = sandbox;
  }

  private url(method: string): string {
    return this.sandbox.dataUrl(ENVD_PORT, `/process.Process/${method}`);
  }

  private buildHeaders(options: {
    streaming: boolean;
    user?: string;
    timeoutMs?: number;
  }): Record<string, string> {
    const headers: Record<string, string> = options.streaming
      ? {
          "Content-Type": CONNECT_CONTENT_TYPE,
          "Connect-Protocol-Version": CONNECT_PROTOCOL_VERSION,
          "Connect-Content-Encoding": "identity",
        }
      : {
          "Content-Type": "application/json",
          "Connect-Protocol-Version": CONNECT_PROTOCOL_VERSION,
        };
    if (options.timeoutMs !== undefined && options.timeoutMs > 0) {
      headers["Connect-Timeout-Ms"] = String(Math.trunc(options.timeoutMs));
    }
    const accessToken = this.sandbox.envdAccessToken;
    if (accessToken) {
      headers["X-Access-Token"] = accessToken;
    }
    Object.assign(headers, this.sandbox.trafficTokenHeaders());
    Object.assign(headers, userHeaders(options.user));
    return headers;
  }

  /**
   * Run a shell command inside the sandbox through envd's process API.
   * Starts ``/bin/bash -l -c <cmd>``. When ``options.background`` is ``true``,
   * returns a {@link CommandHandle} as soon as the process starts; otherwise
   * waits for exit and returns a {@link CommandResult}.
   */
  run(cmd: string, options: CommandOptions & { background: true }): Promise<CommandHandle>;
  run(cmd: string, options?: CommandOptions & { background?: false }): Promise<CommandResult>;
  run(cmd: string, options?: CommandOptions): Promise<CommandResult | CommandHandle>;
  async run(cmd: string, options: CommandOptions = {}): Promise<CommandResult | CommandHandle> {
    const envs = options.envs ?? options.env ?? {};
    const user = options.user || DEFAULT_ENVD_USER;
    const idleMs = options.timeoutMs ?? options.timeout;

    const process: Record<string, unknown> = {
      cmd: "/bin/bash",
      args: ["-l", "-c", cmd],
      envs,
    };
    if (options.cwd) {
      process.cwd = options.cwd;
    }
    const payload = { process, stdin: Boolean(options.stdin) };

    if (options.background) {
      return this.openStream("Start", payload, {
        user,
        timeoutMs: idleMs !== undefined && idleMs > 0 ? idleMs : 0,
        onStdout: options.onStdout,
        onStderr: options.onStderr,
      });
    }

    const headers = this.buildHeaders({
      streaming: true,
      user,
      timeoutMs: idleMs,
    });
    const url = this.url("Start");
    const encoded = encodeConnectEnvelope(Buffer.from(JSON.stringify(payload), "utf-8"));

    const idle = createIdleTimeout(idleMs);
    let resp: Awaited<ReturnType<typeof fetch>>;
    try {
      resp = await fetch(url, {
        method: "POST",
        headers,
        body: encoded,
        dispatcher: this.sandbox.dataDispatcher,
        signal: idle.signal,
      });
    } catch (err) {
      idle.clear();
      if (idle.firedRef.current) {
        throw new Error(`command timed out after ${idleMs}ms of inactivity`);
      }
      throw err;
    }

    if (resp.status >= 400) {
      // The idle timer keeps bounding the error-body read.
      const detail = await streamHttpErrorDetail(resp);
      idle.clear();
      const suffix = detail ? `: ${detail}` : "";
      throw new Error(`command failed: HTTP ${resp.status}${suffix}`);
    }
    const htmlError = htmlResponseError(resp);
    if (htmlError) {
      idle.clear();
      await resp.body?.cancel().catch(() => undefined);
      throw new Error(`command failed: ${htmlError}`);
    }
    if (!resp.body) {
      idle.clear();
      throw new Error("process stream ended without EndEvent");
    }

    try {
      return await this.collectProcessStream(
        resp.body as ReadableStream<Uint8Array>,
        idle.reset,
        options.onStdout,
        options.onStderr,
      );
    } catch (err) {
      if (idle.firedRef.current) {
        throw new Error(`command timed out after ${idleMs}ms of inactivity`);
      }
      throw err;
    } finally {
      idle.clear();
    }
  }

  /** List currently running processes managed by envd. */
  async list(requestTimeoutMs?: number): Promise<ProcessInfo[]> {
    const data = (await this.unary("List", {}, { requestTimeoutMs })) ?? {};
    const rawProcesses = Array.isArray(data.processes) ? data.processes : [];
    const processes: ProcessInfo[] = [];
    for (const item of rawProcesses) {
      if (!item || typeof item !== "object" || item.pid === undefined || item.pid === null) {
        continue;
      }
      const cfg = item.config && typeof item.config === "object" ? item.config : {};
      const envs: Record<string, string> = {};
      if (cfg.envs && typeof cfg.envs === "object") {
        for (const [k, v] of Object.entries(cfg.envs)) {
          envs[String(k)] = String(v);
        }
      }
      const info: ProcessInfo = {
        pid: Number(item.pid),
        cmd: String(cfg.cmd ?? ""),
        args: Array.isArray(cfg.args) ? cfg.args.map((a: unknown) => String(a)) : [],
        envs,
      };
      if (cfg.cwd) {
        info.cwd = String(cfg.cwd);
      }
      if (item.tag) {
        info.tag = String(item.tag);
      }
      processes.push(info);
    }
    return processes;
  }

  /** Reattach to a running process managed by envd. */
  connect(pid: number, options: CommandConnectOptions = {}): Promise<CommandHandle> {
    const idleMs = options.timeoutMs ?? options.timeout;
    return this.openStream(
      "Connect",
      { process: { pid } },
      {
        timeoutMs: idleMs !== undefined && idleMs > 0 ? idleMs : 0,
        onStdout: options.onStdout,
        onStderr: options.onStderr,
      },
    );
  }

  /**
   * Send ``SIGKILL`` to a process.
   *
   * @returns ``true`` if killed, ``false`` if not found (e.g. already exited).
   */
  async kill(pid: number, requestTimeoutMs?: number): Promise<boolean> {
    const result = await this.unary(
      "SendSignal",
      { process: { pid }, signal: SIGNAL_SIGKILL },
      { requestTimeoutMs, allowNotFound: true },
    );
    return result !== null;
  }

  /** Send stdin data (UTF-8 string or bytes) to a running process. */
  async sendStdin(
    pid: number,
    data: string | Uint8Array,
    requestTimeoutMs?: number,
  ): Promise<void> {
    const bytes = typeof data === "string" ? Buffer.from(data, "utf-8") : Buffer.from(data);
    await this.unary(
      "SendInput",
      { process: { pid }, input: { stdin: bytes.toString("base64") } },
      { requestTimeoutMs },
    );
  }

  /** Close stdin (send EOF) for a non-PTY process identified by *pid*. */
  async closeStdin(pid: number, requestTimeoutMs?: number): Promise<void> {
    await this.unary("CloseStdin", { process: { pid } }, { requestTimeoutMs });
  }

  private async unary(
    method: string,
    payload: Record<string, unknown>,
    options: { requestTimeoutMs?: number; allowNotFound?: boolean } = {},
  ): Promise<Record<string, any> | null> {
    const timeoutMs = options.requestTimeoutMs ?? this.sandbox.config.requestTimeoutMs;
    const headers = this.buildHeaders({ streaming: false, timeoutMs });

    let resp: Awaited<ReturnType<typeof fetch>>;
    try {
      resp = await fetch(this.url(method), {
        method: "POST",
        headers,
        body: JSON.stringify(payload),
        dispatcher: this.sandbox.dataDispatcher,
        signal: timeoutMs > 0 ? AbortSignal.timeout(timeoutMs) : undefined,
      });
    } catch (err) {
      throw new CubeSandboxError(`${method} failed: ${(err as Error).message}`);
    }

    if (resp.status >= 400) {
      const contentType = (resp.headers.get("content-type") ?? "")
        .split(";", 1)[0]
        .trim()
        .toLowerCase();
      // Read error body with the same 64 KiB cap and routing-page detection as
      // Connect streams so a misrouted 404 HTML page cannot masquerade as
      // "not_found" on kill() or buffer an unbounded response.
      const detail = await streamHttpErrorDetail(resp);
      if (
        options.allowNotFound &&
        !isRoutingPage(resp.status, contentType, Buffer.from(detail, "utf-8")) &&
        isConnectNotFound(resp.status, detail)
      ) {
        return null;
      }
      const suffix = detail ? `: ${detail}` : "";
      throw new ApiError(`${method} failed: HTTP ${resp.status}${suffix}`, resp.status);
    }

    const htmlError = htmlResponseError(resp);
    if (htmlError) {
      await resp.body?.cancel().catch(() => undefined);
      throw new CubeSandboxError(`${method} failed: ${htmlError}`);
    }

    const raw = await resp.text();
    if (!raw) {
      return {};
    }
    try {
      return JSON.parse(raw);
    } catch (err) {
      throw new CubeSandboxError(`${method}: invalid JSON response: ${(err as Error).message}`);
    }
  }

  private async openStream(
    method: string,
    payload: Record<string, unknown>,
    options: {
      user?: string;
      timeoutMs: number;
      onStdout?: (chunk: string) => void;
      onStderr?: (chunk: string) => void;
    },
  ): Promise<CommandHandle> {
    const control = createStreamControl(options.timeoutMs);
    const headers = this.buildHeaders({
      streaming: true,
      user: options.user,
      timeoutMs: options.timeoutMs > 0 ? options.timeoutMs : undefined,
    });
    const body = encodeConnectEnvelope(Buffer.from(JSON.stringify(payload), "utf-8"));

    let resp: Awaited<ReturnType<typeof fetch>>;
    try {
      resp = await fetch(this.url(method), {
        method: "POST",
        headers,
        body,
        dispatcher: this.sandbox.dataDispatcher,
        signal: control.signal,
      });
    } catch (err) {
      control.clearIdle();
      if (control.idleFired) {
        throw new CubeSandboxError(`${method} timed out after ${options.timeoutMs}ms`);
      }
      throw new CubeSandboxError(`${method} failed: ${(err as Error).message}`);
    }

    if (resp.status >= 400) {
      const detail = await streamHttpErrorDetail(resp);
      control.clearIdle();
      const suffix = detail ? `: ${detail}` : "";
      throw new ApiError(`${method} failed: HTTP ${resp.status}${suffix}`, resp.status);
    }
    const htmlError = htmlResponseError(resp);
    if (htmlError) {
      control.clearIdle();
      await resp.body?.cancel().catch(() => undefined);
      throw new CubeSandboxError(`${method} failed: ${htmlError}`);
    }
    if (!resp.body) {
      control.clearIdle();
      throw new CubeSandboxError(`${method}: stream closed before start event`);
    }

    const events = iterConnectEvents(resp.body as ReadableStream<Uint8Array>, control);

    let pid: number;
    try {
      let foundPid: number | null = null;
      for (;;) {
        const step = await events.next();
        if (step.done) {
          throw new CubeSandboxError(`${method}: stream closed before start event`);
        }
        const start = step.value?.start;
        if (start && start.pid !== undefined && start.pid !== null) {
          foundPid = Number(start.pid);
          break;
        }
        if (
          step.value &&
          typeof step.value === "object" &&
          Object.keys(step.value).every((k) => k === "keepalive")
        ) {
          continue;
        }
        throw new CubeSandboxError(
          `${method}: expected start event, got ${JSON.stringify(step.value)}`,
        );
      }
      pid = foundPid;
    } catch (err) {
      control.disconnect();
      try {
        await events.return(undefined);
      } catch {
        // best-effort cleanup
      }
      if (control.idleFired) {
        throw new CubeSandboxError(`${method} timed out after ${options.timeoutMs}ms`);
      }
      throw err;
    }

    return new CommandHandle({
      pid,
      events,
      control,
      handleKill: (rt) => this.kill(pid, rt),
      handleSendStdin: (data, rt) => this.sendStdin(pid, data, rt),
      handleCloseStdin: (rt) => this.closeStdin(pid, rt),
      onStdout: options.onStdout,
      onStderr: options.onStderr,
    });
  }

  private async collectProcessStream(
    body: ReadableStream<Uint8Array>,
    onActivity?: () => void,
    onStdout?: (chunk: string) => void,
    onStderr?: (chunk: string) => void,
  ): Promise<CommandResult> {
    const stdoutDecoder = new TextDecoder("utf-8");
    const stderrDecoder = new TextDecoder("utf-8");
    let stdout = "";
    let stderr = "";
    let exitCode: number | null = null;

    for await (const { flags, payload } of readConnectFrames(body)) {
      onActivity?.();
      if (flags & CONNECT_COMPRESSED_FLAG) {
        throw new Error("unsupported compressed Connect stream message");
      }
      if (flags & CONNECT_END_STREAM_FLAG) {
        // End-of-stream trailer: throws if it carries an error, otherwise the
        // stream is finished — stop reading rather than processing any further
        // (a well-behaved envd sends nothing after EOS; a misbehaving one must
        // not be able to inject post-EOS frames).
        raiseConnectEndStream(payload);
        break;
      }

      const event = JSON.parse(payload.toString("utf-8")).event ?? {};
      const data = event.data ?? {};
      if (data.stdout) {
        const text = stdoutDecoder.decode(Buffer.from(data.stdout, "base64"), { stream: true });
        if (text) {
          stdout += text;
          onStdout?.(text);
        }
      }
      if (data.stderr) {
        const text = stderrDecoder.decode(Buffer.from(data.stderr, "base64"), { stream: true });
        if (text) {
          stderr += text;
          onStderr?.(text);
        }
      }
      const end = event.end;
      if (end !== undefined && end !== null) {
        if (end.exitCode !== undefined) {
          exitCode = Number(end.exitCode);
        } else if (end.exit_code !== undefined) {
          exitCode = Number(end.exit_code);
        } else if (exitCodeFromStatus(end.status) !== null) {
          exitCode = exitCodeFromStatus(end.status);
        } else if (end.error) {
          throw new Error(`process failed: ${end.error}`);
        } else if (end.exited) {
          exitCode = 0;
        } else {
          throw new Error("process EndEvent missing exit code");
        }
      }
    }

    if (exitCode === null) {
      throw new Error("process stream ended without EndEvent");
    }
    const tailOut = stdoutDecoder.decode();
    if (tailOut) {
      stdout += tailOut;
      onStdout?.(tailOut);
    }
    const tailErr = stderrDecoder.decode();
    if (tailErr) {
      stderr += tailErr;
      onStderr?.(tailErr);
    }
    return {
      stdout,
      stderr,
      exitCode,
    };
  }
}

export async function* iterConnectEvents(
  body: ReadableStream<Uint8Array>,
  control: StreamControl,
): AsyncGenerator<Record<string, any>> {
  for await (const { flags, payload } of readConnectFrames(body)) {
    control.reset();
    if (flags & CONNECT_COMPRESSED_FLAG) {
      throw new CubeSandboxError("unsupported compressed Connect stream message");
    }
    if (flags & CONNECT_END_STREAM_FLAG) {
      raiseConnectEndStream(payload);
      return;
    }
    const message = JSON.parse(payload.toString("utf-8"));
    const event = message.event;
    if (event !== undefined && event !== null) {
      yield event as Record<string, any>;
    }
  }
}

export function extractExitCode(end: Record<string, any>): number | null {
  if (end.exitCode !== undefined && end.exitCode !== null) {
    return Number(end.exitCode);
  }
  if (end.exit_code !== undefined && end.exit_code !== null) {
    return Number(end.exit_code);
  }
  const parsed = exitCodeFromStatus(end.status);
  if (parsed !== null) {
    return parsed;
  }
  if (end.exited) {
    return 0;
  }
  return null;
}

export function isConnectNotFound(status: number, body: string): boolean {
  if (status === 404) {
    return true;
  }
  if (!body) {
    return false;
  }
  try {
    const parsed = JSON.parse(body);
    const code = parsed?.code;
    return typeof code === "string" && code.toLowerCase() === "not_found";
  } catch {
    return false;
  }
}
