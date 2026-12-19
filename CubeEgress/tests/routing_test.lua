-- Run from CubeEgress with lua tests/routing_test.lua or make test-lua.
package.path = "lua/?.lua;" .. package.path
package.preload["cjson.safe"] = function() return {} end
package.preload["resty.openssl.digest"] = function() return {} end

local policy = require "policy"
local routing = require "routing"
local access = require "access_phase"

local function eq(actual, expected)
    assert(actual == expected, "got " .. tostring(actual) .. ", expected " .. tostring(expected))
end

local function rule(id, match, allow)
    return {id = id, match = match, action = {allow = allow}}
end

local function domain(name, port, scheme)
    return {domain = name, port = port, scheme = scheme}
end

local function ip(cidr, port, proto)
    return {cidr = cidr, port = port, proto = proto}
end

local dst, name = "8.8.8.8", "api.us.example.com"
local grant = ip("8.8.8.0/24", 0, "any")
local p = {
    policy_id = "sandbox", revision = 3, digest = "abc123",
    rules = {}, allow_out_domains = {}, allow_out_ips = {grant},
}
assert(policy.validate_policy(p))
assert(policy.validate_policy({policy_id = "legacy", rules = {rule("r", {}, true)}}))
assert(not policy.validate_policy({policy_id = "missing"}))
assert(not policy.validate_policy({policy_id = "map", rules = {foo = true}}))
assert(not policy.validate_policy({policy_id = "bad", rules = {rule("r", {method = {false}}, true)}}))
for _, invalid in ipairs({
    false, {name = true}, {[2] = domain(name, 80, "http")}, {false},
    {domain("*.bad.*", 80, "http")}, {domain(dst, 443, "https")},
    {domain("bad..name", 80, "http")}, {domain("-bad.test", 80, "http")},
    {domain(name, 0, "http")}, {domain(name, 80)}, {domain(name, 80, "tcp")},
    {domain(name, 443, "https"), domain("other.test", 443, "http")},
}) do
    p.allow_out_domains = invalid
    assert(not policy.validate_policy(p))
end
p.allow_out_domains = {domain(name, 80, "http")}
for _, invalid in ipairs({
    "not a list", {cidr = dst}, {false}, {ip("8.8.8.8/33", 0, "any")},
    {ip("08.8.8.8", 0, "tcp")}, {ip(dst, 443, "udp")}, {ip(dst, 443)},
    {ip(dst, nil, "any")}, {ip(dst, 1.5, "tcp")}, {ip(dst, 65536, "tcp")},
    {ip("0.0.0.0/32", 443, "tcp")}, {ip("0.0.0.0", 0, "any")},
}) do
    p.allow_out_ips = invalid
    assert(not policy.validate_policy(p))
end
p.allow_out_ips = {grant}
p.rules = {rule("wrong-scheme", {port = 80, scheme = "https"}, true)}
assert(not policy.validate_policy(p))

-- A legacy policy with no deny snapshot can only fall back to explicit
-- grants. New snapshots carry the same sandbox CIDRs as CubeVS.
local fallback = {
    policy_id = "fallback", rules = {rule("inspect", {host = "other.example.com"}, true)},
}
eq(routing.decide(fallback, "https", name, dst, 443), "deny")
for _, invalid in ipairs({false, "10.0.0.0/8", {false}, {"10.0.0.0/33"}, {"host.test"}, {dst .. ":443:tcp"}}) do
    fallback.deny_out_ips = invalid
    assert(not policy.validate_policy(fallback))
end
fallback.deny_out_ips = {"10.0.0.0/8", "192.0.2.1"}
assert(policy.validate_policy(fallback))
eq(routing.decide(fallback, "https", name, dst, 443), "ip")
eq(routing.decide(fallback, "http", name, dst, 80), "ip")
eq(routing.decide(fallback, "http", name, "192.0.2.1", 80), "deny")
eq(routing.decide(fallback, "https", name, "10.2.3.4", 443), "deny")
eq(routing.decide(fallback, "https", "other.example.com", "10.2.3.4", 443), "rules")
fallback.rules = {}
eq(routing.decide(fallback, "https", nil, dst, 443), "deny")
fallback.deny_out_ips = {"0.0.0.0/0"}
fallback.allow_out_ips = {ip(dst, 443, "tcp")}
eq(routing.decide(fallback, "https", name, dst, 443), "ip")
eq(routing.decide(fallback, "https", nil, dst, 443), "ip")
eq(routing.decide(fallback, "http", name, dst, 80), "deny")
eq(routing.decide(fallback, "https", name, "8.8.8.9", 443), "deny")

