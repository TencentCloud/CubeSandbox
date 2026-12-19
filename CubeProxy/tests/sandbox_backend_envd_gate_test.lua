package.path = "./lua/?.lua;" .. package.path

-- The envd exemption inside the traffic-token gate.
--
-- Private routes gate every port behind the per-sandbox traffic token. envd
-- (port 49983) is exempt only when the route records an envd access token —
-- the flag that certifies envd enforces its own X-Access-Token credential,
-- which is what official E2B SDKs authenticate envd requests with. Legacy
-- private routes (no flag) and the flag's absence on any other port keep the
-- traffic gate in force, so the exemption can never become an open envd.

local now = 0
local items = {}
local cache = {}

function cache:get(key)
    local it = items[key]
    if it and now < it.expires then
        return it.value
    end
    return nil
end

function cache:get_stale(key)
    local it = items[key]
    if not it then
        return nil
    end
    return it.value, 0, now >= it.expires
end

function cache:set(key, value, ttl)
    items[key] = { value = value, expires = now + ttl }
    return true
end

function cache:add(key, value, ttl)
    if cache:get(key) ~= nil then
        return false, "exists"
    end
    return cache:set(key, value, ttl)
end

function cache:delete(key)
    items[key] = nil
    return true
end

local response_status
local response_body

ngx = {
    ERR = "ERR",
    WARN = "WARN",
    var = {
        timeout_min = "55",
        timeout_max = "65",
        cube_proxy_host_ip = "10.0.0.1",
        server_addr = "10.0.0.1",
        http_x_cube_request_id = "test-request",
    },
    shared = { local_cache = cache },
    header = {},
    log = function() end,
    say = function(body)
        response_body = body
    end,
    exit = function(status)
        response_status = status
        error({ status = status }, 0)
    end,
}

local routes = {
    -- Private sandbox whose envd enforces its own token (new-style route).
    envd_private = {
        "HostID", "node-local", "HostIP", "10.0.0.1",
        "SandboxIP", "192.168.0.10", "AllowPublicTraffic", "false",
        "TrafficAccessToken", "traffic-tok", "EnvdAccessToken", "envd-tok",
        "8080", "30001",
    },
    -- Legacy private sandbox written before envd token provisioning existed.
    legacy_private = {
        "HostID", "node-local", "HostIP", "10.0.0.1",
        "SandboxIP", "192.168.0.11", "AllowPublicTraffic", "false",
        "TrafficAccessToken", "traffic-tok",
        "8080", "30002",
    },
    -- Private route with the envd flag but a missing traffic token: the
    -- server-side inconsistency must still fail closed on non-envd ports.
    inconsistent = {
        "HostID", "node-local", "HostIP", "10.0.0.1",
        "SandboxIP", "192.168.0.12", "AllowPublicTraffic", "false",
        "EnvdAccessToken", "envd-tok",
        "8080", "30003",
    },
}

package.loaded["redis_iresty"] = {
    new = function()
        return {
            hget = function(_, _, field)
                return ({ ["node-local"] = "10.0.0.1" })[field], nil
            end,
            hgetall = function(_, key)
                if key:match("^bypass_host_proxy:") then
                    return {}, nil
                end
                return routes[key:match("([^:]+)$")] or {}, nil
            end,
        }
    end,
}

local backend = require "sandbox_backend"

local function resolve(sandbox_id, container_port)
    response_status, response_body = nil, nil
    local ok, host, port = pcall(backend.resolve_backend, sandbox_id, container_port)
    if not ok then
        return nil, nil, response_status
    end
    return host, port, nil
end

local function expect_blocked(sandbox_id, container_port, message)
    local host, port, status = resolve(sandbox_id, container_port)
    assert(host == nil and status == 403,
        message .. ": must answer 403, got host=" .. tostring(host) .. " status=" .. tostring(status))
    assert(response_body == '{"error":"forbidden"}',
        message .. ": unexpected body: " .. tostring(response_body))
end

-- The caller IP matches the node IP, so every dial takes the same-host path:
-- SandboxIP + container port directly (no host-port mapping involved).
local function expect_dial(sandbox_id, container_port, message)
    local host, port = resolve(sandbox_id, container_port)
    assert(host ~= nil and port == container_port,
        message .. ": same-host dial, got host=" .. tostring(host) .. " port=" .. tostring(port))
end

-- 1. New-style private route: envd port is exempt from the traffic token,
-- because the route certifies envd enforces its own credential.
expect_dial("envd_private", "49983", "envd exempt on private route")
expect_blocked("envd_private", "8080", "app port still gated")
ngx.var.http_e2b_traffic_access_token = "traffic-tok"
expect_dial("envd_private", "8080", "app port serves with traffic token")

-- 2. Same-host callers dial SandboxIP + container port directly; the
-- exemption must also hold on that path.
local host, port = resolve("envd_private", "49983")
assert(host == "192.168.0.10" and port == "49983",
    "same-host envd dial, got " .. tostring(host) .. ":" .. tostring(port))

-- 3. Cache-hit path enforces the same rule (entry filled by resolve 1).
ngx.var.http_e2b_traffic_access_token = nil
expect_dial("envd_private", "49983", "cache hit keeps envd exempt")
expect_blocked("envd_private", "8080", "cache hit keeps app port gated")

-- 4. Legacy private route without the envd flag: fail closed — envd's
-- protection is unavailable, so the traffic token stays required.
expect_blocked("legacy_private", "49983", "legacy envd port fail closed")
ngx.var.http_e2b_traffic_access_token = "traffic-tok"
expect_dial("legacy_private", "49983", "legacy envd port with traffic token")
expect_dial("legacy_private", "8080", "legacy app port with traffic token")
ngx.var.http_e2b_traffic_access_token = nil
expect_blocked("legacy_private", "8080", "legacy app port still gated")

