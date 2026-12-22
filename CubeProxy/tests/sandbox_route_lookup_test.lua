package.path = "./lua/?.lua;" .. package.path

local cache = {}

function cache:get(key)
    return nil
end

function cache:set(key, value, _ttl)
    return true, nil, false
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

local redis_calls = {}
package.loaded["redis_iresty"] = {
    new = function()
        return {
            -- Default name-pointer lookup: nil unless a test seeds a mapping.
            get = function(_, key)
                return nil, nil
            end,
            hgetall = function(_, key)
                local sandbox_id = key:match("([^:]+)$")
                redis_calls[sandbox_id] = (redis_calls[sandbox_id] or 0) + 1
                if sandbox_id == "missing" or sandbox_id:find('"', 1, true) then
                    return {}, nil
                end
                if sandbox_id == "other-host" then
                    return {
                        "HostIP", "10.0.0.2",
                        "SandboxIP", "192.168.0.30",
                        "AllowPublicTraffic", "true",
                    }, nil
                end
                if sandbox_id == "stripped-local" then
                    return {
                        "HostIP", "10.0.0.1",
                        "AllowPublicTraffic", "true",
                    }, nil
                end
                if sandbox_id == "stripped-remote" then
                    return {
                        "HostIP", "10.0.0.2",
                        "AllowPublicTraffic", "true",
                    }, nil
                end
                if sandbox_id == "legacy-local" then
                    return {
                        "HostIP", "10.0.0.1",
                        "AllowPublicTraffic", "true",
                        "3000", "23000",
                    }, nil
                end
                if sandbox_id == "missing-hostip" then
                    return {
                        "SandboxIP", "192.168.0.40",
                        "AllowPublicTraffic", "true",
                    }, nil
                end
                if sandbox_id == "mixed-remote" then
                    return {
                        "HostIP", "10.0.0.2",
                        "AllowPublicTraffic", "true",
                        "3000", "23000",
                    }, nil
                end
                if sandbox_id == "redis-error" then
                    return nil, "connection refused"
                end
                local is_legacy = key:match("^bypass_host_proxy:") ~= nil
                if sandbox_id == "current-error" then
                    if not is_legacy then
                        return nil, "connection refused"
                    end
                    return {}, nil
                end
                if sandbox_id == "legacy-error" then
                    if is_legacy then
                        return nil, "connection refused"
                    end
                    return {}, nil
                end
                local sandbox_ip = sandbox_id == "recreated"
                    and "192.168.0.20" or "192.168.0.10"
                return {
                    "HostIP", "10.0.0.1",
                    "SandboxIP", sandbox_ip,
                    "AllowPublicTraffic", "true",
                }, nil
            end,
        }
    end,
}

local backend = require "sandbox_backend"

local function expect_exit(status, body, fn)
    response_body = nil
    local ok, exit = pcall(fn)
    assert(not ok, "request must terminate through ngx.exit")
    assert(type(exit) == "table" and exit.status == status,
        "unexpected response status")
    assert(response_body == body, "unexpected response body")
end

-- Only successful misses from every supported Redis route key are authoritative.
expect_exit(502,
    '{"sandboxId":"missing","message":"The sandbox was not found","code":502}',
    function()
        backend.resolve_backend("missing", "3000")
    end)
assert(redis_calls["missing"] == 2,
    "missing route must check every supported Redis key")
