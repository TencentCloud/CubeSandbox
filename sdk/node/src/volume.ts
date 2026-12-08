// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

/**
 * CubeSandbox persistent-volume management.
 *
 * e2b-compatible: the {@link Volume} static methods mirror the e2b SDK (and
 * the `cubesandbox` Python SDK's `Volume` class). Volumes survive sandbox
 * lifecycles; mount them at creation via `Sandbox.create({ volumeMounts })`.
 */

import { posix } from "node:path";

import { fetch, type Response } from "undici";

import { Config, type ConfigOptions, resolveConfig } from "./config.js";
import {
  ApiError,
  AuthenticationError,
  AuthenticationException,
  ContentVolumeNotFoundError,
  CubeSandboxError,
  VolumeException,
  VolumeInUseError,
  VolumeNotFoundError,
  VolumePathNotFoundException,
} from "./exceptions.js";
import { createIdleTimeout, type IdleTimeout } from "./stream.js";
import { controlFetch } from "./transport.js";

/**
 * Mirrors CubeAPI's `MAX_VOLUME_NAME_LEN` and the `^[a-zA-Z0-9_-]+$` rule
 * enforced in `CubeAPI/src/handlers/volumes.rs`. Validating client-side turns
 * an opaque HTTP 400 into a clean error at the call site.
 */
export const MAX_VOLUME_NAME_LEN = 128;
/** UTF-8 byte limit for opaque volume plugin input. */
export const MAX_VOLUME_PRIVATE_DATA_LEN = 1024;
const VOLUME_NAME_RE = /^[a-zA-Z0-9_-]+$/;

const INSPECT = Symbol.for("nodejs.util.inspect.custom");

function maskToken(token: string): string {
  return token ? "***" : "";
}

/** A CubeSandbox persistent volume descriptor. */
export class VolumeInfo {
  /** Stable identifier (equals ``name`` or an auto-generated UUID). */
  readonly volumeId: string;
  /** Human-readable display name. */
  readonly name: string;
  /**
   * Optional auth token issued by the volume plugin. Empty when the plugin
   * does not issue one, and always empty for entries returned by
   * {@link Volume.list} (tokens are only surfaced on create / get-single).
   * It is a data-plane credential: `toString`/`console.log` mask it, so read
   * the field directly when the actual value is needed.
   */
  readonly token: string;

  constructor(volumeId: string, name: string, token = "") {
    this.volumeId = volumeId;
    this.name = name;
    this.token = token;
  }

  static fromDict(data: Record<string, any>): VolumeInfo {
    return new VolumeInfo(
      data.volumeID ?? data.volume_id ?? "",
      data.name ?? "",
      data.token ?? "",
    );
  }

  /** Masks the token so the credential never leaks into logs or error text. */
  toString(): string {
    return `VolumeInfo(volumeId=${JSON.stringify(this.volumeId)}, name=${JSON.stringify(
      this.name,
    )}, token=${JSON.stringify(maskToken(this.token))})`;
  }

  /** `console.log` / `util.inspect` render the masked form as well. */
  [INSPECT](): string {
    return this.toString();
  }
}

/**
 * CubeSandbox mount options for one Volume attachment.
 *
 * Plain {@link Volume}, {@link VolumeInfo} and volume-ID string values remain
 * the e2b-compatible shorthand in ``volumeMounts``. Wrap a value only when
 * Cube-specific attachment options such as ``readOnly`` are needed.
 */
export class VolumeMount {
  readonly volume: Volume | VolumeInfo | string;
  readonly readOnly: boolean;

  constructor(volume: Volume | VolumeInfo | string, options: { readOnly?: boolean } = {}) {
    this.volume = volume;
    this.readOnly = options.readOnly ?? false;
  }
}

/**
 * ``Sandbox.create({ volumeMounts })`` argument — an e2b-compatible mapping of
 * mount path → volume, with an optional {@link VolumeMount} wrapper for
 * attachment-specific options.
 */
export type VolumeMountsArg = Record<string, Volume | VolumeInfo | string | VolumeMount>;

function validateName(name: string): void {
  if (!name) {
    return;
  }
  if (name.length > MAX_VOLUME_NAME_LEN) {
    throw new Error(
      `volume name must be at most ${MAX_VOLUME_NAME_LEN} characters, got ${name.length}`,
    );
  }
  if (!VOLUME_NAME_RE.test(name)) {
    throw new Error(
      `volume name must match ^[a-zA-Z0-9_-]+$ (letters, digits, '_' and '-'), got ${JSON.stringify(name)}`,
    );
  }
}

