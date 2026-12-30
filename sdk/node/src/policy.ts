// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

/**
 * L7 egress policy types — host/path/SNI matching, audit, credential
 * injection.
 *
 * These are pure data holders on the SDK side; matching and evaluation happen
 * server-side. {@link serializeRule} emits the camelCase JSON shape that nests
 * under ``network.rules`` in the ``POST /sandboxes`` payload.
 */

import { isIPv4, isIPv6 } from "node:net";

import { ApiError } from "./exceptions.js";

/** Align with e2b maxNetworkRuleHeaderValueLen; under nginx's 8k header buffers. */
export const SECRET_MAX_BYTES = 2048;

export type Scheme = "http" | "https";

export type Method =
  | "GET"
  | "HEAD"
  | "POST"
  | "PUT"
  | "PATCH"
  | "DELETE"
  | "OPTIONS"
  | "CONNECT"
  | "TRACE";

export type AuditLevel = "full" | "metadata" | "none";

/**
 * Rule match conditions. All fields optional; an empty match matches any
 * request. Semantics: AND across fields, OR within ``method``. Comparisons on
 * sni/host/scheme are case-insensitive (server-enforced).
 *
 * ``port`` + ``scheme`` together drive which TCP port CubeEgress intercepts
 * on the sandbox side. Both must be set together or both omitted:
 *
 * - Both omitted → default set ``{80/http, 443/https}`` (backward compatible).
 * - Both set → CubeEgress intercepts only that (host, port, scheme) tuple.
 *
 * Every rule sharing the same ``(host, port)`` MUST agree on ``scheme`` —
 * a port can only route to one nginx listener (HTTP → 8080, HTTPS → 8443).
 * The server rejects the whole policy if it detects a mismatch.
 */
export interface Match {
  sni?: string;
  host?: string;
  method?: Method[];
  path?: string;
  scheme?: Scheme;
  port?: number;
}

/**
 * Credential injection. Only honored when ``Action.allow`` is true and the
 * request is HTTPS with matching SNI/Host (server enforces).
 */
export interface Inject {
  header: string;
  secret: string;
  format?: string;
}

/**
 * Rule action.
 *
 * - ``allow: true`` — pass the request through; optional credential injection.
 * - ``allow: false`` — reject (HTTP 403); ``inject`` is ignored if set.
 * - ``audit`` defaults to ``"metadata"`` server-side when omitted.
 */
export interface Action {
  allow: boolean;
  inject?: Inject[];
  audit?: AuditLevel;
}

/** Egress rule. ``name`` is a human-readable label used for audit logging. */
export interface Rule {
  name: string;
  match: Match;
  action: Action;
}

/** E2B per-host request transform entry. */
export type Credential = {
  value: string;
  /** Defaults to headers only. Set body explicitly for JSON or form fields. */
  injectionLocation?: { header?: boolean; body?: boolean };
};
export type Credentials = Record<string, Credential & { allowedHosts: string[] }>;
export interface E2BTransformEntry {
  transform: { headers: Record<string, string> } | { credentials: Record<string, string | Credential> };
}

/** E2B per-host request transforms (host -> list of transform entries). */
export type E2BPerHostRules = Record<string, E2BTransformEntry[]>;

/** Accepted shapes for ``network.rules``. */
export type NetworkRules = Rule[] | E2BPerHostRules;

/** Render the final injected header value (preview helper). */
export function renderInject(inject: Inject): string {
  const fmt = inject.format ?? "${SECRET}";
  return fmt.replace("${SECRET}", inject.secret);
}

/**
 * Normalize *value* (strip + lowercase) and validate against http/https.
 *
 * Returns the normalized scheme, or ``undefined`` when *value* is absent.
 * Scheme matching is case-insensitive across the stack (Lua
 * ``normalize_scheme`` and cubevs both lowercase/strip), so the SDK
 * normalizes before the membership check and propagates the clean lowercase
 * value downstream.
 */
function validateScheme(value: unknown, field: string): Scheme | undefined {
  if (value === undefined) {
    return undefined;
  }
  if (typeof value !== "string") {
    throw new Error(`${field} must be 'http' or 'https', got ${JSON.stringify(value)}`);
  }
  const normalized = value.trim().toLowerCase();
  if (normalized !== "http" && normalized !== "https") {
    throw new Error(`${field} must be 'http' or 'https', got ${JSON.stringify(value)}`);
  }
  return normalized;
}

/**
 * Client-side validation of the port/scheme pair, mirroring the Python SDK
 * contract and the CubeAPI/CubeMaster server-side checks: a set port must be
 * an integer in [1, 65535] and must be paired with a scheme. Scheme alone
 * (no port) stays legal — it filters HTTP vs HTTPS on the default {80, 443}
 * set, which is the classic behavior, not the port-scoped feature.
 *
 * Not strictly required (the server would reject the same shape) but catches
 * typos before the network round-trip.
 */
