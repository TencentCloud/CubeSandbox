-- Tests for lua/redactor.lua — the audit-log redaction contracts.
--
-- redactor is a pure module (no ngx.*), so these run from plain lua /
-- luajit like port_scheme_test. lua-cjson ships with openresty, not with
-- the CI luajit package, so cjson.safe is stubbed here: one sentinel
-- input decodes to a fixed table (exercising walk() and encode() end to
-- end), everything else fails so the failure / bounding paths stay
-- reachable. Header and cookie redaction, which need no JSON, carry the
-- behavioral weight.

package.path = "lua/?.lua;" .. package.path

-- The one input the stub parses successfully: secret keys at the top
-- level, nested inside an object, and benign array elements.
local SENTINEL = '{"session":"s1","nested":{"api_key":1234,"tags":["x",true]}}'

local decode_input = nil
local encode_input = nil
package.preload["cjson.safe"] = function()
    return {
        decode = function(s)
            if s == SENTINEL then
                return { session = "s1", nested = { api_key = 1234, tags = { "x", true } } }
            end
            -- Capture what redact_json actually hands to the parser so
            -- the max_bytes bounding can be asserted, and fail the parse
            -- so the decode_failed path stays reachable.
            decode_input = s
            return nil, "stub: not the sentinel input"
        end,
        encode = function(t)
            encode_input = t
            return "{}"
        end,
    }
end

local redactor = require "redactor"

local function assert_true(value, message)
    if not value then error(message or "expected true") end
end

local function assert_eq(got, want, message)
    if got ~= want then
        error(string.format("%s: got %q, want %q",
            message or "mismatch", tostring(got), tostring(want)))
    end
end

-- ---------- header deny list ----------

-- Exact deny list entries redact wholesale, and the match is on the
-- lowercased name while the output keeps the original key casing.
local out = redactor.redact_headers({
    ["X-Api-Key"] = "sk-123",
    ["TOKEN"] = "t",
    ["api-key"] = "k",
    ["x-auth-token"] = "t",
})
assert_eq(out["X-Api-Key"], "<redacted>", "x-api-key redacted")
assert_eq(out["TOKEN"], "<redacted>", "TOKEN redacted")
assert_eq(out["api-key"], "<redacted>", "api-key redacted")
assert_eq(out["x-auth-token"], "<redacted>", "x-auth-token redacted")

-- Fragment matching is deliberately substring-wide (module header): any
-- name carrying token/secret/key/password/credential/auth is a secret.
out = redactor.redact_headers({
    ["X-User-Token"] = "t",
    ["Client-Secret"] = "s",
    ["Private-Key"] = "k",
    ["Password-Hint"] = "p",
    ["Aws-Credential"] = "c",
    ["Proxy-Authorization"] = "Basic zzz",
})
assert_eq(out["X-User-Token"], "<redacted>", "token fragment")
assert_eq(out["Client-Secret"], "<redacted>", "secret fragment")
assert_eq(out["Private-Key"], "<redacted>", "key fragment")
assert_eq(out["Password-Hint"], "<redacted>", "password fragment")
assert_eq(out["Aws-Credential"], "<redacted>", "credential fragment")
assert_eq(out["Proxy-Authorization"], "<redacted:Basic>", "proxy-authorization keeps scheme")

-- Benign headers pass through untouched.
out = redactor.redact_headers({
    ["User-Agent"] = "curl/8.0",
    ["Accept"] = "application/json",
    ["Content-Type"] = "text/plain",
})
assert_eq(out["User-Agent"], "curl/8.0", "benign header kept")
assert_eq(out["Accept"], "application/json", "benign header kept")
assert_eq(out["Content-Type"], "text/plain", "benign header kept")

assert_true(type(redactor.redact_headers("not-a-table")) == "table",
    "non-table input returns an empty table")

-- ---------- Authorization scheme preservation ----------

out = redactor.redact_headers({ ["Authorization"] = "Bearer abc.def.ghi" })
assert_eq(out["Authorization"], "<redacted:Bearer>", "bearer scheme kept")

out = redactor.redact_headers({ ["Authorization"] = "basic Zm9vOmJhcg==" })
assert_eq(out["Authorization"], "<redacted:Basic>", "basic scheme capitalised")

out = redactor.redact_headers({ ["Authorization"] = "  bearer  xyz  " })
assert_eq(out["Authorization"], "<redacted:Bearer>", "surrounding space tolerated")

-- A value with no space is a bare token, not a scheme: flag it as raw.
out = redactor.redact_headers({ ["Authorization"] = "justarawtoken" })
assert_eq(out["Authorization"], "<redacted:raw>", "bare token flagged raw")

out = redactor.redact_headers({ ["Authorization"] = "" })
assert_eq(out["Authorization"], "<redacted:unknown>", "empty value unknown")

