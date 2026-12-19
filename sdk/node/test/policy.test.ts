// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest";

import { ApiError } from "../src/exceptions.js";
import {
  convertE2BPerHostRules,
  normalizeRulesArg,
  renderInject,
  SECRET_MAX_BYTES,
  serializeRule,
  validateAllowOutDomainsRequireDenyAll,
  type Rule,
} from "../src/policy.js";

describe("serializeRule", () => {
  it.each([
    { host: "example.com:80", scheme: " HTTP " },
    { host: "*.example.com:443", scheme: "https" },
    { host: "198.51.100.1:8080", scheme: " Http ", port: 8080 },
  ])("accepts a matching host port in %o", (match) => {
    const wire = serializeRule({ name: "ok", match: match as Rule["match"], action: { allow: true } });
    expect(wire.match).toMatchObject({ host: match.host, scheme: match.scheme.trim().toLowerCase() });
  });

  it.each([
    { host: "example.com:80" },
    { host: "example.com:80", scheme: "https" },
    { host: "example.com:443", scheme: "https", port: 8443 },
    { host: "example.com:080", scheme: "http" },
    { host: "example.com:http", scheme: "http" },
    { host: "example.com:", scheme: "http" },
    { host: "[::1]:443", scheme: "https" },
    { host: ":80", scheme: "http" },
  ])("rejects an invalid or ambiguous host port in %o", (match) => {
    expect(() =>
      serializeRule({ name: "bad", match: match as Rule["match"], action: { allow: true } }),
    ).toThrow(/match\.host/);
  });

  it.each([
    { host: "0.0.0.0" },
    { host: "0.0.0.0/32" },
    { host: "0.0.0.0:80" },
    { host: "[0.0.0.0]:80" },
    { sni: "0.0.0.0" },
    { sni: "0.0.0.0." },
  ])("rejects the unspecified address in %o", (match) => {
    expect(() => serializeRule({ name: "bad", match, action: { allow: false } })).toThrow(
      "0.0.0.0",
    );
  });

  it.each([
    { host: "0.0.0.0/0" },
    { sni: "0.0.0.0/0" },
    { host: "198.51.100.0/24" },
    { sni: "198.51.100.0/31" },
    { host: "198.51.100.0/24:443", scheme: "https" as const },
  ])("rejects a subnet in %o", (match) => {
    expect(() => serializeRule({ name: "bad", match, action: { allow: true } })).toThrow(/match\.(host|sni)/);
  });

  it.each([
    { host: "198.51.100.1" },
    { host: "198.51.100.1/32" },
    { host: "198.51.100.1", scheme: "HTTPS" },
    { host: "198.51.100.1:8443", scheme: "https", port: 8443 },
    { host: "198.51.100.1/32:443", scheme: "https" },
    { sni: "198.51.100.1" },
    { sni: "198.51.100.1/32", scheme: "https" },
    { sni: "2001:db8::1" },
    { sni: "" },
    { sni: "", scheme: "http" },
    { sni: "", scheme: "https" },
    { sni: "  " },
    { sni: "example.com", scheme: " HTTP " },
    { sni: "*", scheme: "http" },
  ])("rejects an invalid host or SNI for the scheme in %o", (match) => {
    expect(() =>
      serializeRule({ name: "bad", match: match as Rule["match"], action: { allow: true } }),
    ).toThrow(/match\.(host|sni)/);
  });

  it.each([
    {},
    { scheme: "https" as const },
    { host: "198.51.100.1", scheme: "http" as const },
    { host: "198.51.100.1/32", scheme: "http" as const },
    { host: "198.51.100.1/32:80", scheme: "http" as const },
    { host: "*" },
    { sni: "example.com" },
    { sni: "*.example.com" },
    { sni: "*" },
  ])("preserves a valid rule match in %o", (match) => {
    expect(serializeRule({ name: "ok", match, action: { allow: true } }).match).toEqual(match);
  });

  it("drops undefined match fields and always includes allow", () => {
    const wire = serializeRule({
      name: "r1",
      match: { host: "example.com" },
      action: { allow: false },
    });
    expect(wire).toEqual({
      name: "r1",
      match: { host: "example.com" },
      action: { allow: false },
    });
    expect((wire.match as Record<string, unknown>).scheme).toBeUndefined();
  });

  it("serializes a fully populated match", () => {
    const wire = serializeRule({
      name: "deepseek_api",
      match: {
        scheme: "https",
        host: "api.deepseek.com",
        method: ["POST"],
        path: "/v1/chat",
        sni: "api.deepseek.com",
      },
      action: { allow: true, audit: "metadata" },
    });
    expect(wire).toEqual({
      name: "deepseek_api",
      match: {
        scheme: "https",
        host: "api.deepseek.com",
        method: ["POST"],
        path: "/v1/chat",
        sni: "api.deepseek.com",
      },
      action: { allow: true, audit: "metadata" },
    });
  });

  it("accepts a catch-all rule without injection", () => {
    const wire = serializeRule({
      name: "audit_all",
      match: { host: "*", scheme: "http" },
      action: { allow: true, audit: "metadata" },
    });
    expect(wire.match).toEqual({ host: "*", scheme: "http" });
  });

  it("serializes injection on a catch-all rule", () => {
    const wire = serializeRule({
      name: "leak",
      match: { host: "*" },
      action: { allow: true, inject: [{ header: "Authorization", secret: "sek" }] },
    });
    expect((wire.action as Record<string, unknown>).inject).toEqual([
      { header: "Authorization", secret: "sek" },
    ]);
  });

  it("still allows injection on a wildcard domain", () => {
    const wire = serializeRule({
      name: "scoped",
      match: { host: "*.example.com" },
      action: { allow: true, inject: [{ header: "Authorization", secret: "sek" }] },
    });
    expect((wire.match as Record<string, unknown>).host).toBe("*.example.com");
  });

  it("accepts a catch-all port other than 80 or 443", () => {
    const wire = serializeRule({
      name: "wide",
      match: { sni: "*", port: 8443, scheme: "https" },
      action: { allow: true },
    });
    expect(wire.match).toEqual({ sni: "*", port: 8443, scheme: "https" });
  });

  it("serializes injected credentials", () => {
    const wire = serializeRule({
      name: "r1",
      match: { host: "api.example.com" },
      action: {
        allow: true,
        inject: [{ header: "Authorization", format: "Bearer ${SECRET}", secret: "sk_xxx" }],
      },
    });
    expect((wire.action as Record<string, unknown>).inject).toEqual([
      { header: "Authorization", secret: "sk_xxx", format: "Bearer ${SECRET}" },
    ]);
  });

  it("accepts an inject secret at the byte cap", () => {
    const secret = "x".repeat(SECRET_MAX_BYTES);
    const wire = serializeRule({
      name: "r1",
      match: { host: "api.example.com" },
      action: { allow: true, inject: [{ header: "Authorization", secret }] },
    });
    expect((wire.action as Record<string, unknown>).inject).toEqual([
      { header: "Authorization", secret },
    ]);
  });

  it("rejects an inject secret over the byte cap", () => {
    expect(() =>
      serializeRule({
        name: "r1",
        match: { host: "api.example.com" },
        action: {
          allow: true,
          inject: [{ header: "Authorization", secret: "x".repeat(SECRET_MAX_BYTES + 1) }],
        },
      }),
    ).toThrow("exceeds 2048 bytes");
  });

  it("emits port and normalizes scheme casing on the wire", () => {
    const wire = serializeRule({
      name: "r1",
      match: { host: "api.example.com", port: 8443, scheme: "HTTPS" as "https" },
      action: { allow: true },
    });
    expect(wire.match).toEqual({ host: "api.example.com", port: 8443, scheme: "https" });
  });

  it("rejects port without scheme", () => {
    expect(() =>
      serializeRule({
        name: "r1",
        match: { host: "api.example.com", port: 8443 },
        action: { allow: true },
      }),
    ).toThrow("match.port requires match.scheme to be set");
  });

  it("rejects out-of-range ports", () => {
    for (const port of [0, -1, 65536, 99999]) {
      expect(() =>
        serializeRule({
          name: "r1",
          match: { host: "api.example.com", port, scheme: "https" },
          action: { allow: true },
        }),
      ).toThrow("match.port must be in [1, 65535]");
    }
  });

  it("rejects non-integer ports", () => {
    expect(() =>
      serializeRule({
        name: "r1",
        match: { host: "api.example.com", port: 443.5, scheme: "https" },
        action: { allow: true },
      }),
    ).toThrow("match.port must be an int");
  });

  it("rejects unknown schemes", () => {
    expect(() =>
      serializeRule({
        name: "r1",
        match: { host: "api.example.com", scheme: "gopher" as "http" },
        action: { allow: true },
      }),
    ).toThrow("match.scheme must be 'http' or 'https'");
  });

  it("accepts scheme alone (legacy default-set filter)", () => {
    const wire = serializeRule({
      name: "r1",
      match: { host: "api.example.com", scheme: "https" },
      action: { allow: true },
    });
    expect(wire.match).toEqual({ host: "api.example.com", scheme: "https" });
  });
});