/**
 * Reject volume IDs that are unsafe to embed in a URL path.
 *
 * Defense-in-depth against path traversal: a malicious ``volumeId`` such as
 * ``../other`` must not be interpolated into the request URL. The accepted
 * character class covers both named volumes and auto-generated UUIDs.
 */
function validateVolumeId(volumeId: string): string {
  if (typeof volumeId !== "string" || !volumeId) {
    throw new Error(`volumeId must be a non-empty string, got ${JSON.stringify(volumeId)}`);
  }
  if (!VOLUME_NAME_RE.test(volumeId)) {
    throw new Error(
      `volumeId must match ^[a-zA-Z0-9_-]+$ (letters, digits, '_' and '-'), got ${JSON.stringify(volumeId)}`,
    );
  }
  return volumeId;
}

export function resolveVolumeId(volume: Volume | VolumeInfo | string): string {
  if (volume instanceof Volume || volume instanceof VolumeInfo) {
    return volume.volumeId;
  }
  if (typeof volume === "string") {
    return volume;
  }
  throw new Error(
    "volumeMounts value must be a Volume, VolumeInfo, VolumeMount or volume-id string",
  );
}

/**
 * Validate a mount path before forwarding it to the backend: a clean absolute
 * POSIX path with no ``.``/``..`` segments. The backend validates as well;
 * this turns a malicious or typo'd path into a clean error at the call site.
 */
export function validateMountPath(path: string): string {
  if (typeof path !== "string" || !path) {
    throw new Error(`volume mount path must be a non-empty string, got ${JSON.stringify(path)}`);
  }
  if (!path.startsWith("/")) {
    throw new Error(
      `volume mount path must be absolute (start with '/'), got ${JSON.stringify(path)}`,
    );
  }
  for (const segment of path.split("/")) {
    if (segment === "." || segment === "..") {
      throw new Error(
        `volume mount path must not contain '.' or '..' segments, got ${JSON.stringify(path)}`,
      );
    }
  }
  return path;
}

/**
 * Serialize the e2b-style ``{path: volume}`` mapping into the wire format
 * shared with the Python and Go SDKs: ``[{name, path, readOnly?}]`` with
 * ``readOnly`` omitted when false.
 */
export function serializeVolumeMounts(mounts: VolumeMountsArg): Record<string, unknown>[] {
  const serialized: Record<string, unknown>[] = [];
  for (const [path, value] of Object.entries(mounts)) {
    const volume = value instanceof VolumeMount ? value.volume : value;
    const readOnly = value instanceof VolumeMount ? value.readOnly : false;
    const item: Record<string, unknown> = {
      name: validateVolumeId(resolveVolumeId(volume)),
      path: validateMountPath(path),
    };
    if (readOnly) {
      item.readOnly = true;
    }
    serialized.push(item);
  }
  return serialized;
}

/** Type of an entry inside a volume (e2b ``VolumeFileType``). */
export enum VolumeFileType {
  DIRECTORY = "directory",
  FILE = "file",
  SYMLINK = "symlink",
  UNKNOWN = "unknown",
}

/**
 * A file or directory inside a volume (e2b ``VolumeEntryStat``).
 *
 * The object store has no POSIX mode, owner or access time for a key; s3fs
 * keeps them as ``x-amz-meta-*`` headers on keys written through a sandbox
 * mount, and a listing returns none of them. ``defaulted`` names the fields
 * that hold a default instead of a stored value: mode 0640 for a file and 0750
 * for a directory, uid and gid 0, atime and ctime equal to mtime, and the Unix
 * epoch as the mtime of a directory that exists only as a key prefix.
 */
export interface VolumeEntryStat {
  name: string;
  type: VolumeFileType;
  path: string;
  size: number;
  mode: number;
  uid: number;
  gid: number;
  atime: Date;
  mtime: Date;
  ctime: Date;
  target?: string;
  defaulted: ReadonlySet<string>;
}

/** Common options for volume content reads. */
export interface VolumeContentOptions {
  /** Per-request timeout in milliseconds (overrides ``config.requestTimeoutMs``). */
  requestTimeoutMs?: number;
}

/** Options for {@link Volume.list}. */
export interface VolumeListOptions extends VolumeContentOptions {
  /** Directory recursion depth (1–3, default 1). */
  depth?: number;
}

/** Options for {@link Volume.readFile}. */
export interface VolumeReadFileOptions extends VolumeContentOptions {
  /** Output format: ``"text"`` (default), ``"bytes"``, or ``"stream"``. */
  format?: "text" | "bytes" | "stream";
  /** Idle read timeout in milliseconds for streamed downloads (default 60000). */
  streamIdleTimeoutMs?: number;
}