function validateMatchPortScheme(match: Match): void {
  if (match.port !== undefined) {
    if (typeof match.port !== "number" || !Number.isInteger(match.port)) {
      throw new Error(`match.port must be an int, got ${typeof match.port}`);
    }
    if (match.port < 1 || match.port > 65535) {
      throw new Error(`match.port must be in [1, 65535], got ${match.port}`);
    }
    if (match.scheme === undefined) {
      throw new Error("match.port requires match.scheme to be set");
    }
  }
}

function serializeMatch(match: Match): Record<string, unknown> {
  // Validate and normalize before emitting the wire form so the canonical
  // lowercase scheme reaches the server regardless of caller casing.
  const scheme = validateScheme(match.scheme, "match.scheme");
  validateMatchPortScheme(match);
  const out: Record<string, unknown> = {};
  if (match.sni !== undefined) out.sni = match.sni;
  if (match.host !== undefined) out.host = match.host;
  if (match.method !== undefined) out.method = [...match.method];
  if (match.path !== undefined) out.path = match.path;
  if (scheme !== undefined) out.scheme = scheme;
  if (match.port !== undefined) out.port = match.port;
  return out;
}

function secretByteLength(secret: string): number {
  return new TextEncoder().encode(secret).length;
}

function validateInjectSecret(secret: string, field: string): void {
  if (secretByteLength(secret) > SECRET_MAX_BYTES) {
    throw new Error(`${field} exceeds ${SECRET_MAX_BYTES} bytes`);
  }
}

function serializeInject(inject: Inject): Record<string, unknown> {
  validateInjectSecret(inject.secret, "inject.secret");
  const out: Record<string, unknown> = { header: inject.header, secret: inject.secret };
  if (inject.format !== undefined) out.format = inject.format;
  return out;
}

function serializeAction(action: Action): Record<string, unknown> {
  const out: Record<string, unknown> = { allow: action.allow };
  if (action.audit !== undefined) out.audit = action.audit;
  if (action.inject !== undefined) out.inject = action.inject.map(serializeInject);
  return out;
}

/** Serialize a {@link Rule} to the wire JSON shape used by CubeEgress. */
export function serializeRule(rule: Rule, _index = 0): Record<string, unknown> {
  return {
    name: rule.name,
    match: serializeMatch(rule.match),
    action: serializeAction(rule.action),
  };
}

function isE2BPerHostRules(rules: NetworkRules): rules is E2BPerHostRules {
  return !Array.isArray(rules) && typeof rules === "object" && rules !== null;
}

function convertE2BTransformToInject(transform: {
  headers?: Record<string, string>;
}): Inject[] {
  if (typeof transform !== "object" || transform === null) {
    throw new Error("network.rules transform must be an object");
  }
  const headers = transform.headers;
  if (headers === undefined) {
    throw new Error("network.rules transform requires a 'headers' field");
  }
  if (typeof headers !== "object" || headers === null) {
    throw new Error("network.rules transform.headers must be an object");
  }
  const unknown = Object.keys(transform).filter((k) => k !== "headers");
  if (unknown.length > 0) {
    throw new Error(
      `network.rules transform has unsupported keys: ${JSON.stringify(unknown)}; ` +
        "only 'headers' is supported by the CubeEgress compatibility layer",
    );
  }
  const injects: Inject[] = [];
  for (const [name, value] of Object.entries(headers)) {
    if (!name) {
      throw new Error("network.rules transform.headers keys must be non-empty strings");
    }
    if (typeof value !== "string") {
      throw new Error(`network.rules transform.headers[${name}] must be a string`);
    }
    validateInjectSecret(value, `network.rules transform.headers[${name}]`);
    injects.push({ header: name, secret: value });
  }
  return injects;
}

/**
 * Convert E2B's per-host transform mapping into CubeEgress rules. Each
 * ``host -> [entry, ...]`` pair fans out into one rule per entry, preserving
 * list order. Generated rule names use the ``e2b-transform-<host>[-<index>]``
 * convention so compat-layer output is identifiable in audit logs.
 */
