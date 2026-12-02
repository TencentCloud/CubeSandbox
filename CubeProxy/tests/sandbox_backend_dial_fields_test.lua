package.path = "./lua/?.lua;" .. package.path

-- A route whose dial fields (SandboxIP and every container-port field) were
-- removed by CubeMaster -- a paused sandbox, or one displaced by a sandbox
-- that now owns its node addresses -- must answer 502 "The sandbox was not
-- found" on both the same-host and the cross-node path, and must keep
-- answering it even though the per-port cache keys of an earlier fill are
-- still present. It must never dial an address the route no longer names.

local cache_values = {}
local cache = {}

function cache:get(key)
    return cache_values[key]
end

function cache:set(key, value, _ttl)
    cache_values[key] = value
    return true
end

function cache:add(key, value, _ttl)
    if cache_values[key] ~= nil then
        return false, "exists"
    end
    cache_values[key] = value
    return true
end

function cache:delete(key)
    cache_values[key] = nil
    return true
end

local response_body
local logs = {}

ngx = {
    ERR = "ERR",
    WARN = "WARN",
    var = {
        timeout_min = "500",
        timeout_max = "700",
        cube_proxy_host_ip = "10.0.0.1",
        server_addr = "10.0.0.1",
        http_x_cube_request_id = "test-request",
    },
    shared = {
        local_cache = cache,
    },
    header = {},
    log = function(level, ...)
        logs[#logs + 1] = { level = level, message = table.concat({ ... }) }
    end,
    say = function(body)
        response_body = body
    end,
    exit = function(status)
        error({ status = status }, 0)
    end,
}

local node_endpoints = {
    ["node-local"] = "10.0.0.1",
    ["node-remote"] = "10.0.0.9",
}

-- Mutable Redis routes keyed by sandbox id (flat HGETALL replies).
local routes = {}
local redis_calls = {}

package.loaded["redis_iresty"] = {
    new = function()
        return {
            hget = function(_, key, field)
                assert(key == "cube:v1:shared:node:endpoint", "unexpected endpoint key: " .. tostring(key))
                return node_endpoints[field], nil
            end,
            hgetall = function(_, key)
                local sandbox_id = key:match("([^:]+)$")
                redis_calls[sandbox_id] = (redis_calls[sandbox_id] or 0) + 1
                if key:match("^bypass_host_proxy:") then
                    return {}, nil
                end
                return routes[sandbox_id] or {}, nil
            end,
        }
    end,
}

local backend = require "sandbox_backend"
local backend_cache = require "backend_cache"

local function identity_only(host_id, host_ip)
    return {
        "HostID", host_id,
        "HostIP", host_ip,
        "AllowPublicTraffic", "true",
        "CreatedAt", "100",
    }
end

local function expect_sandbox_gone(sandbox_id, container_port)
    response_body = nil
    local ok, exit = pcall(backend.resolve_backend, sandbox_id, container_port)
    assert(not ok, sandbox_id .. ":" .. container_port .. " must not resolve to a backend")
    assert(type(exit) == "table" and exit.status == 502,
        sandbox_id .. ":" .. container_port .. " must answer 502, got " .. tostring(exit and exit.status or exit))
    local want = '{"sandboxId":"' .. sandbox_id .. '","message":"The sandbox was not found","code":502}'
    assert(response_body == want, "unexpected 502 body: " .. tostring(response_body))
    assert(logs[#logs].message:find("has no dial fields", 1, true),
        "the stripped route must be logged as 'has no dial fields', got: " .. logs[#logs].message)
end

-- 1. Same-host sandbox: dialed at SandboxIP:containerPort while running.
routes["same"] = {
    "HostID", "node-local",
    "HostIP", "10.0.0.1",
    "SandboxIP", "192.168.0.10",
    "AllowPublicTraffic", "true",
    "CreatedAt", "100",
    "8080", "20000",
}
local host, port = backend.resolve_backend("same", "8080")
assert(host == "192.168.0.10" and port == "8080", "running same-host route must dial the sandbox IP")

routes["same"] = identity_only("node-local", "10.0.0.1")
backend_cache.invalidate_sandbox("same")
assert(cache_values["same:8080"] == "20000", "precondition: per-port key of the earlier fill survives invalidation")
for _ = 1, 3 do
    expect_sandbox_gone("same", "8080")
    expect_sandbox_gone("same", "49983")
end
assert(cache_values["same:SandboxIP"] == nil, "a stripped route must not leave a SandboxIP in the cache")

-- 2. Cross-node sandbox: dialed at HostIP:hostPort while running.
routes["cross"] = {
    "HostID", "node-remote",
    "HostIP", "10.0.0.9",
    "SandboxIP", "192.168.0.11",
    "AllowPublicTraffic", "true",
    "CreatedAt", "100",
    "8080", "30001",
}
host, port = backend.resolve_backend("cross", "8080")
assert(host == "10.0.0.9" and port == "30001", "running cross-node route must dial the host port")
-- A warm cache hit does not reload Redis.
local calls_before = redis_calls["cross"]
host, port = backend.resolve_backend("cross", "8080")
assert(host == "10.0.0.9" and port == "30001" and redis_calls["cross"] == calls_before)

routes["cross"] = identity_only("node-remote", "10.0.0.9")
backend_cache.invalidate_sandbox("cross")
assert(cache_values["cross:8080"] == "30001", "precondition: stale host-port key survives invalidation")
for _ = 1, 3 do
    -- The missing SandboxIP keeps the read gate closed, so the stale
    -- cross:8080 entry is never served; the reload finds no host port.
    expect_sandbox_gone("cross", "8080")
end
assert(redis_calls["cross"] == calls_before + 3, "every request must reload the stripped route")

-- 3. A route that was stripped before this proxy ever cached it (e.g. a
-- sandbox paused while the cache was cold) answers 502 on both paths.
routes["paused-local"] = identity_only("node-local", "10.0.0.1")
routes["paused-remote"] = identity_only("node-remote", "10.0.0.9")
expect_sandbox_gone("paused-local", "8080")
expect_sandbox_gone("paused-remote", "8080")

print("sandbox_backend dial-field tests passed")