/** e2b's idle read timeout for streamed downloads; it resets on every chunk. */
const STREAM_IDLE_TIMEOUT_MS = 60_000;
const MAX_LIST_DEPTH = 3;
const MAX_LIST_KEYS = 10_000;
/**
 * Stops a store that keeps returning empty truncated pages; the s3 plugin
 * lists 1000 keys per page, so MAX_LIST_KEYS needs 10.
 */
const MAX_LIST_PAGES = 20;
const EPOCH = new Date(0);
const UTF8_DECODER = new TextDecoder("utf-8");

const XML_ENTITIES: Record<string, string> = {
  amp: "&",
  lt: "<",
  gt: ">",
  quot: '"',
  apos: "'",
};

function unescapeXml(value: string): string {
  return value.replace(
    /&(?:#x([0-9a-fA-F]+)|#(\d+)|(amp|lt|gt|quot|apos));/g,
    (match, hex: string | undefined, dec: string | undefined, named: string | undefined) => {
      if (named) {
        return XML_ENTITIES[named];
      }
      const cp = hex ? parseInt(hex, 16) : parseInt(dec!, 10);
      return Number.isInteger(cp) && cp >= 0 && cp <= 0x10ffff
        ? String.fromCodePoint(cp)
        : match;
    },
  );
}

function xmlTagText(xml: string, localName: string): string | undefined {
  const re = new RegExp(
    `<(?:[\\w.-]+:)?${localName}(?:\\s[^<>]*)?>([^<]*)<\\/(?:[\\w.-]+:)?${localName}>`,
  );
  const match = re.exec(xml);
  return match ? unescapeXml(match[1]) : undefined;
}

interface S3ListObject {
  key: string;
  size: number;
  modified: Date | null;
}

interface S3ListPage {
  contents: S3ListObject[];
  prefixes: string[];
  nextToken: string | null;
}

function parseS3List(rawXml: string): S3ListPage {
  const cleaned = rawXml.replace(/<!--[\s\S]*?-->/g, "");
  if (!/<(?:[\w.-]+:)?ListBucketResult\b/.test(cleaned)) {
    throw new VolumeException("invalid object store listing response");
  }
  const contents: S3ListObject[] = [];
  const contentsRe = /<(?:[\w.-]+:)?Contents(?:\s[^<>]*)?>([\s\S]*?)<\/(?:[\w.-]+:)?Contents>/g;
  let match: RegExpExecArray | null;
  while ((match = contentsRe.exec(cleaned)) !== null) {
    const block = match[1];
    const key = xmlTagText(block, "Key") ?? "";
    const sizeText = xmlTagText(block, "Size");
    const size = sizeText ? Number.parseInt(sizeText, 10) || 0 : 0;
    const modText = xmlTagText(block, "LastModified");
    let modified: Date | null = null;
    if (modText) {
      const parsed = new Date(modText.trim());
      if (!Number.isNaN(parsed.getTime())) {
        modified = parsed;
      }
    }
    contents.push({ key, size, modified });
  }

  const prefixes: string[] = [];
  const cpRe = /<(?:[\w.-]+:)?CommonPrefixes(?:\s[^<>]*)?>([\s\S]*?)<\/(?:[\w.-]+:)?CommonPrefixes>/g;
  while ((match = cpRe.exec(cleaned)) !== null) {
    const prefix = xmlTagText(match[1], "Prefix");
    if (prefix !== undefined) {
      prefixes.push(prefix);
    }
  }

  const truncated = (xmlTagText(cleaned, "IsTruncated") ?? "").trim() === "true";
  const token = xmlTagText(cleaned, "NextContinuationToken") ?? null;
  return { contents, prefixes, nextToken: truncated && token ? token : null };
}

function parseStoreErrorMessage(rawXml: string, status: number): string {
  const msg = xmlTagText(rawXml, "Message")?.trim();
  return msg || `HTTP ${status}`;
}

function stripSlashes(p: string): string {
  return p.replace(/^\/+|\/+$/g, "");
}

function safeHost(rawUrl: string): string {
  try {
    return new URL(rawUrl).host;
  } catch {
    return "";
  }
}

function parseStrictInt(raw: string): number | undefined {
  const trimmed = raw.trim();
  if (!/^[+-]?\d+$/.test(trimmed)) {
    return undefined;
  }
  const n = Number(trimmed);
  return Number.isSafeInteger(n) ? n : undefined;
}

function parseUnixTime(raw: string): Date | undefined {
  const trimmed = raw.trim();
  if (!trimmed) {
    return undefined;
  }
  const secs = Number(trimmed);
  if (!Number.isFinite(secs)) {
    return undefined;
  }
  const d = new Date(secs * 1000);
  return Number.isNaN(d.getTime()) ? undefined : d;
}

function buildEntry(
  entryPath: string,
  kind: VolumeFileType,
  size: number,
  modified: Date | null,
  meta: Record<string, string>,
): VolumeEntryStat {
  const defaulted = new Set<string>();

  const parseField = <T>(name: string, parse: (v: string) => T | undefined, fallback: T): T => {
    const raw = meta[name];
    if (raw !== undefined) {
      const parsed = parse(raw);
      if (parsed !== undefined) {
        return parsed;
      }
    }
    defaulted.add(name);
    return fallback;
  };

  const mtime = parseField("mtime", parseUnixTime, modified ?? EPOCH);
  if (modified !== null) {
    defaulted.delete("mtime");
  }
  const defaultMode = kind === VolumeFileType.DIRECTORY ? 0o750 : 0o640;
  return {
    name: posix.basename(entryPath) || "/",
    type: kind,
    path: entryPath,
    size,
    mode: parseField("mode", (v) => {
      const n = parseStrictInt(v);
      return n === undefined ? undefined : n & 0o7777;
    }, defaultMode),
    uid: parseField("uid", parseStrictInt, 0),
    gid: parseField("gid", parseStrictInt, 0),
    atime: parseField("atime", parseUnixTime, mtime),
    mtime,
    ctime: parseField("ctime", parseUnixTime, mtime),
    defaulted,
  };
}

function headEntry(entryPath: string, kind: VolumeFileType, resp: Response): VolumeEntryStat {
  const meta: Record<string, string> = {};
  for (const [k, v] of resp.headers.entries()) {
    const lower = k.toLowerCase();
    if (lower.startsWith("x-amz-meta-")) {
      meta[lower.slice("x-amz-meta-".length)] = v;
    }
  }
  const rawMod = resp.headers.get("last-modified");
  let modified: Date | null = null;
  if (rawMod) {
    const d = new Date(rawMod);
    if (!Number.isNaN(d.getTime())) {
      modified = d;
    }
  }
  const size =
    kind === VolumeFileType.FILE
      ? Number.parseInt(resp.headers.get("content-length") ?? "0", 10) || 0
      : 0;
  return buildEntry(entryPath, kind, size, modified, meta);
}

function readOnlyError(method: string): never {
  throw new Error(`Volume.${method} is not supported yet: volume content is read-only`);
}

async function readControlErrorMessage(resp: {
  status: number;
  text: () => Promise<string>;
}): Promise<string> {
  let msg = "";
  try {
    const raw = (await resp.text()).trim();
    try {
      const body = JSON.parse(raw) as Record<string, unknown>;
      msg =
        (typeof body.message === "string" && body.message) ||
        (typeof body.detail === "string" && body.detail) ||
        raw;
    } catch {
      msg = raw;
    }
  } catch {
    msg = "";
  }
  return msg || `HTTP ${resp.status}`;
}

async function checkVolumeResponse(resp: {
  ok: boolean;
  status: number;
  text: () => Promise<string>;
}): Promise<void> {
  if (resp.ok) {
    return;
  }
  const msg = await readControlErrorMessage(resp);
  const code = resp.status;
  if (code === 401 || code === 403) {
    throw new AuthenticationError(msg, code);
  }
  if (code === 404) {
    throw new VolumeNotFoundError(msg, code);
  }
  // CubeMaster refuses to delete a mounted volume with "volume <id> is in use
  // by <n> node(s); ..." relayed as HTTP 409. The duplicate-name 409 ("volume
  // already exists") intentionally stays a generic ApiError.
  if (code === 409 && msg.toLowerCase().includes("in use")) {
    throw new VolumeInUseError(msg, code);
  }
  throw new ApiError(msg, code);
}

interface ContentUrlsResponse {
  urls?: Record<string, string>;
  prefix?: string;
  expiresAt?: number;
}

/**
 * CubeSandbox persistent volume.
 *
 * e2b-compatible: static methods manage volumes ({@link Volume.create},
 * {@link Volume.list}, {@link Volume.getInfo}, {@link Volume.connect},
 * {@link Volume.destroy}); instance methods read volume content directly from
 * the object store ({@link readFile}, {@link list}, {@link getInfo},
 * {@link exists}).
 */
export class Volume extends VolumeInfo {
  private readonly _config: Config;

  constructor(
    volumeId: string,
    name: string,
    token = "",
    config?: Config | ConfigOptions,
  ) {
    super(volumeId, name, token);
    this._config = resolveConfig(config);
  }

  private static fromInfo(info: VolumeInfo, cfg: Config): Volume {
    return new Volume(info.volumeId, info.name, info.token, cfg);
  }

  /** Masks the token, same as {@link VolumeInfo.toString}. */
  override toString(): string {
    return super.toString().replace("VolumeInfo(", "Volume(");
  }

  override [INSPECT](): string {
    return this.toString();
  }

  /**
   * POST /volumes — create a new persistent volume.
   *
   * e2b-compatible by default: when ``driver`` is omitted, no driver is sent
   * and the backend falls back to its *first configured* volume plugin. Pass a
   * non-empty ``driver`` to pin a specific plugin (a CubeSandbox extension),
   * e.g. ``"cos"`` or ``"nfs"`` — it must match a ``volume_plugins[].name``
   * entry in the CubeMaster config.
   *
   * ``name`` is optional: it must match ``^[a-zA-Z0-9_-]+$`` and be at most
   * {@link MAX_VOLUME_NAME_LEN} characters; when omitted the server generates
   * a UUID used as both the volume name and volume ID.
   */
  static async create(
    options: { name?: string; driver?: string; config?: Config | ConfigOptions } = {},
  ): Promise<Volume> {
    return Volume.createRequest(options);
  }

  /**
   * Create via POST /v2/volumes. Requires CubeAPI, every serving CubeMaster,
   * and Cubelet at version 0.8.0 or newer, a plugin that supports this
   * protocol, and this SDK at version 0.8.0 or newer.
   * privateData must be valid UTF-8 of at most 1024 bytes without NUL or
   * characters outside the BMP; use credential references, never plaintext
   * secrets.
   * Empty strings are forwarded. Existing get/delete/mount APIs still apply.
   * Unsupported servers return an error; this never falls back to /volumes.
   */
  static async createWithPrivateData(options: {
    privateData: string;
    name?: string;
    driver?: string;
    config?: Config | ConfigOptions;
  }): Promise<Volume> {
    if (typeof options.privateData !== "string") {
      throw new TypeError("private_data must be a string");
    }
    if (Buffer.byteLength(options.privateData, "utf8") > MAX_VOLUME_PRIVATE_DATA_LEN) {
      throw new Error(`private_data exceeds max length ${MAX_VOLUME_PRIVATE_DATA_LEN}`);
    }
    if (options.privateData.includes("\0")) {
      throw new Error("private_data must not contain NUL");
    }
    for (const character of options.privateData) {
      const codePoint = character.codePointAt(0)!;
      if (codePoint >= 0xd800 && codePoint <= 0xdfff) {
        throw new Error("private_data must be valid UTF-8");
      }
      if (codePoint > 0xffff) {
        throw new Error("private_data must not contain characters outside the BMP");
      }
    }
    return Volume.createRequest(options, options.privateData);
  }

  private static async createRequest(
    options: { name?: string; driver?: string; config?: Config | ConfigOptions },
    privateData?: string,
  ): Promise<Volume> {
    const name = options.name ?? "";
    validateName(name);
    const cfg = resolveConfig(options.config);
    const payload: Record<string, unknown> = { name };
    if (options.driver) {
      payload.driver = options.driver;
    }
    const path = privateData === undefined ? "/volumes" : "/v2/volumes";
    if (privateData !== undefined) {
      payload.private_data = privateData;
    }
    const resp = await controlFetch(cfg, `${cfg.apiUrl}${path}`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
    });
    await checkVolumeResponse(resp);
    return Volume.fromInfo(VolumeInfo.fromDict((await resp.json()) as Record<string, any>), cfg);
  }

  /**
   * GET /volumes — list all volumes. Tokens are only surfaced on
   * create / get-single, so ``token`` is always empty in list results.
   */
  static async list(
    options: { config?: Config | ConfigOptions } = {},
  ): Promise<VolumeInfo[]> {
    const cfg = resolveConfig(options.config);
    const resp = await controlFetch(cfg, `${cfg.apiUrl}/volumes`);
    await checkVolumeResponse(resp);
    const data = ((await resp.json()) as Record<string, any>[]) || [];
    return data.map((d) => VolumeInfo.fromDict(d));
  }

  /** GET /volumes/:id — fetch a single volume, including its token. */
  static async getInfo(
    volumeId: string,
    options: { config?: Config | ConfigOptions } = {},
  ): Promise<VolumeInfo> {
    validateVolumeId(volumeId);
    const cfg = resolveConfig(options.config);
    const resp = await controlFetch(cfg, `${cfg.apiUrl}/volumes/${volumeId}`);
    await checkVolumeResponse(resp);
    return VolumeInfo.fromDict((await resp.json()) as Record<string, any>);
  }

  /**
   * Connect to an existing volume (e2b compatible; wraps {@link getInfo}) and
   * return a live {@link Volume} instance.
   */
  static async connect(
    volumeId: string,
    options: { config?: Config | ConfigOptions } = {},
  ): Promise<Volume> {
    const cfg = resolveConfig(options.config);
    return Volume.fromInfo(await Volume.getInfo(volumeId, { config: cfg }), cfg);
  }

  /**
   * DELETE /volumes/:id — permanently delete a volume.
   *
   * e2b-compatible: resolves ``true`` on success and ``false`` when the volume
   * does not exist (treated as idempotent — "already gone"). Deleting a volume
   * does **not** auto-detach it from running sandboxes: while any sandbox
   * still mounts it, the server refuses with a {@link VolumeInUseError}.
   */
  static async destroy(
    volumeId: string,
    options: { config?: Config | ConfigOptions } = {},
  ): Promise<boolean> {
    validateVolumeId(volumeId);
    const cfg = resolveConfig(options.config);
    const resp = await controlFetch(cfg, `${cfg.apiUrl}/volumes/${volumeId}`, {
      method: "DELETE",
    });
    if (resp.status === 404) {
      return false;
    }
    await checkVolumeResponse(resp);
    return true;
  }

  // ── Volume content (read-only, direct from the object store) ──────────

  private async sign(
    op: "read" | "stat" | "list",
    path: string,
    options: { recursive?: boolean; continuation?: string; requestTimeoutMs?: number } = {},
  ): Promise<ContentUrlsResponse> {
    const id = validateVolumeId(this.volumeId);
    const body: Record<string, unknown> = { op, path };
    if (options.recursive) {
      body.recursive = true;
    }
    if (options.continuation) {
      body.continuation = options.continuation;
    }
    const timeoutMs = options.requestTimeoutMs ?? this._config.requestTimeoutMs;
    const resp = await controlFetch(this._config, `${this._config.apiUrl}/volumes/${id}/content-url`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
      signal: AbortSignal.timeout(timeoutMs),
    });
    if (resp.ok) {
      return (await resp.json()) as ContentUrlsResponse;
    }
    const msg = await readControlErrorMessage(resp);
    const code = resp.status;
    if (code === 404) {
      throw new ContentVolumeNotFoundError(`Volume ${this.volumeId} not found`, code);
    }
    if (code === 401 || code === 403) {
      throw new AuthenticationException(msg, code);
    }
    throw new VolumeException(msg, code);
  }

  private async fetchStore(
    method: "GET" | "HEAD",
    url: string,
    path: string,
    options: { missingOk?: boolean; signal?: AbortSignal; requestTimeoutMs?: number } = {},
  ): Promise<Response | null> {
    if (!url) {
      throw new VolumeException("control plane returned no presigned URL");
    }
    const host = safeHost(url);
    const signal =
      options.signal ?? AbortSignal.timeout(options.requestTimeoutMs ?? this._config.requestTimeoutMs);
    let resp: Response;
    try {
      // Never use controlFetch here: CubeAPI's Authorization header must not
      // be forwarded to the object store.
      resp = await fetch(url, { method, signal });
    } catch (err) {
      // Transport errors may include the signed URL; keep only the host.
      const name = err instanceof Error ? err.name : "Error";
      throw new VolumeException(`cannot reach the object store at ${host}: ${name}`);
    }
    if (resp.ok) {
      return resp;
    }
    const code = resp.status;
    let msg = `HTTP ${code}`;
    if (method !== "HEAD") {
      try {
        msg = parseStoreErrorMessage(await resp.text(), code);
      } catch {
        msg = `HTTP ${code}`;
      }
    } else {
      await resp.body?.cancel().catch(() => undefined);
    }
    if (code === 404) {
      if (options.missingOk) {
        return null;
      }
      throw new VolumePathNotFoundException(`Path ${path} not found`, code);
    }
    if (code === 401 || code === 403) {
      throw new AuthenticationException(`object store rejected the request: ${msg}`, code);
    }
    throw new VolumeException(`object store error: ${msg}`, code);
  }

  private async fetchStoreBytes(
    url: string,
    path: string,
    requestTimeoutMs?: number,
  ): Promise<Uint8Array> {
    const resp = (await this.fetchStore("GET", url, path, { requestTimeoutMs }))!;
    try {
      return new Uint8Array(await resp.arrayBuffer());
    } catch (err) {
      const name = err instanceof Error ? err.name : "Error";
      throw new VolumeException(
        `reading ${path} from the object store at ${safeHost(url)} failed: ${name}`,
      );
    }
  }

  /** List a directory in the volume; ``depth`` (1–3, default 1) recurses into subdirectories. */
  async list(path: string, options: VolumeListOptions = {}): Promise<VolumeEntryStat[]> {
    if (typeof path !== "string") {
      throw new TypeError("path must be a string");
    }
    const depth = options.depth ?? 1;
    if (!Number.isInteger(depth) || depth < 1 || depth > MAX_LIST_DEPTH) {
      throw new VolumeException(`depth must be between 1 and ${MAX_LIST_DEPTH}`, 400);
    }
    const trimmed = stripSlashes(path);
    const base = trimmed ? `/${trimmed}` : "";
    const entries = new Map<string, VolumeEntryStat>();

    const addImplicitDir = (parts: string[]): void => {
      const p = `${base}/${parts.join("/")}`;
      if (!entries.has(p)) {
        entries.set(p, buildEntry(p, VolumeFileType.DIRECTORY, 0, null, {}));
      }
    };

    let scanned = 0;
    let continuation: string | undefined;
    let completed = false;
    for (let pageNum = 0; pageNum < MAX_LIST_PAGES; pageNum++) {
      const signed = await this.sign("list", path, {
        recursive: depth > 1,
        continuation,
        requestTimeoutMs: options.requestTimeoutMs,
      });
      const listUrl = signed.urls?.list ?? "";
      const body = UTF8_DECODER.decode(
        await this.fetchStoreBytes(listUrl, path, options.requestTimeoutMs),
      );
      const page = parseS3List(body);
      const prefix = signed.prefix ?? "";
      scanned += page.contents.length + page.prefixes.length;
      if (scanned > MAX_LIST_KEYS) {
        throw new VolumeException(
          `${path} has more than ${MAX_LIST_KEYS} keys; list a subdirectory or a lower depth`,
          400,
        );
      }

      for (const { key, size, modified } of page.contents) {
        if (!key.startsWith(prefix) || key.length === prefix.length) {
          continue;
        }
        const rel = key.slice(prefix.length);
        const parts = rel.replace(/\/+$/, "").split("/");
        const limit = Math.min(parts.length, depth + 1);
        for (let i = 1; i < limit; i++) {
          addImplicitDir(parts.slice(0, i));
        }
        if (parts.length <= depth) {
          const p = `${base}/${parts.join("/")}`;
          const isDir = rel.endsWith("/");
          entries.set(
            p,
            buildEntry(
              p,
              isDir ? VolumeFileType.DIRECTORY : VolumeFileType.FILE,
              isDir ? 0 : size,
              modified,
              {},
            ),
          );
        }
      }
      for (const common of page.prefixes) {
        if (!common.startsWith(prefix)) {
          continue;
        }
        const rel = stripSlashes(common.slice(prefix.length));
        if (rel) {
          addImplicitDir(rel.split("/"));
        }
      }

      if (page.nextToken && page.nextToken === continuation) {
        throw new VolumeException("object store repeated a listing continuation token");
      }
      continuation = page.nextToken ?? undefined;
      if (!continuation) {
        completed = true;
        break;
      }
    }
    if (!completed) {
      throw new VolumeException(`${path} needs more than ${MAX_LIST_PAGES} listing pages`, 400);
    }

    if (entries.size === 0 && base) {
      const info = await this.getInfo(path, { requestTimeoutMs: options.requestTimeoutMs });
      if (info.type !== VolumeFileType.DIRECTORY) {
        throw new VolumeException(`Path ${path} is not a directory`, 400);
      }
    }
    return Array.from(entries.values()).sort((a, b) => (a.path < b.path ? -1 : a.path > b.path ? 1 : 0));
  }

  /** Return metadata for a file or directory inside the volume. */
  async getInfo(path: string, options: VolumeContentOptions = {}): Promise<VolumeEntryStat> {
    const signed = await this.sign("stat", path, { requestTimeoutMs: options.requestTimeoutMs });
    const urls = signed.urls ?? {};
    const entryPath = `/${stripSlashes(path)}`;

    for (const [name, kind] of [
      ["file", VolumeFileType.FILE],
      ["dir", VolumeFileType.DIRECTORY],
    ] as const) {
      const url = urls[name];
      if (!url) {
        continue;
      }
      const resp = await this.fetchStore("HEAD", url, path, {
        missingOk: true,
        requestTimeoutMs: options.requestTimeoutMs,
      });
      if (resp !== null) {
        const entry = headEntry(entryPath, kind, resp);
        await resp.body?.cancel().catch(() => undefined);
        return entry;
      }
    }

    if (urls.list) {
      const body = UTF8_DECODER.decode(
        await this.fetchStoreBytes(urls.list, path, options.requestTimeoutMs),
      );
      const page = parseS3List(body);
      if (page.contents.length === 0 && page.prefixes.length === 0) {
        throw new VolumePathNotFoundException(`Path ${path} not found`, 404);
      }
    }
    return buildEntry(entryPath, VolumeFileType.DIRECTORY, 0, null, {});
  }

  /** Whether ``path`` exists in the volume (``false`` on any 404, matching e2b). */
  async exists(path: string, options: VolumeContentOptions = {}): Promise<boolean> {
    try {
      await this.getInfo(path, options);
      return true;
    } catch (err) {
      if (err instanceof VolumePathNotFoundException) {
        return false;
      }
      throw err;
    }
  }

  /**
   * Read a file from the volume as ``"text"`` (default), ``"bytes"``, or a
   * lazily-opened ``"stream"`` of ``Uint8Array`` chunks.
   */
  async readFile(
    path: string,
    options?: VolumeReadFileOptions & { format?: "text" },
  ): Promise<string>;
  async readFile(
    path: string,
    options: VolumeReadFileOptions & { format: "bytes" },
  ): Promise<Uint8Array>;
  async readFile(
    path: string,
    options: VolumeReadFileOptions & { format: "stream" },
  ): Promise<ReadableStream<Uint8Array>>;
  async readFile(
    path: string,
    options: VolumeReadFileOptions = {},
  ): Promise<string | Uint8Array | ReadableStream<Uint8Array>> {
    const format = options.format ?? "text";
    if (format !== "text" && format !== "bytes" && format !== "stream") {
      throw new RangeError(`format must be 'text', 'bytes' or 'stream', got ${JSON.stringify(format)}`);
    }

    if (format === "stream") {
      // As in e2b / Python, the presign + GET requests start when reading begins.
      const idleMs =
        options.streamIdleTimeoutMs ?? options.requestTimeoutMs ?? STREAM_IDLE_TIMEOUT_MS;
      let reader: ReadableStreamDefaultReader<Uint8Array> | undefined;
      let idle: IdleTimeout | undefined;
      let host = "";
      const cleanup = (): void => {
        idle?.clear();
        idle = undefined;
      };
      return new ReadableStream<Uint8Array>(
        {
          pull: async (controller) => {
            try {
              if (!reader) {
                const signed = await this.sign("read", path, {
                  requestTimeoutMs: options.requestTimeoutMs,
                });
                const url = signed.urls?.file ?? "";
                host = safeHost(url);
                idle = createIdleTimeout(idleMs);
                const resp = (await this.fetchStore("GET", url, path, { signal: idle.signal }))!;
                if (!resp.body) {
                  cleanup();
                  controller.close();
                  return;
                }
                reader = (resp.body as unknown as ReadableStream<Uint8Array>).getReader();
              }
              const { done, value } = await reader.read();
              if (done) {
                cleanup();
                controller.close();
                return;
              }
              idle?.reset();
              controller.enqueue(value);
            } catch (err) {
              cleanup();
              await reader?.cancel().catch(() => undefined);
              if (err instanceof CubeSandboxError) {
                controller.error(err);
                return;
              }
              const name = err instanceof Error ? err.name : "Error";
              controller.error(
                new VolumeException(
                  `reading ${path} from the object store at ${host} failed: ${name}`,
                ),
              );
            }
          },
          cancel: async () => {
            cleanup();
            await reader?.cancel().catch(() => undefined);
          },
        },
        { highWaterMark: 0 },
      );
    }

    const signed = await this.sign("read", path, { requestTimeoutMs: options.requestTimeoutMs });
    const bytes = await this.fetchStoreBytes(
      signed.urls?.file ?? "",
      path,
      options.requestTimeoutMs,
    );
    return format === "bytes" ? bytes : UTF8_DECODER.decode(bytes);
  }

  /** Not supported yet: volume content is read-only. */
  async writeFile(
    _path: string,
    _data: string | Uint8Array,
    _options?: Record<string, unknown>,
  ): Promise<VolumeEntryStat> {
    readOnlyError("writeFile");
  }

  /** Not supported yet: volume content is read-only. */
  async makeDir(_path: string, _options?: Record<string, unknown>): Promise<VolumeEntryStat> {
    readOnlyError("makeDir");
  }

  /** Not supported yet: volume content is read-only. */
  async updateMetadata(
    _path: string,
    _options?: Record<string, unknown>,
  ): Promise<VolumeEntryStat> {
    readOnlyError("updateMetadata");
  }

  /** Not supported yet: volume content is read-only. */
  async remove(_path: string, _options?: Record<string, unknown>): Promise<void> {
    readOnlyError("remove");
  }
}