-- 5. Missing traffic token with the envd flag present: the envd port is
-- exempt, but every other port answers the inconsistency with 403.
expect_blocked("inconsistent", "8080", "restricted without token answers 403")

-- 6. A wrong traffic token never passes on any port.
ngx.var.http_e2b_traffic_access_token = "wrong"
expect_blocked("envd_private", "8080", "wrong token rejected on app port")
expect_blocked("legacy_private", "49983", "wrong token rejected on legacy envd port")

-- 7. Paused private sandbox wake path: the route keeps access fields but its
-- dial fields are stripped, so resolution enters wake_or_not_found. The wake
-- request must carry the target port and Master applies the same credential
-- split as the gate: envd (49983) validates X-Access-Token against the route's
-- EnvdAccessToken; every other port validates the traffic token.
ngx.HTTP_POST = 8
ngx.log = function() end
local wake_calls = 0
local last_wake_port = nil
local wake_routes = {}

ngx.location = { capture = function(path, opts)
    assert(path == "/_master_wake" and opts.method == ngx.HTTP_POST,
        "unexpected wake subrequest")
    local sid = opts.body:match('"sandbox_id":"([%x]+)"')
    local port = opts.body:match('"container_port":"(%d*)"')
    assert(sid ~= nil and port ~= nil,
        "wake body must carry sandbox_id and container_port: " .. tostring(opts.body))
    wake_calls = wake_calls + 1
    last_wake_port = port
    local info = wake_routes[sid]
    if not info then
        return { status = 502 }
    end
    local allowed
    if info.public then
        allowed = true
    elseif port == "49983" and info.envd_token then
        allowed = ngx.var.http_x_access_token == info.envd_token
    else
        local provided = ngx.var.http_e2b_traffic_access_token or ngx.var.http_cube_traffic_access_token
        allowed = provided ~= nil and provided == info.traffic_token
    end
    if not allowed then
        return { status = 403 }
    end
    if info.resumed then
        routes[sid] = info.resumed
    end
    return { status = 200 }
end }

local sid = string.rep("b", 32)
local paused_private = {
    "HostID", "node-local", "HostIP", "10.0.0.1",
    "AllowPublicTraffic", "false",
    "TrafficAccessToken", "traffic-tok", "EnvdAccessToken", "envd-tok",
}
local resumed_private = {
    "HostID", "node-local", "HostIP", "10.0.0.1",
    "SandboxIP", "192.168.0.20", "AllowPublicTraffic", "false",
    "TrafficAccessToken", "traffic-tok", "EnvdAccessToken", "envd-tok",
    "8080", "30020",
}
routes[sid] = paused_private
wake_routes[sid] = {
    envd_token = "envd-tok", traffic_token = "traffic-tok",
    resumed = resumed_private, public = false,
}

-- Correct envd credential on envd port wakes and forwards.
ngx.var.http_x_access_token = "envd-tok"
ngx.var.http_e2b_traffic_access_token = nil
local host, port = resolve(sid, "49983")
assert(host == "192.168.0.20" and port == "49983" and wake_calls == 1 and last_wake_port == "49983",
    "paused private envd request should wake with envd token, got host=" .. tostring(host)
    .. " port=" .. tostring(port) .. " wakes=" .. tostring(wake_calls))

-- Missing envd credential: wake forwarded, Master denies with 403.
local sid_missing = string.rep("c", 32)
routes[sid_missing] = paused_private
wake_routes[sid_missing] = {
    envd_token = "envd-tok", traffic_token = "traffic-tok",
    resumed = resumed_private, public = false,
}
ngx.var.http_x_access_token = nil
local _, _, status = resolve(sid_missing, "49983")
assert(status == 403 and last_wake_port == "49983", "missing envd token must answer 403")

-- Wrong envd credential: 403 as well.
ngx.var.http_x_access_token = "wrong-envd"
local _, _, status_wrong = resolve(sid_missing, "49983")
assert(status_wrong == 403, "wrong envd token must answer 403")

-- Non-envd port still requires the traffic token; envd token alone never
-- reaches the wake path because the traffic gate rejects it first.
ngx.var.http_x_access_token = "envd-tok"
ngx.var.http_e2b_traffic_access_token = nil
local before = wake_calls
local _, _, app_status = resolve(sid_missing, "8080")
assert(app_status == 403 and wake_calls == before,
    "non-envd port must reject envd token before wake")

-- With the traffic token the app port wakes and forwards.
ngx.var.http_e2b_traffic_access_token = "traffic-tok"
local app_host, app_port, app_ok = resolve(sid_missing, "8080")
assert(app_ok == nil and app_host == "192.168.0.20" and app_port == "8080"
    and last_wake_port == "8080" and wake_calls == before + 1,
    "paused app port should wake with traffic token, got host=" .. tostring(app_host)
    .. " port=" .. tostring(app_port) .. " wake_port=" .. tostring(last_wake_port))

-- Public paused route keeps the historical tokenless wake behavior.
local sid_public = string.rep("d", 32)
routes[sid_public] = {
    "HostID", "node-local", "HostIP", "10.0.0.1",
    "AllowPublicTraffic", "true",
}
wake_routes[sid_public] = {
    public = true,
    resumed = {
        "HostID", "node-local", "HostIP", "10.0.0.1",
        "SandboxIP", "192.168.0.21", "AllowPublicTraffic", "true",
        "8080", "30021",
    },
}
ngx.var.http_x_access_token = nil
ngx.var.http_e2b_traffic_access_token = nil
local pub_host, pub_port = resolve(sid_public, "49983")
assert(pub_host == "192.168.0.21" and pub_port == "49983",
    "public paused route should wake without credentials")

print("sandbox_backend envd gate tests passed")