-- Multi-value Authorization is non-standard but must not leak either value.
out = redactor.redact_headers({
    ["Authorization"] = { "Bearer one", "Basic two" },
})
assert_eq(out["Authorization"][1], "<redacted:Bearer>", "multi-value [1]")
assert_eq(out["Authorization"][2], "<redacted:Basic>", "multi-value [2]")

-- ---------- cookie names kept, values never ----------

out = redactor.redact_headers({ ["Cookie"] = "session=abc; theme=dark; foo=bar" })
assert_eq(out["Cookie"], "<redacted; names=session,theme,foo>", "cookie names kept")

-- Values must not survive anywhere in the redacted form.
assert_true(not string.find(out["Cookie"], "abc", 1, true), "cookie value leaked")

-- Set-Cookie arrives as a multi-value header; names are merged in order.
-- Valueless attributes (HttpOnly) yield nothing, as they have no "=".
out = redactor.redact_headers({
    ["Set-Cookie"] = { "s=1; HttpOnly", "t=2" },
})
assert_eq(out["Set-Cookie"], "<redacted; names=s,t>", "set-cookie multi-value names")

-- Attribute pairs that carry a value (Path=, Domain=) are picked up as
-- names by the simple parser. Only names survive redaction, so nothing
-- leaks — pinned here so the behavior is explicit rather than accidental.
out = redactor.redact_headers({ ["Set-Cookie"] = "sid=9; Path=/; Domain=example.com" })
assert_eq(out["Set-Cookie"], "<redacted; names=sid,Path,Domain>",
    "valued attributes listed as names")
assert_true(not string.find(out["Set-Cookie"], "/", 1, true),
    "attribute value must not leak")
assert_true(not string.find(out["Set-Cookie"], "example.com", 1, true),
    "attribute domain must not leak")

-- Malformed / empty cookie values degrade to plain "<redacted>".
out = redactor.redact_headers({ ["Cookie"] = "novaluehere" })
assert_eq(out["Cookie"], "<redacted>", "malformed cookie")
out = redactor.redact_headers({ ["Cookie"] = "" })
assert_eq(out["Cookie"], "<redacted>", "empty cookie")

-- ---------- JSON body: failure and bounding paths ----------

local ok, reason = redactor.redact_json(nil)
assert_true(ok == nil and reason == "empty", "nil body reports empty")
ok, reason = redactor.redact_json("")
assert_true(ok == nil and reason == "empty", "empty body reports empty")
ok, reason = redactor.redact_json(12345)
assert_true(ok == nil and reason == "empty", "non-string body reports empty")

-- Decode failure surfaces the parser's reason under a decode_failed prefix.
ok, reason = redactor.redact_json("this is not json")
assert_true(ok == nil, "unparseable body returns nil")
assert_true(string.find(reason, "decode_failed:", 1, true) == 1,
    "decode failure carries decode_failed prefix")

-- max_bytes bounds what reaches the parser.
local big = string.rep("x", 4096)
redactor.redact_json(big, 256)
assert_eq(#decode_input, 256, "max_bytes truncates the parse input")
redactor.redact_json(big)
assert_eq(#decode_input, 4096, "no max_bytes keeps the full body")

-- ---------- JSON body: successful decode → walk → encode ----------

-- The sentinel decodes via the stub, so the recursive walk runs for real:
-- values at secret keys are replaced (numbers included), nested objects
-- descend, and benign array elements pass through untouched.
local ok_json = redactor.redact_json(SENTINEL)
assert_eq(ok_json, "{}", "encoded output returned")
local enc = encode_input
assert_eq(enc.session, "s1", "benign top-level key kept")
assert_eq(enc.nested.api_key, "<redacted>", "nested secret key redacted (number)")
assert_eq(enc.nested.tags[1], "x", "array string element kept")
assert_eq(enc.nested.tags[2], true, "array boolean element kept")

-- ---------- direct helper probes ----------

assert_eq(redactor._name_matches_secret("authorization"), "scheme", "exact deny wins over fragment")
assert_eq(redactor._name_matches_secret("x-custom-token"), "redact", "fragment match")
assert_true(redactor._name_matches_secret("user-agent") == nil, "benign name passes")

assert_eq(redactor._auth_scheme("Bearer x"), "Bearer", "auth_scheme bearer")
assert_eq(redactor._auth_scheme(12345), "unknown", "auth_scheme non-string")
assert_eq(redactor._auth_scheme("onlytoken"), "raw", "auth_scheme bare token")

local names = redactor._cookie_names("a=1; b=2")
assert_eq(names[1], "a", "cookie name 1")
assert_eq(names[2], "b", "cookie name 2")
assert_eq(#redactor._cookie_names("nothing-here"), 0, "no names parsed")
assert_eq(#redactor._cookie_names(99), 0, "non-string cookie value")

print("redactor_test: PASS")