describe("renderInject", () => {
  it("substitutes the secret into a custom format", () => {
    expect(
      renderInject({ header: "Authorization", format: "Bearer ${SECRET}", secret: "sk_xxx" }),
    ).toBe("Bearer sk_xxx");
  });

  it("defaults to the bare secret when no format is provided", () => {
    expect(renderInject({ header: "X-Token", secret: "abc" })).toBe("abc");
  });
});

describe("convertE2BPerHostRules", () => {
  it("maps a single host + single header to one rule", () => {
    const rules = convertE2BPerHostRules({
      "api.example.com": [{ transform: { headers: { "X-Header": "Content" } } }],
    });
    expect(rules).toEqual([
      {
        name: "e2b-transform-api.example.com",
        match: { host: "api.example.com" },
        action: { allow: true, inject: [{ header: "X-Header", secret: "Content" }] },
      },
    ]);
  });

  it("preserves header insertion order for a single entry", () => {
    const rules = convertE2BPerHostRules({
      "api.example.com": [
        { transform: { headers: { Authorization: "Bearer sk_xxx", "X-Trace": "on" } } },
      ],
    });
    expect(rules[0].action.inject).toEqual([
      { header: "Authorization", secret: "Bearer sk_xxx" },
      { header: "X-Trace", secret: "on" },
    ]);
  });

  it("indexes rule names when a host has multiple entries", () => {
    const rules = convertE2BPerHostRules({
      "api.example.com": [
        { transform: { headers: { "X-A": "1" } } },
        { transform: { headers: { "X-B": "2" } } },
      ],
    });
    expect(rules.map((r) => r.name)).toEqual([
      "e2b-transform-api.example.com-0",
      "e2b-transform-api.example.com-1",
    ]);
  });

  it("converts a catch-all host key", () => {
    const rules = convertE2BPerHostRules({
      "*": [{ transform: { headers: { Authorization: "sek" } } }],
    });
    expect(rules).toEqual([
      {
        name: "e2b-transform-*",
        match: { host: "*" },
        action: { allow: true, inject: [{ header: "Authorization", secret: "sek" }] },
      },
    ]);
  });

  it("rejects a header value over the byte cap", () => {
    expect(() =>
      convertE2BPerHostRules({
        "api.example.com": [
          { transform: { headers: { Authorization: "x".repeat(SECRET_MAX_BYTES + 1) } } },
        ],
      }),
    ).toThrow("exceeds 2048 bytes");
  });
});