local function select_https(expected)
    assert(policy.validate_policy(p))
    eq(routing.decide(p, "https", name, dst, 443), expected)
end

p.rules = {rule("catch", {path = "/only"}, true)}
p.allow_out_domains = {domain("*", 443, "https")}
select_https("rules")
p.allow_out_domains[2] = domain("*.example.com", 443, "https")
select_https("domain")
p.rules[2] = rule("suffix", {sni = "*.us.example.com"}, false)
select_https("rules")
p.allow_out_domains[3] = domain("*.US.example.com.", 443, "https")
select_https("rules")
p.rules[2].match.sni = "*.example.com"
select_https("domain")
p.allow_out_domains[4] = domain(name, 443, "https")
select_https("domain")
p.rules[3] = rule("exact", {host = name, sni = "*.example.com", method = {"POST"}}, true)
select_https("rules")
eq(routing.decide(p, "https", name, dst, 8443), "rules") -- portless deny
p.rules[2].action.allow = true
eq(routing.decide(p, "https", name, dst, 8443), "ip") -- portless allows narrow

p.rules = {rule("qualified-deny", {host = name .. ":443", scheme = "https"}, false)}
select_https("rules")
eq(routing.decide(p, "https", name, dst, 8443), "rules") -- only match.port narrows a deny
p.rules[1].match.port = 443
eq(routing.decide(p, "https", name, dst, 8443), "ip")
p.rules[1].match.host = name .. ":0443"
assert(not policy.validate_policy(p))

p.rules = {}
p.allow_out_domains = {domain("*.example.com", 443, "https")}
eq(routing.decide(p, "https", "example.com", dst, 443), "ip")
eq(routing.decide(p, "https", "badexample.com", dst, 443), "ip")
eq(routing.decide(p, "http", name, dst, 443), "deny") -- stale HTTP mark, now HTTPS
eq(routing.decide(p, "http", name, dst, 8080), "ip")
eq(routing.decide(p, "http", name, "8.8.9.1", 443), "deny")
eq(routing.decide(p, "http", name, dst, 65536), "deny")
eq(routing.decide(p, "http", name, nil, 80), "deny")

-- A default SNI rule can govern HTTPS, never plaintext HTTP. This also
-- applies to the port-agnostic deny path.
p.allow_out_domains = {domain(name, 80, "http")}
p.rules = {rule("sni-only", {sni = name}, true)}
eq(routing.decide(p, "http", name, dst, 80), "domain")
eq(routing.decide(p, "https", name, dst, 443), "rules")
p.rules[1].action.allow = false
for _, sni in ipairs({name, "*"}) do
    p.rules[1].match.sni = sni
    assert(policy.validate_policy(p))
    eq(routing.decide(p, "http", name, dst, 8080), "ip")
end
p.rules = {rule("replaced", {sni = name, port = 8080, scheme = "https"}, true)}
eq(routing.decide(p, "http", name, dst, 8080), "deny")

-- A missing HTTPS identity needs independent IP authorization and must
-- not skip a potentially applicable inspection rule.
p.rules = {}
p.allow_out_domains = {domain("*", 9443, "https")}
p.allow_out_ips = {}
eq(routing.decide(p, "https", nil, dst, 9443), "deny")
p.allow_out_ips = {ip("8.8.8.8/32", 9443, "tcp")}
eq(routing.decide(p, "https", name, dst, 9443), "domain")
eq(routing.decide(p, "https", nil, dst, 443), "deny")
for _, invalid in ipairs({"", "bad..name", dst, "*", "bad:name", " bad.test"}) do
    eq(routing.decide(p, "https", invalid, dst, 9443), "ip")
end
local match = {port = 9443, scheme = "https"}
p.rules = {rule("inspect", match, true)}
eq(routing.decide(p, "https", nil, dst, 9443), "deny")
eq(routing.decide(p, "http", name, dst, 9443), "deny")
for _, pattern in ipairs({"*", "api.example.com", name}) do
    match.sni = pattern
    assert(policy.validate_policy(p))
    eq(routing.decide(p, "https", nil, dst, 9443), "deny")