assert(logs[#logs].level == ngx.WARN,
    "an expected confirmed miss must not be logged as an error")
assert(logs[#logs].message:find("has no Redis route", 1, true),
    "confirmed-miss warning must identify the missing Redis route")

-- An id that is not plain must never be echoed into the JSON body.
expect_exit(502,
    '{"sandboxId":"","message":"The sandbox was not found","code":502}',
    function()
        backend.resolve_backend('bad"id', "3000")
    end)

-- A route without a mapping for the port is a running sandbox with the port closed.
expect_exit(502,
    '{"sandboxId":"other-host","message":"The sandbox is running but port is not open","port":3000,"code":502}',
    function()
        backend.resolve_backend("other-host", "3000")
    end)

-- Routing accepts any number of digits. An out-of-range container port must not
-- print as an int64 sentinel in the body.
expect_exit(502,
    '{"sandboxId":"other-host","message":"The sandbox is running but port is not open","port":0,"code":502}',
    function()
        backend.resolve_backend("other-host", "99999999999999999999")
    end)
expect_exit(502,
    '{"sandboxId":"other-host","message":"The sandbox is running but port is not open","port":0,"code":502}',
    function()
        backend.resolve_backend("other-host", "70000")
    end)

-- "Stripped" is a property of the whole route, not of the requested port. A
-- route without SandboxIP that still maps another port is answerable
-- cross-node, so an unmapped port there is "port is not open", not "gone".
expect_exit(502,
    '{"sandboxId":"mixed-remote","message":"The sandbox is running but port is not open","port":4000,"code":502}',
    function()
        backend.resolve_backend("mixed-remote", "4000")
    end)

-- Pause and displacement strip SandboxIP and every port mapping together. Such
-- a route no longer has an address, so it answers like a missing route on both
-- the same-host and the cross-node path.
expect_exit(502,
    '{"sandboxId":"stripped-local","message":"The sandbox was not found","code":502}',
    function()
        backend.resolve_backend("stripped-local", "3000")
    end)
assert(logs[#logs].message:find("has no dial fields", 1, true),
    "a stripped route must be logged as having no dial fields")
expect_exit(502,
    '{"sandboxId":"stripped-remote","message":"The sandbox was not found","code":502}',
    function()
        backend.resolve_backend("stripped-remote", "3000")
    end)

-- A legacy same-host route that still has a port mapping but no SandboxIP keeps
-- answering 404: it is malformed, not a stripped route.
expect_exit(404, '{"error":"not found"}', function()
    backend.resolve_backend("legacy-local", "3000")
end)

-- A route without HostIP is malformed, not a lifecycle state.
expect_exit(404, '{"error":"not found"}', function()
    backend.resolve_backend("missing-hostip", "3000")
end)

-- On the gRPC ingress the same answers are UNAVAILABLE with the same message.
ngx.escape_uri = function(s) return (s:gsub(" ", "%%20")) end
ngx.exec = function(location)
    error({ exec = location }, 0)
end
ngx.var.cube_ingress_protocol = "grpc"
local ok, exit = pcall(backend.resolve_backend, "missing", "3000")
assert(not ok and exit.exec == "@grpc_lua_error", "gRPC miss must use @grpc_lua_error")
assert(ngx.var.cube_grpc_status == "14", "gRPC miss must be UNAVAILABLE")
assert(ngx.var.cube_grpc_message == "The%20sandbox%20was%20not%20found")
ok, exit = pcall(backend.resolve_backend, "other-host", "3000")
assert(not ok and exit.exec == "@grpc_lua_error")
assert(ngx.var.cube_grpc_status == "14")
assert(ngx.var.cube_grpc_message == "The%20sandbox%20is%20running%20but%20port%20is%20not%20open")
ngx.var.cube_ingress_protocol = nil

-- Redis transport failures remain 503.
expect_exit(503, '{"error":"service unavailable"}', function()
    backend.resolve_backend("redis-error", "3000")
end)
assert(redis_calls["redis-error"] == 6,
    "Redis failures must retry each supported key three times")

-- A successful miss from one key must not hide a transport failure from another.
expect_exit(503, '{"error":"service unavailable"}', function()
    backend.resolve_backend("current-error", "3000")
end)
assert(redis_calls["current-error"] == 4)

expect_exit(503, '{"error":"service unavailable"}', function()
    backend.resolve_backend("legacy-error", "3000")
end)
assert(redis_calls["legacy-error"] == 4)

print("sandbox route lookup tests passed")
