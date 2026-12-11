package.path = "lua/?.lua;" .. package.path

local rule
package.loaded.policy = {get = function() return {policy_id = "fixture", rules = {rule}} end}
package.loaded.audit = {write_security_event = function() end}

local function request(match, scheme, opts)
    opts = opts or {}
    local headers = {Authorization = "client-value"}
    rule = {id = "fixture", match = match, action = {allow = opts.allow ~= false}}
    if opts.inject ~= false then
        rule.action.inject = {{header = "Authorization", secret = "fixture-value"}}
    end
    ngx = {
        var = {server_addr = "192.0.2.1", remote_addr = "192.0.2.2",
               scheme = scheme, server_port = scheme == "https" and "443" or "80",
               ssl_server_name = scheme == "https" and (opts.sni or "api.example.test") or nil,
               http_host = "api.example.test", request_method = "GET", uri = "/"},
        req = {clear_header = function(k) headers[k] = nil end,
               set_header = function(k, v) headers[k] = v end},
        ctx = {}, shared = {meta_store = {get = function() return "ready" end}},
        log = function() end, exit = function(status) return status end,
    }
    require("access_phase").decide()
    return headers.Authorization, ngx.ctx.cube_decision
end

local function expect(match, scheme, opts, value, reason)
    local actual, decision = request(match, scheme, opts)
    assert(decision.allow == (not opts or opts.allow ~= false))
    assert(actual == value, "unexpected Authorization header")
    assert(decision.inject_dropped == reason, "unexpected injection decision")
    assert(decision.security_event == (reason ~= nil), "unexpected audit flag")
end

local mode = os.getenv("CUBE_EGRESS_INJECTION_MODE")
if mode == nil or mode == "legacy" then
    expect({host = "*"}, "http", nil, "fixture-value")
    expect({sni = "*.example.test"}, "https", nil, "fixture-value")
elseif mode == "exact-https" then
    expect({host = "API.example.test"}, "https", nil, "fixture-value")
    expect({host = "*", sni = "api.example.test"}, "https", nil, "fixture-value")
    expect({host = "api.example.test", sni = "*"}, "https", nil, "fixture-value")
    expect({host = "api.example.test"}, "http", nil, nil, "injection_requires_https")
    expect({host = "api.example.test"}, "https", {sni = "other.example.test"}, nil, "g4_host_sni_mismatch")
    for _, match in ipairs({{}, {host = "*"}, {sni = "*."}, {sni = "*.example.test"}, {host = "*.example.test"}}) do
        expect(match, "https", nil, nil, "injection_requires_exact_host")
    end
else
    expect({host = "api.example.test"}, "https", nil, nil, "invalid_injection_mode")
end
expect({host = "*"}, "https", {inject = false}, "client-value")
expect({host = "*"}, "https", {allow = false, inject = false}, "client-value")
print("injection_mode_test: PASS (" .. (mode or "default") .. ")")