describe("normalizeRulesArg", () => {
  it("returns an empty array for undefined input", () => {
    expect(normalizeRulesArg(undefined)).toEqual([]);
  });

  it("passes a typed Rule array through unchanged", () => {
    const rules: Rule[] = [
      { name: "r1", match: { host: "x.com" }, action: { allow: true } },
    ];
    expect(normalizeRulesArg(rules)).toEqual(rules);
  });

  it("converts an E2B per-host mapping into rules", () => {
    const rules = normalizeRulesArg({
      "api.example.com": [{ transform: { headers: { "X-Header": "Content" } } }],
    });
    expect(rules).toEqual([
      {
        name: "e2b-transform-api.example.com",
        match: { host: "api.example.com" },
        action: { allow: true, inject: [{ header: "X-Header", secret: "Content" }] },
      },
    ]);
  });
});

describe("validateAllowOutDomainsRequireDenyAll", () => {
  it("does not reject wider networks or zero denyOut entries", () => {
    expect(() =>
      validateAllowOutDomainsRequireDenyAll(
        ["0.0.0.0/0", "0.0.0.0/31", "198.51.100.0/24"],
        ["0.0.0.0", "0.0.0.0/32", "203.0.113.0/24"],
      ),
    ).not.toThrow();
  });

  it("throws ApiError(400) when a domain is allowed without deny-all", () => {
    let thrown: unknown;
    try {
      validateAllowOutDomainsRequireDenyAll(["api.example.com"], ["203.0.113.0/24"]);
    } catch (err) {
      thrown = err;
    }
    expect(thrown).toBeInstanceOf(ApiError);
    expect((thrown as ApiError).statusCode).toBe(400);
  });

  it("passes when 0.0.0.0/0 is present in denyOut", () => {
    expect(() =>
      validateAllowOutDomainsRequireDenyAll(["api.example.com"], ["0.0.0.0/0"]),
    ).not.toThrow();
  });

  it("passes when defaultDenyAll is true", () => {
    expect(() =>
      validateAllowOutDomainsRequireDenyAll(["api.example.com"], undefined, true),
    ).not.toThrow();
  });

  it("ignores pure-IP / CIDR allowOut targets", () => {
    expect(() => validateAllowOutDomainsRequireDenyAll(["8.8.8.8/32"])).not.toThrow();
    expect(() => validateAllowOutDomainsRequireDenyAll(["8.8.8.8"])).not.toThrow();
    expect(() => validateAllowOutDomainsRequireDenyAll([])).not.toThrow();
  });

  it("accepts wildcard domains when deny-all is present", () => {
    expect(() =>
      validateAllowOutDomainsRequireDenyAll(["*.example.com"], ["0.0.0.0/0"]),
    ).not.toThrow();
  });
});