export function convertE2BPerHostRules(rules: E2BPerHostRules): Rule[] {
  const converted: Rule[] = [];
  for (const [host, entries] of Object.entries(rules)) {
    if (!host) {
      throw new Error("network.rules host keys must be non-empty strings");
    }
    if (!Array.isArray(entries)) {
      throw new Error(`network.rules[${host}] must be a list of transform entries`);
    }
    entries.forEach((entry, index) => {
      if (typeof entry !== "object" || entry === null) {
        throw new Error(`network.rules[${host}][${index}] must be an object`);
      }
      const transform = (entry as E2BTransformEntry).transform;
      if (transform === undefined) {
        throw new Error(
          `network.rules[${host}][${index}] is missing the 'transform' field`,
        );
      }
      const unknown = Object.keys(entry).filter((k) => k !== "transform");
      if (unknown.length > 0) {
        throw new Error(
          `network.rules[${host}][${index}] has unsupported keys: ` +
            `${JSON.stringify(unknown)}; only 'transform' is supported`,
        );
      }
      if (transform && typeof transform === "object" && "credentials" in transform) {
        throw new Error("Credential transforms must be bound using Sandbox.create or updateNetwork");
      }
      const injects = convertE2BTransformToInject(transform);
      const suffix = entries.length === 1 ? "" : `-${index}`;
      converted.push({
        name: `e2b-transform-${host}${suffix}`,
        match: { host },
        action: { allow: true, inject: injects },
      });
    });
  }
  return converted;
}

export function credentialPolicy(net: { rules?: NetworkRules; credentials?: Credentials }) {
  const names = new Set<string>();
  const credentials: Record<string, unknown>[] = [];
  function bind(name: string, spec: Credential | string, hosts: string[]) {
    if (!name || names.has(name) || !Array.isArray(hosts) || !hosts.length) {
      throw new Error("Credentials require unique names and allowed hosts");
    }
    const c = typeof spec === "string" ? { value: spec } : spec;
    if (!c || typeof c.value !== "string" || Object.keys(c).some(k => !["value", "injectionLocation", "allowedHosts"].includes(k))) {
      throw new Error("Invalid credential specification");
    }
    names.add(name);
    // Send the default explicitly, including to older API servers.
    const location = c.injectionLocation === undefined ? { header: true } : c.injectionLocation;
    credentials.push({ name, secret: c.value, allowed_hosts: hosts, injection_location: location });
  }
  for (const [name, spec] of Object.entries(net.credentials ?? {})) bind(name, spec, spec.allowedHosts);
  let rules = net.rules;
  if (rules && isE2BPerHostRules(rules)) {
    rules = Object.entries(rules).flatMap(([host, entries]): Rule[] => {
      const t = entries?.[0]?.transform;
      if (t && typeof t === "object" && "credentials" in t) {
        if (!host || !Array.isArray(entries) || entries.length !== 1 || Object.keys(entries[0]).length !== 1 ||
            Object.keys(t).length !== 1 || !t.credentials || typeof t.credentials !== "object" || Array.isArray(t.credentials) || !Object.keys(t.credentials).length) {
          throw new Error("Invalid credential transform");
        }
        for (const [name, spec] of Object.entries(t.credentials)) {
          if (typeof spec !== "string" && "allowedHosts" in spec) throw new Error("The rule already specifies the host");
          bind(name, spec, [host]);
        }
        return [{ name: `e2b-transform-${host}`, match: { host, scheme: "https", port: 443 }, action: { allow: true } }];
      }
      return convertE2BPerHostRules({ [host]: entries });
    });
  }
  return { rules, credentials };
}

/**
 * Normalize the ``network.rules`` argument to a list of {@link Rule} suitable
 * for {@link serializeRule}. Accepts either a CubeEgress rule array or an E2B
 * per-host transform mapping.
 */
export function normalizeRulesArg(rules?: NetworkRules): Rule[] {
  if (!rules) {
    return [];
  }
  if (isE2BPerHostRules(rules)) {
    return convertE2BPerHostRules(rules);
  }
  return rules;
}

const DENY_ALL_IPV4_CIDR = "0.0.0.0/0";
const ALLOW_OUT_DOMAIN_REQUIRES_DENY_ALL =
  "When specifying allowed domains in allow_out, you must disable public " +
  "outbound traffic or include '0.0.0.0/0' in deny_out to block all other traffic.";

function isIpAddress(target: string): boolean {
  // IPv4 dotted-decimal.
  if (/^\d{1,3}(\.\d{1,3}){3}$/.test(target)) {
    return target.split(".").every((p) => Number(p) <= 255);
  }
  // IPv6 (loose check — anything with a colon).
  return target.includes(":");
}

function isDottedDecimalLike(target: string): boolean {
  const parts = target.replace(/\.+$/, "").split(".");
  return parts.length === 4 && parts.every((p) => p.length > 0 && /^\d+$/.test(p));
}

function isValidDnsDomainName(domain: string): boolean {
  if (!domain || domain.length >= 255) {
    return false;
  }
  return domain.split(".").every(
    (label) =>
      label.length > 0 &&
      label.length <= 63 &&
      !label.startsWith("-") &&
      !label.endsWith("-") &&
      /^[a-zA-Z0-9-]+$/.test(label),
  );
}

/**
 * Whether an allowOut entry uses the port-scoped syntax
 * (`"<host>:<port>:tcp|udp"`, `"<host>:icmp"`). IPv6 literals and CIDRs
 * also contain ':' but are not port-scoped.
 */