end
eq(routing.decide(p, "https", name, dst, 9443), "rules")
match.port = 443
eq(routing.decide(p, "https", nil, dst, 9443), "ip")
match.port = nil
eq(routing.decide(p, "https", nil, dst, 9443), "ip") -- default allow covers only 443
p.rules[1].action.allow = false
eq(routing.decide(p, "https", nil, dst, 9443), "deny") -- portless deny covers 9443 too

-- Names select policy; the original socket or PROXY tuple selects the peer.
local old_ngx, old_get = ngx, policy.get
local cleared, injected, sandbox
policy.get = function(src)
    sandbox = src
    return p
end
local vars = {
    scheme = "http", http_host = name .. ":8081", request_method = "GET", uri = "/",
    remote_addr = "192.168.1.2", server_addr = dst, server_port = "8081",
    proxy_protocol_addr = "192.168.1.3", proxy_protocol_server_addr = "9.9.9.9",
    proxy_protocol_server_port = "8443",
}
_G.ngx = {
    var = vars, log = function() end, exit = function(status) return status end,
    shared = {meta_store = {get = function(_, key)
        if key == "bootstrap_status" then return "ready" end
    end}},
    req = {
        clear_header = function(header) cleared = header end,
        set_header = function(header, value)
            eq(cleared, header)
            injected = value
        end,
    },
}
local function request(status, rule_id)
    assert(policy.validate_policy(p))
    cleared, injected, sandbox = nil, nil, nil
    ngx.ctx = {}
    eq(access.decide(), status)
    local decision = ngx.ctx.cube_decision
    eq(decision.rule_id, rule_id)
    eq(decision.allow, status == nil)
    if status then
        eq(cleared, nil)
        eq(injected, nil)
    end
    return decision
end

local broad = rule("broad", {host = "*.example.com", port = 8081, scheme = "http"}, true)
broad.action.inject = {{header = "X-Test", secret = "value"}}
local exact = rule("exact", {host = name, port = 8081, scheme = "http"}, false)
p.rules, p.allow_out_ips = {broad}, {grant}
p.allow_out_domains = {domain(name, 8081, "http")}
eq(request(nil).dst_ip, dst)
eq(sandbox, vars.remote_addr)
eq(injected, nil)
eq(vars.http_host, name .. ":8081")

local needs_sni = rule("needs-sni", {host = name, sni = "*"}, false)
p.rules = {needs_sni, broad}
request(nil) -- an impossible exact rule cannot promote the wildcard over the domain
eq(injected, nil)
p.allow_out_domains = {}
eq(request(nil, "broad").dst_ip, dst)
eq(injected, "value")
vars.http_host = ""
eq(request(403).reason, "missing_host")
vars.http_host = name .. ":8081"
vars.scheme = "invalid"
eq(request(403).reason, "invalid_scheme")
vars.scheme = "http"
p.rules = {needs_sni}
eq(request(nil).dst_ip, dst)
p.allow_out_domains = {domain(name, 8081, "http")}
p.rules = {broad}

broad.action.allow = false
request(nil) -- exact domain grant beats wildcard deny
p.rules[2] = exact
exact.action.allow = true
request(403, "broad") -- exact tie selects all rules, in original order
broad.action.allow, exact.action.allow = true, false
request(nil, "broad")
eq(injected, "value") -- later deny has no priority
p.rules = {exact}
exact.action.allow = true
exact.match.method = {"POST"}
request(403) -- neither the domain nor IP grant may rescue a method miss
local saved_domains, saved_ips = p.allow_out_domains, p.allow_out_ips
p.allow_out_domains, p.allow_out_ips, p.deny_out_ips = {}, {}, {"10.0.0.0/8"}
request(403) -- default internet access cannot rescue a method miss either
p.allow_out_domains, p.allow_out_ips, p.deny_out_ips = saved_domains, saved_ips, nil
exact.match.method, exact.match.path = nil, "/private/*"
request(403)

exact.match.path, exact.match.host = nil, name .. ":8081"
exact.action.allow = false
request(403, "exact") -- qualified Host outranks an equal domain grant
vars.http_host = name
request(403, "exact") -- omitting the port in the request does not bypass it
vars.http_host = name .. ":8081"