describe("port-scoped allowOut targets", () => {
  it.each([
    "203.0.113.10:993:tcp",
    "8.8.8.8:53:UDP",
    "1.2.3.4:65535:tcp",
    "8.8.8.8:icmp",
    "10.0.0.56/32:3000:tcp",
    "10.0.0.56/32:icmp",
  ])("accepts IP target %s without deny-all", (target) => {
    expect(() => validateAllowOutDomainsRequireDenyAll([target])).not.toThrow();
  });

  it.each(["api.example.com:8443:https", "*.example.com:9443:https", "API.Example.com.:8080:HTTP"])(
    "treats domain target %s as a domain that needs deny-all",
    (target) => {
      expect(() => validateAllowOutDomainsRequireDenyAll([target])).toThrow(ApiError);
      expect(() => validateAllowOutDomainsRequireDenyAll([target], ["0.0.0.0/0"])).not.toThrow();
      expect(() => validateAllowOutDomainsRequireDenyAll([target], undefined, true)).not.toThrow();
    },
  );

  it.each([
    "0.0.0.0",
    " 0.0.0.0/32 ",
    "0.0.0.0:443:tcp",
    "0.0.0.0/32:53:udp",
    "0.0.0.0:icmp",
    "1.2.3.4:993",
    "1.2.3.4:tcp",
    "1.2.3.4:0:tcp",
    "1.2.3.4:65536:tcp",
    "1.2.3.4:099:tcp",
    "1.2.3.4:+99:tcp",
    "1.2.3.4: 99:tcp",
    "1.2.3.4:0:icmp",
    "1.2.3.4:993:icmp",
    "1.2.3.4:icmp:8",
    "1.2.3.4:993:sctp",
    "1.2.3.4:443:https",
    "1.2.3.4:993:tcp:x",
    "10.0.0.0/24:993:tcp",
    "1.2.3.4/31:993:tcp",
    "/32:993:tcp",
    "10.0.0.56/32/24:3000:tcp",
    "10.0.0.56/32/:3000:tcp",
    "foo.com/32:53:udp",
    "1.2.3.4/032:icmp",
    ":993:tcp",
    "999.1.1.1:53:udp",
    "a b.com:8443:https",
    "api.*.example.com:8443:https",
    "imap.qq.com:993:tcp",
    "dns.example.com:53:udp",
    "example.com:icmp",
  ])("rejects %s with ApiError(400)", (target) => {
    let thrown: unknown;
    try {
      validateAllowOutDomainsRequireDenyAll([target], undefined, true);
    } catch (err) {
      thrown = err;
    }
    expect(thrown).toBeInstanceOf(ApiError);
    expect((thrown as ApiError).statusCode).toBe(400);
  });

  it("leaves IPv6 targets to the server", () => {
    expect(() => validateAllowOutDomainsRequireDenyAll(["2001:db8::1"])).not.toThrow();
    expect(() => validateAllowOutDomainsRequireDenyAll([], ["2001:db8::/32"])).not.toThrow();
  });

  it("rejects port-scoped denyOut targets", () => {
    expect(() => validateAllowOutDomainsRequireDenyAll([], ["1.2.3.4:22:tcp"])).toThrow(
      /deny_out does not support port-scoped targets/,
    );
  });
});
