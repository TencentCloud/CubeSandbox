package.path = "./lua/?.lua;" .. package.path

local fallback_allowed = false
local current_policy = nil
local exit_code = nil
local denied_reason = nil

_G.ngx = {
    var = {},
    shared = {
        meta_store = {
            get = function(_, key)
                if key == "bootstrap_status" then
                    return "skipped"
                end
                return nil
            end,
            add = function()
                return true
            end,
        },
    },
    log = function() end,
    NOTICE = 1,
    WARN = 2,
    ERR = 3,
    ctx = {},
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
package.preload["port_scheme"] = function()
    return {
        matches = function() return true end,
        matches_deny = function() return true end,
    }
end
package.preload["metrics"] = function()
    return {
        inc_policy_denied = function(reason)
            denied_reason = reason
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

local access = require "access_phase"

local policy = {
    rules = {
        { id = "a", match = { sni = "a.vip.com" }, action = { allow = true } },
        { id = "ip", match = { host = "10.99.1.1" }, action = { allow = true } },
    },
}

assert(access._domain_match("*", "10.99.1.1") == true)
assert(access._domain_match("a.vip.com", "a.vip.com") == true)
assert(access._domain_match("*.vip.com", "b.vip.com") == true)
assert(access._domain_match("a.vip.com", "b.vip.com") == false)
assert(access._domain_match("*.vip.com", "vip.com") == false)
assert(access._domain_match("10.99.1.1/32", "10.99.1.1") == true)
assert(access._domain_match("10.99.1.1", "10.99.1.1/32") == true)
assert(access._identity_is_l7_target({
    rules = { { id = "a", match = { sni = "a.vip.com" }, action = { allow = true } } },
}, {
    sni = "a.vip.com", host = "a.vip.com", dst_ip = "10.99.1.1",
}) == true)
assert(access._identity_is_l7_target(policy, {
    sni = "a.vip.com", host = "a.vip.com", dst_ip = "10.99.1.1",
}) == true)
assert(access._identity_is_l7_target(policy, {
    sni = "b.vip.com", host = "b.vip.com", dst_ip = "10.99.1.1",
}) == true) -- dst IP matches the static IP L7 rule
assert(access._identity_is_l7_target({
    rules = { { id = "a", match = { sni = "a.vip.com" }, action = { allow = true } } },
}, {
    sni = "b.vip.com", host = "b.vip.com", dst_ip = "10.99.1.1",
}) == false)
assert(access._identity_is_l7_target({
    rules = { { id = "star", match = { host = "*" }, action = { allow = true } } },
}, {
    sni = "10.99.1.1", host = "10.99.1.1", dst_ip = "10.99.1.1",
}) == true)
assert(access._identity_is_l7_target({
    rules = { { id = "a", match = { sni = "a.vip.com" }, action = { allow = true } } },
}, {
    sni = "10.99.1.1", host = "10.99.1.1", dst_ip = "10.99.1.1",
}) == false)
assert(access._identity_is_l7_target({
    rules = { { id = "h", match = { host = "b.vip.com" }, action = { allow = true } } },
}, {
    host = "b.vip.com", dst_ip = "10.99.1.1",
}) == true)
assert(access._identity_is_l7_target({
    rules = { { id = "omit", match = { path = "/headers" }, action = { allow = true } } },
}, {
    sni = "b.vip.com", host = "b.vip.com", dst_ip = "10.99.1.1",
}) == false)

local function reset_request(opts)
    exit_code = nil
    denied_reason = nil
    ngx.ctx = {}
    ngx.var = {
        remote_addr = opts.sandbox_ip or "192.168.1.8",
        remote_port = opts.sandbox_port or "54321",
        ssl_server_name = opts.sni,
        http_host = opts.host,
        request_method = opts.method or "GET",
        uri = opts.path or "/",
        server_addr = opts.dst_ip or "10.99.1.1",
        server_port = opts.dst_port or "443",
        scheme = opts.scheme or "https",
    }
end

local shared_ip_policy = {
    policy_id = "shared",
    rules = {
        { id = "a", match = { sni = "a.vip.com", host = "a.vip.com" }, action = { allow = true } },
    },
}

-- Named L7 target still follows the L7 rule, even when L3 fallback would allow.
current_policy = shared_ip_policy
fallback_allowed = true
reset_request({ sni = "a.vip.com", host = "a.vip.com" })
access.decide()
assert(exit_code == nil)
assert(ngx.ctx.cube_decision.allow == true)
assert(ngx.ctx.cube_decision.rule_id == "a")
assert(ngx.ctx.cube_decision.reason ~= "l3_fallback")

-- Unnamed identity on the shared IP uses the ingress L3 verdict.
reset_request({ sni = "b.vip.com", host = "b.vip.com" })
access.decide()
assert(exit_code == nil)
assert(ngx.ctx.cube_decision.allow == true)
assert(ngx.ctx.cube_decision.reason == "l3_fallback")

-- Direct IP access is not an L7 target unless a rule names that IP.
reset_request({ sni = "10.99.1.1", host = "10.99.1.1" })
access.decide()
assert(exit_code == nil)
assert(ngx.ctx.cube_decision.allow == true)
assert(ngx.ctx.cube_decision.reason == "l3_fallback")

-- Fallback closed: unnamed identity is denied.
fallback_allowed = false
reset_request({ sni = "b.vip.com", host = "b.vip.com" })
access.decide()
assert(exit_code == 403)
assert(ngx.ctx.cube_decision.allow == false)
assert(denied_reason == "no_rule_match")

-- Named L7 target with no matching rule stays on the L7 deny path.
fallback_allowed = true
current_policy = {
    policy_id = "shared",
    rules = {
        {
            id = "a-headers",
            match = { sni = "a.vip.com", host = "a.vip.com", path = "/headers" },
            action = { allow = true },
        },
    },
}
reset_request({ sni = "a.vip.com", host = "a.vip.com", path = "/get" })
access.decide()
assert(exit_code == 403)
assert(ngx.ctx.cube_decision.allow == false)
assert(denied_reason == "no_rule_match")
assert(ngx.ctx.cube_decision.reason ~= "l3_fallback")

-- Trailing-dot Host/SNI still names the L7 target: deny, path, wildcard.
fallback_allowed = true
current_policy = {
    policy_id = "shared",
    rules = {
        { id = "deny-a", match = { sni = "a.vip.com", host = "a.vip.com" }, action = { allow = false } },
    },
}
reset_request({ sni = "a.vip.com.", host = "a.vip.com." })
access.decide()
assert(exit_code == 403)
assert(ngx.ctx.cube_decision.allow == false)
assert(denied_reason == "rule_deny")
assert(ngx.ctx.cube_decision.reason ~= "l3_fallback")

current_policy = {
    policy_id = "shared",
    rules = {
        {
            id = "a-headers",
            match = { sni = "a.vip.com", host = "a.vip.com", path = "/headers" },
            action = { allow = true },
        },
    },
}
reset_request({ sni = "a.vip.com.", host = "a.vip.com.", path = "/headers" })
access.decide()
assert(exit_code == nil)
assert(ngx.ctx.cube_decision.allow == true)
assert(ngx.ctx.cube_decision.rule_id == "a-headers")
assert(ngx.ctx.cube_decision.reason ~= "l3_fallback")

reset_request({ sni = "a.vip.com.", host = "a.vip.com.", path = "/get" })
access.decide()
assert(exit_code == 403)
assert(ngx.ctx.cube_decision.allow == false)
assert(denied_reason == "no_rule_match")
assert(ngx.ctx.cube_decision.reason ~= "l3_fallback")

current_policy = {
    policy_id = "shared",
    rules = {
        { id = "wild", match = { sni = "*.vip.com", host = "*.vip.com" }, action = { allow = true } },
    },
}
reset_request({ sni = "b.vip.com.", host = "b.vip.com." })
access.decide()
assert(exit_code == nil)
assert(ngx.ctx.cube_decision.allow == true)
assert(ngx.ctx.cube_decision.rule_id == "wild")
assert(ngx.ctx.cube_decision.reason ~= "l3_fallback")

reset_request({ sni = "vip.com.", host = "vip.com." })
access.decide()
assert(exit_code == nil)
assert(ngx.ctx.cube_decision.allow == true)
assert(ngx.ctx.cube_decision.reason == "l3_fallback")

current_policy = {
    policy_id = "shared",
    rules = {
        { id = "deny-wild", match = { sni = "*.vip.com", host = "*.vip.com" }, action = { allow = false } },
    },
}
reset_request({ sni = "b.vip.com.", host = "b.vip.com." })
access.decide()
assert(exit_code == 403)
assert(ngx.ctx.cube_decision.allow == false)
assert(denied_reason == "rule_deny")
assert(ngx.ctx.cube_decision.reason ~= "l3_fallback")

-- A rule that omits both host and sni is not an L7 target. Unmatched
-- identities follow the ingress L3 verdict.
fallback_allowed = true
current_policy = {
    policy_id = "shared",
    rules = {
        { id = "omit", match = { path = "/headers" }, action = { allow = true } },
    },
}
reset_request({ sni = "b.vip.com", host = "b.vip.com", path = "/get" })
access.decide()
assert(exit_code == nil)
assert(ngx.ctx.cube_decision.allow == true)
assert(ngx.ctx.cube_decision.reason == "l3_fallback")

-- A deny rule that names the identity stays on the L7 path even when
-- path/method do not match. L3 allow must not grant that request.
fallback_allowed = true
current_policy = {
    policy_id = "shared",
    rules = {
        {
            id = "deny-a-headers",
            match = { sni = "a.vip.com", host = "a.vip.com", path = "/headers" },
            action = { allow = false },
        },
    },
}
reset_request({ sni = "a.vip.com", host = "a.vip.com", path = "/get" })
access.decide()
assert(exit_code == 403)
assert(ngx.ctx.cube_decision.allow == false)
assert(denied_reason == "no_rule_match")
assert(ngx.ctx.cube_decision.reason ~= "l3_fallback")

-- A /32 deny names the same L7 identity as the bare destination IP.
-- Default-allow plus L3 fallback must not skip that deny.
fallback_allowed = true
current_policy = {
    policy_id = "shared",
    rules = {
        { id = "deny-ip32", match = { host = "10.99.1.1/32" }, action = { allow = false } },
    },
}
reset_request({ sni = "10.99.1.1", host = "10.99.1.1" })
access.decide()
assert(exit_code == 403)
assert(ngx.ctx.cube_decision.allow == false)
assert(denied_reason == "rule_deny")
assert(ngx.ctx.cube_decision.reason ~= "l3_fallback")

print("cube-egress l3_fallback_test.lua PASS")
