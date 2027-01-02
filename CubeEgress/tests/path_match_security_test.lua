package.path = "./lua/?.lua;" .. package.path

local current_policy = nil
local fallback_allowed = false
local exit_code = nil
local audit_events = {}
local set_headers = {}
local cleared_headers = {}
local metric_data = {}

local FakeDict = {}
FakeDict.__index = FakeDict
function FakeDict:new(data)
    return setmetatable({ data = data or {} }, self)
end
function FakeDict:get(k)
    return self.data[k]
end
function FakeDict:set(k, v)
    self.data[k] = v
    return true
end
function FakeDict:add()
    return true
end
function FakeDict:incr(k, v, init)
    self.data[k] = (self.data[k] or init or 0) + v
    return self.data[k]
end
function FakeDict:get_keys()
    local keys = {}
    for k in pairs(self.data) do
        keys[#keys + 1] = k
    end
    return keys
end

_G.ngx = {
    var = {},
    shared = {
        meta_store = FakeDict:new({ bootstrap_status = "ready" }),
        egress_metrics = FakeDict:new(metric_data),
    },
    log = function() end,
    NOTICE = 1,
    WARN = 2,
    ERR = 3,
    ctx = {},
    req = {
        clear_header = function(h)
            cleared_headers[h] = true
        end,
        set_header = function(h, v)
            set_headers[h] = v
        end,
    },
    exit = function(code)
        exit_code = code
    end,
}

package.preload["policy"] = function()
    return {
        get = function()
            return current_policy
        end,
    }
end
package.preload["bpf_session"] = function()
    return {
        l3_fallback_allowed = function()
            return fallback_allowed
        end,
    }
end
package.preload["audit"] = function()
    return {
        write_security_event = function(reason, decision)
            audit_events[#audit_events + 1] = {
                reason = reason,
                decision_reason = decision.reason,
                allow = decision.allow,
                security_event = decision.security_event,
            }
        end,
    }
end

local metrics = require "metrics"
local access = require "access_phase"

local function reset_request(opts)
    exit_code = nil
    audit_events = {}
    set_headers = {}
    cleared_headers = {}
    ngx.ctx = {}
    ngx.var = {
        remote_addr = opts.sandbox_ip or "10.0.0.10",
        remote_port = opts.sandbox_port or "54321",
        ssl_server_name = opts.sni,
        http_host = opts.host or "api.example.com",
        request_method = opts.method or "GET",
        uri = opts.uri,
        request_uri = opts.request_uri,
        server_addr = opts.dst_ip or "198.51.100.10",
        server_port = opts.dst_port or "443",
        scheme = opts.scheme or "https",
    }
end

local function assert_allowed(label, opts, expected_rule, expected_auth)
    reset_request(opts)
    access.decide()
    local d = ngx.ctx.cube_decision
    assert(exit_code == nil, label .. ": expected allow, got exit " .. tostring(exit_code))
    assert(d and d.allow == true, label .. ": expected decision.allow=true")
    if expected_rule then
        assert(d.rule_id == expected_rule,
            label .. ": expected rule " .. expected_rule .. ", got " .. tostring(d.rule_id))
    end
    assert(set_headers["Authorization"] == expected_auth,
        label .. ": expected Authorization=" .. tostring(expected_auth)
        .. ", got " .. tostring(set_headers["Authorization"]))
end

local function assert_denied(label, opts, expected_reason, expect_security_event)
    reset_request(opts)
    access.decide()
    local d = ngx.ctx.cube_decision
    assert(exit_code == 403, label .. ": expected 403, got " .. tostring(exit_code))
    assert(d and d.allow == false, label .. ": expected decision.allow=false")
    assert(d.reason == expected_reason,
        label .. ": expected reason " .. expected_reason .. ", got " .. tostring(d.reason))
    assert(set_headers["Authorization"] == nil,
        label .. ": secret header must not be injected on deny")
    assert(cleared_headers["Authorization"] == nil,
        label .. ": deny path should exit before inject handling")
    if expect_security_event then
        assert(d.security_event == true, label .. ": expected security_event=true")
        assert(#audit_events == 1 and audit_events[1].reason == expected_reason,
            label .. ": expected dedicated security_event audit line")
    end
end

-- Policy 1: scoped credential injection allow + explicit path deny.
current_policy = {
    policy_id = "pol-scoped-inject",
    rules = {
        {
            id = "allow-v1-public-https-inject",
            match = { scheme = "https", sni = "api.example.com", host = "api.example.com", port = 443, path = "/v1/public/*" },
            action = {
                allow = true,
                inject = { { header = "Authorization", secret = "TEST_SECRET_1", format = "Bearer ${SECRET}" } },
            },
        },
        {
            id = "allow-v1-public-http-inject",
            match = { scheme = "http", host = "api.example.com", port = 80, path = "/v1/public/*" },
            action = {
                allow = true,
                inject = { { header = "Authorization", secret = "TEST_SECRET_1", format = "Bearer ${SECRET}" } },
            },
        },
        {
            id = "deny-v1-admin-https",
            match = { scheme = "https", sni = "api.example.com", host = "api.example.com", port = 443, path = "/v1/admin/*" },
            action = { allow = false },
        },
    },
}
fallback_allowed = false

assert_allowed("legit https", {
    sni = "api.example.com", uri = "/v1/public/status", request_uri = "/v1/public/status",
}, "allow-v1-public-https-inject", "Bearer TEST_SECRET_1")

assert_allowed("legit query with semicolon", {
    sni = "api.example.com", uri = "/v1/public/status", request_uri = "/v1/public/status?a=1;b=2",
}, "allow-v1-public-https-inject", "Bearer TEST_SECRET_1")

assert_allowed("legit query with encoded delimiters", {
    sni = "api.example.com", uri = "/v1/public/status", request_uri = "/v1/public/status?x=%3b&y=%5C&z=\\&w=%23",
}, "allow-v1-public-https-inject", "Bearer TEST_SECRET_1")

assert_allowed("legit query with fragment", {
    sni = "api.example.com", uri = "/v1/public/status", request_uri = "/v1/public/status?a=1#frag",
}, "allow-v1-public-https-inject", "Bearer TEST_SECRET_1")

assert_denied("fragment truncation with semicolon", {
    sni = "api.example.com", uri = "/v1/public/status", request_uri = "/v1/public/status#sec;1",
}, "ambiguous_path", true)

assert_denied("fragment truncation before query", {
    sni = "api.example.com", uri = "/v1/public/status", request_uri = "/v1/public/status#sec;1?a=1",
}, "ambiguous_path", true)

assert_denied("fragment truncation traversal without semicolon", {
    sni = "api.example.com", uri = "/v1/public/status", request_uri = "/v1/public/status#/../../admin",
}, "ambiguous_path", true)

assert_denied("fragment truncation traversal with ..;", {
    sni = "api.example.com", uri = "/v1/public/status", request_uri = "/v1/public/status#x/..;/../../admin",
}, "ambiguous_path", true)

assert_denied("encoded %23 in path (nginx decodes to # in uri)", {
    sni = "api.example.com", uri = "/v1/public/status#x", request_uri = "/v1/public/status%23x",
}, "ambiguous_path", true)

assert_denied("request_uri %23 only", {
    sni = "api.example.com", uri = "/v1/public/status", request_uri = "/v1/public/status%23x",
}, "ambiguous_path", true)

assert_denied("uri-only literal # (request_uri nil)", {
    sni = "api.example.com", uri = "/v1/public/status#x", request_uri = nil,
}, "ambiguous_path", true)

assert_denied("double-encoded %2523 decoded to %23 in uri", {
    sni = "api.example.com", uri = "/v1/public/status%23x", request_uri = "/v1/public/status%2523x",
}, "ambiguous_path", true)

assert_denied("https ..; inject bypass", {
    sni = "api.example.com", uri = "/v1/public/..;/admin/secret", request_uri = "/v1/public/..;/admin/secret",
}, "ambiguous_path", true)

assert_denied("https ..;param inject bypass", {
    sni = "api.example.com", uri = "/v1/public/..;foo=bar/admin/secret", request_uri = "/v1/public/..;foo=bar/admin/secret",
}, "ambiguous_path", true)

assert_denied("https encoded dotdot semicolon", {
    sni = "api.example.com", uri = "/v1/public/..;/admin/secret", request_uri = "/v1/public/%2e%2e;/admin/secret",
}, "ambiguous_path", true)

assert_denied("http ..; inject bypass", {
    scheme = "http", dst_port = "80", uri = "/v1/public/..;/admin/secret", request_uri = "/v1/public/..;/admin/secret",
}, "ambiguous_path", true)

assert_denied("request_uri lowercase %3b only", {
    sni = "api.example.com", uri = "/v1/public/status", request_uri = "/v1/public/..%3b/admin/secret",
}, "ambiguous_path", true)

assert_denied("request_uri uppercase %3B only", {
    sni = "api.example.com", uri = "/v1/public/status", request_uri = "/v1/public/..%3B/admin/secret",
}, "ambiguous_path", true)

assert_denied("https encoded backslash", {
    sni = "api.example.com", uri = "/v1/public/..\\admin/secret", request_uri = "/v1/public/..%5cadmin/secret",
}, "ambiguous_path", true)

assert_denied("request_uri uppercase %5C only", {
    sni = "api.example.com", uri = "/v1/public/status", request_uri = "/v1/public/..%5Cadmin/secret",
}, "ambiguous_path", true)

assert_denied("uri-only literal semicolon (request_uri nil)", {
    sni = "api.example.com", uri = "/v1/public/..;/admin/secret", request_uri = nil,
}, "ambiguous_path", true)

assert_denied("uri-only literal backslash (request_uri nil)", {
    sni = "api.example.com", uri = "/v1/public/..\\admin/secret", request_uri = nil,
}, "ambiguous_path", true)

assert_denied("semicolon before and after query", {
    sni = "api.example.com", uri = "/v1/public/..;/admin", request_uri = "/v1/public/..;/admin?a=1;b=2",
}, "ambiguous_path", true)

assert_denied("encoded %3f does not hide semicolon", {
    sni = "api.example.com", uri = "/v1/public/status", request_uri = "/v1/public/status%3f;a=1",
}, "ambiguous_path", true)

assert_denied("absolute-form request_uri semicolon", {
    scheme = "http", dst_port = "80", uri = "/v1/public/status", request_uri = "http://api.example.com/v1/public/..;/admin",
}, "ambiguous_path", true)

assert_denied("normalized dotdot control", {
    sni = "api.example.com", uri = "/v1/admin/secret", request_uri = "/v1/public/../admin/secret",
}, "rule_deny", false)

-- Policy 2: path deny rules ordered before host-wide allow rule.
current_policy = {
    policy_id = "pol-deny-before-allow",
    rules = {
        {
            id = "deny-admin-prefix",
            match = { scheme = "https", sni = "api.example.com", host = "api.example.com", port = 443, path = "/admin/*" },
            action = { allow = false },
        },
        {
            id = "deny-secret-exact",
            match = { scheme = "https", sni = "api.example.com", host = "api.example.com", port = 443, path = "/secret/key" },
            action = { allow = false },
        },
        {
            id = "allow-api-https",
            match = { scheme = "https", sni = "api.example.com", host = "api.example.com", port = 443 },
            action = { allow = true },
        },
    },
}

assert_allowed("deny-before-allow legit path", {
    sni = "api.example.com", uri = "/public/ok", request_uri = "/public/ok",
}, "allow-api-https", nil)

assert_allowed("deny-before-allow legit query semicolon", {
    sni = "api.example.com", uri = "/public/ok", request_uri = "/public/ok?a=1;b=2",
}, "allow-api-https", nil)

assert_denied("prefix deny semicolon bypass", {
    sni = "api.example.com", uri = "/admin;v=1/secret", request_uri = "/admin;v=1/secret",
}, "ambiguous_path", true)

assert_denied("prefix deny %3b bypass", {
    sni = "api.example.com", uri = "/admin;v=1/secret", request_uri = "/admin%3bv=1/secret",
}, "ambiguous_path", true)

assert_denied("prefix deny %3B bypass", {
    sni = "api.example.com", uri = "/admin/secret", request_uri = "/admin%3Bv=1/secret",
}, "ambiguous_path", true)

assert_denied("exact deny semicolon bypass", {
    sni = "api.example.com", uri = "/secret/key;x=1", request_uri = "/secret/key;x=1",
}, "ambiguous_path", true)

assert_denied("exact deny %23 bypass", {
    sni = "api.example.com", uri = "/secret/key#x", request_uri = "/secret/key%23x",
}, "ambiguous_path", true)

assert_denied("prefix deny control", {
    sni = "api.example.com", uri = "/admin/secret", request_uri = "/admin/secret",
}, "rule_deny", false)

assert_denied("exact deny control", {
    sni = "api.example.com", uri = "/secret/key", request_uri = "/secret/key",
}, "rule_deny", false)

-- Policy 3: no match.path rules anywhere -> ambiguous delimiters remain allowed.
current_policy = {
    policy_id = "pol-no-path-rules",
    rules = {
        {
            id = "allow-all-https",
            match = { scheme = "https", sni = "api.example.com", host = "api.example.com", port = 443 },
            action = { allow = true },
        },
    },
}

assert_allowed("no-path-rules literal semicolon", {
    sni = "api.example.com", uri = "/v1/item;v=1", request_uri = "/v1/item;v=1",
}, "allow-all-https", nil)

assert_allowed("no-path-rules %3b", {
    sni = "api.example.com", uri = "/v1/item;v=1", request_uri = "/v1/item%3bv=1",
}, "allow-all-https", nil)

assert_allowed("no-path-rules %5c", {
    sni = "api.example.com", uri = "/v1/item\\x", request_uri = "/v1/item%5cx",
}, "allow-all-https", nil)

assert_allowed("no-path-rules literal backslash", {
    sni = "api.example.com", uri = "/v1/item\\x", request_uri = "/v1/item\\x",
}, "allow-all-https", nil)

assert_allowed("no-path-rules %23", {
    sni = "api.example.com", uri = "/v1/item#x", request_uri = "/v1/item%23x",
}, "allow-all-https", nil)

-- Policy 4: deny-only path rule with L3 fallback enabled must still reject.
current_policy = {
    policy_id = "pol-path-deny-l3",
    rules = {
        {
            id = "deny-secret",
            match = { path = "/secret/*" },
            action = { allow = false },
        },
    },
}
fallback_allowed = true

assert_denied("deny-only path rule blocks semicolon before l3_fallback", {
    sni = "other.example.com", host = "other.example.com", uri = "/secret;x=1/a", request_uri = "/secret;x=1/a",
}, "ambiguous_path", true)

-- Metrics integration check: ambiguous_path renders cleanly in Prometheus output.
local prom = metrics.render_prometheus()
assert(prom:find('cube_egress_policy_denied_total{reason="ambiguous_path"}', 1, true), prom)

-- Empty string, ngx.null, and non-string match.path values do not activate ambiguous-path rejection.
local saved_null = ngx.null
ngx.null = {}
current_policy = {
    policy_id = "pol-empty-path",
    rules = {
        { id = "allow-empty", match = { sni = "api.example.com", host = "api.example.com", path = "" }, action = { allow = true } },
        { id = "allow-null", match = { sni = "api.example.com", host = "api.example.com", path = ngx.null }, action = { allow = true } },
        { id = "allow-list", match = { sni = "api.example.com", host = "api.example.com", path = { "/v1/public/*" } }, action = { allow = true } },
    },
}
local prev_fb = fallback_allowed
fallback_allowed = true
reset_request({ sni = "other.example.com", host = "other.example.com", uri = "/a;b", request_uri = "/a;b" })
access.decide()
local d_empty = ngx.ctx.cube_decision
assert(exit_code == nil and d_empty and d_empty.allow == true and d_empty.reason == "l3_fallback",
    "empty/ngx.null/non-string path must not trigger ambiguous_path, got " .. tostring(d_empty and d_empty.reason))
fallback_allowed = prev_fb
ngx.null = saved_null

print("cube-egress path_match_security_test.lua PASS")