function isPortScopedTarget(target: string): boolean {
  return target.includes(":") && !isIPv6(target.split("/", 1)[0]);
}

/**
 * Parse `"<host>:<port>:tcp|udp"` or `"<host>:icmp"` and return the host.
 * Mirrors the server: a port requires tcp or udp, icmp takes no port, and the
 * host is a single IPv4 address or a domain (no CIDR). Throws
 * {@link ApiError} (400) otherwise.
 */
function parsePortScopedTarget(target: string): string {
  const bad = (reason: string) => new ApiError(`invalid allow_out target '${target}': ${reason}`, 400);
  const parts = target.split(":");
  if (parts.length === 2) {
    if (parts[1].toLowerCase() !== "icmp") {
      throw bad("want <host>:<port>:tcp, <host>:<port>:udp or <host>:icmp");
    }
  } else if (parts.length === 3) {
    const [, port, rawProto] = parts;
    const proto = rawProto.toLowerCase();
    if (proto === "icmp") {
      throw bad("icmp takes no port, use <host>:icmp");
    }
    if (proto !== "tcp" && proto !== "udp") {
      throw bad("protocol must be tcp or udp");
    }
    if (!/^[1-9][0-9]{0,4}$/.test(port) || Number(port) > 65535) {
      throw bad("port must be a decimal number in 1-65535");
    }
  } else {
    throw bad("want <host>:<port>:tcp, <host>:<port>:udp or <host>:icmp");
  }

  let host = parts[0];
  if (host.includes("/")) {
    // "<ip>/32" names the same single address; anything wider cannot carry a port.
    // Split at the first "/" only, like the server: "1.2.3.4/32/24" has
    // prefix "32/24" and is rejected rather than truncated to "/32".
    const slash = host.indexOf("/");
    const addr = host.slice(0, slash);
    const prefix = host.slice(slash + 1);
    if (prefix !== "32" || !isIPv4(addr)) {
      throw bad(
        "a port-scoped target must be a single IPv4 address (optionally /32) or a domain, not a CIDR",
      );
    }
    host = addr;
  }
  if (!host) {
    throw bad("empty host");
  }
  if (isIPv4(host)) {
    return host;
  }
  if (isDottedDecimalLike(host)) {
    throw new ApiError(`unsupported allow_out IP target: ${target}`, 400);
  }
  if (!isDomainAllowOutTarget(host)) {
    throw new ApiError(`invalid allow_out domain target: ${target}`, 400);
  }
  return host;
}

function isDomainAllowOutTarget(target: unknown): boolean {
  if (typeof target !== "string") {
    return false;
  }
  const trimmed = target.trim();
  if (isPortScopedTarget(trimmed)) {
    try {
      return !isIPv4(parsePortScopedTarget(trimmed));
    } catch {
      return false;
    }
  }
  if (!trimmed || trimmed.includes("/")) {
    return false;
  }
  if (isIpAddress(trimmed)) {
    return false;
  }
  if (isDottedDecimalLike(trimmed)) {
    return false;
  }
  let domain = trimmed.replace(/\.+$/, "").toLowerCase();
  if (domain.startsWith("*.")) {
    domain = domain.slice(2);
  } else if (domain.includes("*")) {
    return false;
  }
  return isValidDnsDomainName(domain);
}

/**
 * Validate ``allowOut`` / ``denyOut`` client-side. Port-scoped allowOut
 * entries (``"<host>:<port>:tcp"``, ``"<host>:<port>:udp"``, ``"<host>:icmp"``)
 * must be well formed, denyOut takes none, and allowing specific domains
 * (port-scoped ones included) is only permitted when all other egress is
 * denied (public traffic off, or ``0.0.0.0/0`` in ``denyOut``). Throws
 * {@link ApiError} otherwise. Mirrors the Python SDK.
 */
export function validateAllowOutDomainsRequireDenyAll(
  allowOut?: string[],
  denyOut?: string[],
  defaultDenyAll = false,
): void {
  for (const target of allowOut ?? []) {
    if (typeof target === "string" && isPortScopedTarget(target.trim())) {
      parsePortScopedTarget(target.trim());
    }
  }
  for (const target of denyOut ?? []) {
    if (typeof target === "string" && isPortScopedTarget(target.trim())) {
      throw new ApiError(
        `invalid deny_out target '${target.trim()}': deny_out does not support port-scoped targets`,
        400,
      );
    }
  }
  if (!(allowOut ?? []).some(isDomainAllowOutTarget)) {
    return;
  }
  if (
    defaultDenyAll ||
    (denyOut ?? []).some((target) => String(target).trim() === DENY_ALL_IPV4_CIDR)
  ) {
    return;
  }
  throw new ApiError(ALLOW_OUT_DOMAIN_REQUIRES_DENY_ALL, 400);
}
