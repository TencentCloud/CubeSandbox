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
 * IPv4 hosts (including /32) require explicit ``scheme: "http"``. SNI accepts
 * domains and wildcards with ``scheme: "https"`` or no scheme, never IPs.
 *
 * ``port`` requires ``scheme``. Without ``port``, steering and allow rules use
 * HTTP/80 or HTTPS/443 (both if ``scheme`` is omitted). A deny without ``port``
 * also matches other ports already steered for that scheme, or all steered
 * ports if ``scheme`` is omitted. A ``host:port`` suffix does not replace
 * ``port``: it requires ``scheme`` and must equal ``port`` or, if omitted,
 * the scheme default.
 * All rules and ``allowOut`` domains sharing a port in one sandbox must
 * agree on the scheme, even when the hosts differ.
 *
 * HTTPS without valid domain SNI is denied by default. It can pass through
 * only if no rule covers that HTTPS port and a separate IP grant in
 * ``allowOut`` covers the original destination IP and TCP port.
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
 * Inject headers only on allowed requests. HTTP sends injected credentials
 * in cleartext. HTTPS injection requires TLS interception (MITM) and a Host
 * matching the SNI. TLS passthrough never injects headers.
 */
export interface Inject {
  header: string;
  secret: string;
  format?: string;
}

/**
 * Rule action.
 *
 * - ``allow: true`` — allow the request; optional credential injection.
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
export interface E2BTransformEntry {
  transform: { headers: Record<string, string> };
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

// Strip port/protocol suffixes and /32 for single-address checks.
function targetHost(target?: string): string {
  if (!target) return "";
  let host = target.split(":", 1)[0].trim();
  if (host.startsWith("[") && host.endsWith("]")) host = host.slice(1, -1);
  return host.replace(/\/32$/, "").replace(/\.+$/, "");
}

function validMatchCIDR(target?: string): boolean {
  if (!target?.includes("/")) return true;
  const raw = target.trim();
  const slash = raw.indexOf("/");
  const prefix = raw.slice(slash + 1).split(":", 1)[0];
  return prefix === "32" && isIPv4(raw.slice(0, slash));
}

function validateMatchPortScheme(match: Match, scheme?: Scheme): void {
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
  if (match.host?.includes(":")) {
    const colon = match.host.indexOf(":");
    const port = match.port ?? (scheme === "http" ? 80 : scheme === "https" ? 443 : undefined);
    if (colon === 0 || port === undefined || match.host.slice(colon + 1) !== String(port)) {
      throw new Error(
        "match.host port requires match.scheme and must equal match.port or its scheme default",
      );
    }
  }
}

function serializeMatch(match: Match): Record<string, unknown> {
  const host = targetHost(match.host);
  const sni = targetHost(match.sni);
  if (host === "0.0.0.0" || sni === "0.0.0.0") {
    throw new Error("match.host and match.sni cannot target 0.0.0.0");
  }
  if (!validMatchCIDR(match.host)) {
    throw new Error("match.host only supports single IPv4 /32 CIDRs, not subnets");
  }
  if (match.sni?.trim() === "") {
    throw new Error("match.sni must not be empty");
  }
  if (match.sni?.includes(":") || match.sni?.includes("/") || isIPv4(sni)) {
    throw new Error("match.sni must be a domain or wildcard, not an IP address or CIDR (including /32)");
  }
  // Validate and normalize before emitting the wire form so the canonical
  // lowercase scheme reaches the server regardless of caller casing.
  const scheme = validateScheme(match.scheme, "match.scheme");
  validateMatchPortScheme(match, scheme);
  if (scheme !== "http" && isIPv4(host)) {
    throw new Error("IPv4 match.host requires explicit match.scheme 'http'");
  }
  if (scheme === "http" && match.sni !== undefined) {
    throw new Error("match.sni cannot be used with match.scheme 'http'");
  }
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
 * Whether an allowOut entry uses the port-scoped syntax. IPv6 literals and CIDRs
 * also contain ':' but are not port-scoped.
 */
function isPortScopedTarget(target: string): boolean {
  return target.includes(":") && !isIPv6(target.split("/", 1)[0]);
}

/**
 * Parse `"<ip>:<port>:tcp|udp"`, `"<ip>:icmp"`, or `"<domain>:<port>:http|https"`
 * and return the host. Throws {@link ApiError} (400) otherwise.
 */
function parsePortScopedTarget(target: string): string {
  const bad = (reason: string) => new ApiError(`invalid allow_out target '${target}': ${reason}`, 400);
  const parts = target.split(":");
  if (parts.length !== 2 && parts.length !== 3) {
    throw bad("want <ip>:<port>:tcp|udp, <ip>:icmp, or <domain>:<port>:http|https");
  }

  let host = parts[0];
  if (host.includes("/")) {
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

  let isIp = false;
  if (isIPv4(host)) {
    isIp = true;
  } else if (isDottedDecimalLike(host)) {
    throw new ApiError(`unsupported allow_out IP target: ${target}`, 400);
  } else if (!isDomainAllowOutTarget(host)) {
    throw new ApiError(`invalid allow_out domain target: ${target}`, 400);
  }

  if (isIp) {
    if (parts.length === 2) {
      if (parts[1].toLowerCase() !== "icmp") {
        throw bad("want <ip>:<port>:tcp, <ip>:<port>:udp or <ip>:icmp");
      }
      return host;
    }
    const [, port, rawProto] = parts;
    const proto = rawProto.toLowerCase();
    if (proto === "icmp") {
      throw bad("icmp takes no port, use <ip>:icmp");
    }
    if (proto !== "tcp" && proto !== "udp") {
      throw bad("IP port-scoped protocol must be tcp or udp");
    }
    if (!/^[1-9][0-9]{0,4}$/.test(port) || Number(port) > 65535) {
      throw bad("port must be a decimal number in 1-65535");
    }
    return host;
  }

  if (parts.length !== 3) {
    throw bad("domain port-scoped targets must be <domain>:<port>:http|https");
  }
  const [, port, rawProto] = parts;
  const proto = rawProto.toLowerCase();
  if (proto !== "http" && proto !== "https") {
    throw bad("domain port-scoped protocol must be http or https");
  }
  if (!/^[1-9][0-9]{0,4}$/.test(port) || Number(port) > 65535) {
    throw bad("port must be a decimal number in 1-65535");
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
 * entries (TCP/UDP/ICMP for IPs, HTTP/HTTPS for domains)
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
    if (typeof target !== "string") continue;
    if (targetHost(target) === "0.0.0.0") {
      throw new ApiError(`invalid allow_out target '${target}': cannot target 0.0.0.0`, 400);
    }
    if (isPortScopedTarget(target.trim())) {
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