p.rules, p.allow_out_domains = {rule("all", {port = 8081, scheme = "http"}, true)}, {}
vars.http_host = "8.8.8.9"
eq(request(403, "all").reason, "ip_host_dst_mismatch")
vars.http_host = dst
eq(request(nil, "all").dst_ip, dst)
p.rules = {rule("http-ip", {host = dst .. "/32:8081", port = 8081, scheme = "http"}, true)}
eq(request(nil, "http-ip").dst_ip, dst)
p.rules = {}
eq(request(nil).dst_ip, dst)
vars.http_host = name .. ":80"
request(403)

vars.scheme, vars.http_host, vars.ssl_server_name = "https", name .. ":8443", name:upper()
vars.server_addr, vars.remote_addr = "127.0.0.1", "127.0.0.1"
p.rules = {rule("mitm", {host = name, scheme = "https", port = 8443}, true)}
local decision = request(nil, "mitm")
eq(sandbox, vars.proxy_protocol_addr)
eq(decision.dst_ip, vars.proxy_protocol_server_addr)
eq(decision.dst_port, 8443)
p.rules[1].match.host = name:upper() .. ".:8443"
eq(request(nil, "mitm").host, name)
eq(vars.http_host, name .. ":8443")
p.rules[1].action.inject = {{header = "X-Test", secret = "value"}}
vars.http_host = name .. ".:8443"
request(nil, "mitm")
eq(injected, "value")
eq(vars.http_host, name .. ".:8443")
vars.http_host, vars.ssl_server_name = name .. ":8443", name:upper() .. "."
request(nil, "mitm")
eq(injected, "value")
eq(routing.canonical(vars.ssl_server_name), name)
-- Simulate a failed final check after admission. The original header must
-- already be gone, and the audit reason must survive without denying the request.
local same_identity = routing.same_https_identity
routing.same_https_identity = function(host, sni)
    return not cleared and same_identity(host, sni)
end
local dropped = request(nil, "mitm")
routing.same_https_identity = same_identity
eq(cleared, "X-Test")
eq(injected, nil)
eq(dropped.inject_dropped, "g4_host_sni_mismatch")
eq(dropped.security_event, true)
vars.http_host = name .. "..:8443"
eq(request(403).reason, "host_sni_mismatch")
vars.http_host, vars.ssl_server_name = name .. ":8443", name .. ".."
eq(request(403).reason, "host_sni_mismatch")
vars.ssl_server_name = name
vars.proxy_protocol_addr = ""
eq(request(403).reason, "no_remote_addr")
vars.proxy_protocol_addr = "192.168.1.3"
vars.ssl_server_name = nil
eq(request(403).reason, "host_sni_mismatch")
vars.ssl_server_name = name
vars.http_host = "other.test:8443"
eq(request(403).reason, "host_sni_mismatch")
vars.http_host = name .. ":8443"
vars.proxy_protocol_server_addr = nil
request(403)
vars.proxy_protocol_server_addr = dst
p.rules = {}
request(403) -- IP-only after a policy update
p.allow_out_domains = {domain(name, 8443, "https")}
request(403) -- domain-only after a policy update

-- A bare domain grant covers HTTP and HTTPS. Only an applicable rule
-- competes with the grant, before the proxy can see the request path.
p.allow_out_domains = {domain(name, 80, "http"), domain(name, 443, "https")}
p.allow_out_ips = {}
local admin = rule("deny-admin", {host = name, scheme = "http", path = "/admin"}, false)
p.rules = {admin}
local function check_http()
    eq(routing.decide(p, "http", name, dst, 80), "rules")
    vars.scheme, vars.http_host, vars.server_addr, vars.server_port = "http", name, dst, "80"
    vars.uri = "/admin"
    eq(request(403, "deny-admin").reason, "rule_deny")
    vars.uri = "/other"
    eq(request(403).reason, "no_rule_match")
end
check_http()
select_https("domain")
admin.match.scheme = nil
check_http()
select_https("rules")
vars.scheme = "https"
vars.http_host, vars.proxy_protocol_server_port, vars.uri = name, "443", "/admin"
eq(request(403, "deny-admin").reason, "rule_deny")
vars.uri = "/other"
eq(request(403).reason, "no_rule_match")
p.rules[2] = rule("allow-other", {host = name, scheme = "https"}, true)
request(nil, "allow-other")
vars.uri = "/admin"
eq(request(403, "deny-admin").reason, "rule_deny")

_G.ngx, policy.get = old_ngx, old_get
print("routing_test: PASS")
