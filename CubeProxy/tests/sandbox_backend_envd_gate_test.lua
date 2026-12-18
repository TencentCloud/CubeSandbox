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

print("sandbox_backend envd gate tests passed")
