package.path = "./lua/?.lua;" .. package.path

-- How CubeProxy's route cache follows route changes.
--
-- A cached route lives at most timeout_max seconds after its fill: a hit does
-- not renew it. CubeMaster purges a route whose addresses may go to another
-- sandbox, but a purge can fail, and a renewed entry would then keep a busy
-- sandbox's traffic on the new owner of its address until the proxy restarts.
-- When Redis cannot be read, an expired (not purged) entry is still served so
-- a Redis outage does not take down sandboxes that were reachable. And a route
-- whose dial fields CubeMaster stripped (pause, eviction) answers 502 once it
-- is purged, without ever dialing an address the route no longer names.

-- ngx.shared.DICT with a fake clock: get honours expiry, get_stale does not,
-- and delete removes the item for both.
local now = 0
local items = {}
local ttl_set = {}
local route_sets = 0 -- writes to sandbox route keys ("{sid}:..."), not node endpoints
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
    ttl_set[key] = ttl
    if not key:match("^node_endpoint") then
        route_sets = route_sets + 1
    end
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
local logs = {}

ngx = {
    ctx = {},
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
    log = function(level, ...)
        logs[#logs + 1] = { level = level, message = table.concat({ ... }) }
    end,
    say = function(body)
        response_body = body
    end,
    exit = function(status)
        response_status = status
        error({ status = status }, 0)
    end,
}

local routes = {
    open = {
        "HostID", "node-remote", "HostIP", "10.0.0.9",
        "SandboxIP", "192.168.0.5", "AllowPublicTraffic", "true",
        "8080", "30001",
    },
    restricted = {
        "HostID", "node-remote", "HostIP", "10.0.0.9",
        "SandboxIP", "192.168.0.6", "AllowPublicTraffic", "false",
        "TrafficAccessToken", "tok", "8080", "30002",
    },
}
local redis_calls = 0
local redis_down = false

package.loaded["redis_iresty"] = {
    new = function()
        return {
            hget = function(_, _, field)
                if redis_down then
                    return nil, "connection refused"
                end
                return ({ ["node-remote"] = "10.0.0.9", ["node-local"] = "10.0.0.1" })[field], nil
            end,
            hgetall = function(_, key)
                if redis_down then
                    return nil, "connection refused"
                end
                if key:match("^bypass_host_proxy:") then
                    return {}, nil
                end
                redis_calls = redis_calls + 1
                return routes[key:match("([^:]+)$")] or {}, nil
            end,
        }
    end,
}

local backend = require "sandbox_backend"
local backend_cache = require "backend_cache"

local function resolve(sandbox_id, container_port)
    response_status, response_body = nil, nil
    local ok, host, port = pcall(backend.resolve_backend, sandbox_id, container_port or "8080")
    if not ok then
        return nil, nil, response_status
    end
    return host, port, nil
end

-- 1. The fill caches every key for timeout_min..timeout_max seconds.
local host, port = resolve("open")
assert(host == "10.0.0.9" and port == "30001", "fill must dial the host port")
assert(redis_calls == 1)
for _, k in ipairs({ "open:HostIP", "open:SandboxIP", "open:8080", "open:AllowPublicTraffic" }) do
    assert(ttl_set[k] and ttl_set[k] >= 55 and ttl_set[k] <= 65,
        k .. " TTL must be within timeout_min..timeout_max, got " .. tostring(ttl_set[k]))
end
local fill_ttl = ttl_set["open:HostIP"]

-- 2. Hits inside the TTL do not touch Redis and do not renew anything.
local sets_after_fill = route_sets
for _, t in ipairs({ 10, 30, 50, fill_ttl - 1 }) do
    now = t
    host, port = resolve("open")
    assert(host == "10.0.0.9" and port == "30001")
end
assert(redis_calls == 1, "hits inside the TTL must not reload")
assert(route_sets == sets_after_fill, "a hit must not rewrite any route cache key")

-- 3. Even under steady traffic the entry expires on schedule and reloads,
-- so a route change that a failed purge did not deliver is picked up.
routes.open[10] = "30009" -- the 8080 host port changes
now = fill_ttl
host, port = resolve("open")
assert(redis_calls == 2, "a busy entry must still reload once its TTL is over")
assert(port == "30009", "the reload must pick up the rewritten route, got " .. tostring(port))

-- 4. Redis down and the entry expired: serve the expired entry.
now = now + 100
redis_down = true
host, port = resolve("open")
assert(host == "10.0.0.9" and port == "30009",
    "an expired entry must be served while Redis is down, got " .. tostring(host) .. ":" .. tostring(port))
assert(logs[#logs].message:find("expired cache entry", 1, true), "serving a stale entry must be logged")

-- 5. A purged entry is deleted, not expired, so it is never served stale.
backend_cache.invalidate_sandbox("open")
host, port, status = resolve("open")
assert(host == nil and status == 503, "a purged route must not be served while Redis is down, got " .. tostring(status))

-- 6. The stale path still enforces the traffic token.
redis_down = false
now = 1000
resolve("restricted") -- 403 without a token, but the fill is cached
now = now + 100
redis_down = true
host, port, status = resolve("restricted")
assert(host == nil and status == 403, "a stale entry must still require the traffic token, got " .. tostring(status))
ngx.var.http_e2b_traffic_access_token = "tok"
host, port = resolve("restricted")
assert(host == "10.0.0.9" and port == "30002", "a stale entry must serve with the right token")

-- 7. Without a cached entry, Redis down still answers 503.
host, port, status = resolve("never-seen")
assert(host == nil and status == 503)

-- 8. Pause or eviction strips SandboxIP and every port field, then purges the
-- route. Both the same-host and the cross-node path answer 502 "The sandbox
-- was not found" and reload on every request. invalidate_sandbox leaves the
-- earlier fill's per-port host-port key behind, but without SandboxIP the read
-- gate never serves it.
redis_down = false
ngx.var.http_e2b_traffic_access_token = nil
now = 3000
local function identity_only(host_id, host_ip)
    return { "HostID", host_id, "HostIP", host_ip, "AllowPublicTraffic", "true" }
end
local function expect_sandbox_gone(sandbox_id, container_port)
    host, port, status = resolve(sandbox_id, container_port)
    assert(host == nil and status == 502,
        sandbox_id .. ":" .. container_port .. " must answer 502, got " .. tostring(status))
    assert(response_body == '{"sandboxId":"' .. sandbox_id .. '","message":"The sandbox was not found","code":502}',
        "unexpected 502 body: " .. tostring(response_body))
end

routes.same = {
    "HostID", "node-local", "HostIP", "10.0.0.1",
    "SandboxIP", "192.168.0.10", "AllowPublicTraffic", "true", "8080", "20000",
}
host, port = resolve("same")
assert(host == "192.168.0.10" and port == "8080", "running same-host route must dial the sandbox IP")
routes.same = identity_only("node-local", "10.0.0.1")
backend_cache.invalidate_sandbox("same")
assert(items["same:8080"] ~= nil, "precondition: the per-port key survives invalidation")
expect_sandbox_gone("same", "8080")
expect_sandbox_gone("same", "49983")

routes.cross = {
    "HostID", "node-remote", "HostIP", "10.0.0.9",
    "SandboxIP", "192.168.0.11", "AllowPublicTraffic", "true", "8080", "30001",
}
host, port = resolve("cross")
assert(host == "10.0.0.9" and port == "30001", "running cross-node route must dial the host port")
routes.cross = identity_only("node-remote", "10.0.0.9")
backend_cache.invalidate_sandbox("cross")
assert(items["cross:8080"] ~= nil, "precondition: the stale host-port key survives invalidation")
local calls_before = redis_calls
for _ = 1, 3 do
    expect_sandbox_gone("cross", "8080")
end
assert(redis_calls == calls_before + 3, "every request for a stripped route must reload, not hit")

-- A successful wake permits one fresh Redis read. It is neither a route nor
-- permission to skip traffic-token authorization or request a second wake.
local sid = string.rep("a", 32)
local wakes = 0
local wake_status = 503
local resumed
ngx.HTTP_POST = 8
ngx.location = { capture = function(path, opts)
    assert(path == "/_master_wake" and opts.method == ngx.HTTP_POST)
    assert(opts.body == '{"sandbox_id":"' .. sid .. '"}')
    if wakes == 0 then
        assert(opts.ctx == nil, "no wake context without a proxy span")
    else
        assert(opts.ctx ~= ngx.ctx and not opts.ctx.cube_trace)
        assert(opts.ctx.wake_traceparent == "00-" .. string.rep("b", 32) .. "-" .. string.rep("c", 16) .. "-01")
    end
    wakes = wakes + 1
    if resumed then routes[sid] = resumed end
    return { status = wake_status }
end }
routes[sid] = { "HostID", "node-remote", "HostIP", "10.0.0.9",
    "AllowPublicTraffic", "false", "TrafficAccessToken", "tok" }
ngx.var.http_e2b_traffic_access_token = nil
host, port, status = resolve(sid)
assert(status == 403 and wakes == 0, "unauthorized wake")
ngx.var.http_e2b_traffic_access_token = "tok"
host, port, status = resolve(sid)
assert(status == 503 and wakes == 1 and ngx.header["Retry-After"] == "2")
ngx.ctx.cube_trace = { trace_id = string.rep("b", 32), span_id = string.rep("c", 16) }
wake_status = 502
expect_sandbox_gone(sid, "8080")
assert(wakes == 2)
wake_status = 200
expect_sandbox_gone(sid, "8080")
assert(wakes == 3, "must not wake twice without a new route")
resumed = { "HostID", "node-remote", "HostIP", "10.0.0.9", "SandboxIP", "192.168.0.11",
    "AllowPublicTraffic", "false", "TrafficAccessToken", "new-token", "8080", "31000" }
host, port, status = resolve(sid)
assert(status == 403 and wakes == 4, "fresh route must recheck access")
ngx.var.http_e2b_traffic_access_token = "new-token"
host, port, status = resolve(sid)
assert(host == "10.0.0.9" and port == "31000" and wakes == 4)
host, port, status = resolve(sid, "9999")
assert(status == 502 and wakes == 4, "missing port is not a wake signal")
backend_cache.invalidate_sandbox(sid)
routes[sid] = nil
redis_down = true
host, port, status = resolve(sid)
assert(status == 503 and wakes == 4, "Redis read failure is not a wake signal")
redis_down = false
host, port, status = resolve(sid)
assert(host == "10.0.0.9" and port == "31000" and wakes == 5,
    "Master may confirm access and restore a missing route")
backend_cache.invalidate_sandbox(sid)
routes[sid] = nil
wake_status = 403
resumed = nil
host, port, status = resolve(sid)
assert(status == 403 and wakes == 6, "Master denial on a missing route must propagate")

-- 9. HTTP/2 requests (e.g. :9090 gRPC ingress) must wake via cosocket instead
-- of ngx.location.capture (which raises "http2 requests not supported yet").
local orig_getenv = os.getenv
os.getenv = function(k)
    if k == "CUBE_IDLE_MASTER_ADDR" then
        return "127.0.0.1:8089"
    end
    return orig_getenv(k)
end
ngx.req = { http_version = function() return 2.0 end }
ngx.location = { capture = function() error("http2 requests not supported yet") end }
local cosocket_calls = 0
local cosocket_reply = "HTTP/1.1 502 Bad Gateway"
local cosocket_connect_ok = true
local last_cosocket_req
local cosocket_resumed
ngx.socket = {
    tcp = function()
        return {
            settimeouts = function() end,
            connect = function(_, h, p)
                assert(h == "127.0.0.1" and p == 8089)
                if not cosocket_connect_ok then
                    return nil, "connection refused"
                end
                return 1
            end,
            send = function(_, data)
                cosocket_calls = cosocket_calls + 1
                last_cosocket_req = data
                if cosocket_resumed then routes[sid] = cosocket_resumed end
                return #data
            end,
            receive = function(_, mode)
                assert(mode == "*l")
                return cosocket_reply
            end,
            close = function() end,
        }
    end,
}

-- Missing sandbox on HTTP/2: Master answers 502 -> E2B 502 not-found, no Lua crash.
backend_cache.invalidate_sandbox(sid)
routes[sid] = nil
ngx.var.http_e2b_traffic_access_token = "h2-tok"
ngx.ctx.cube_trace = { trace_id = string.rep("d", 32), span_id = string.rep("e", 16) }
expect_sandbox_gone(sid, "8080")
assert(cosocket_calls == 1, "HTTP/2 cold route must call cosocket wake")
assert(last_cosocket_req:find("POST /internal/v1/idle/wake HTTP/1.1\r\n", 1, true))
assert(last_cosocket_req:find("E2b-Traffic-Access-Token: h2-tok\r\n", 1, true))
assert(last_cosocket_req:find("traceparent: 00-" .. string.rep("d", 32) .. "-" .. string.rep("e", 16) .. "-01\r\n", 1, true))

-- Paused sandbox on HTTP/2: Master answers 200 -> resolves new route cleanly.
cosocket_reply = "HTTP/1.1 200 OK"
cosocket_resumed = { "HostID", "node-remote", "HostIP", "10.0.0.9", "SandboxIP", "192.168.0.12",
    "AllowPublicTraffic", "false", "TrafficAccessToken", "h2-tok", "8080", "31001" }
host, port, status = resolve(sid)
assert(host == "10.0.0.9" and port == "31001" and cosocket_calls == 2,
    "HTTP/2 wake 200 must resolve resumed backend")

-- Forbidden wake on HTTP/2 -> 403.
backend_cache.invalidate_sandbox(sid)
routes[sid] = nil
cosocket_resumed = nil
cosocket_reply = "HTTP/1.1 403 Forbidden"
host, port, status = resolve(sid)
assert(status == 403 and cosocket_calls == 3, "HTTP/2 wake 403 must propagate")

-- Connect failure on HTTP/2 -> 503 with Retry-After.
cosocket_connect_ok = false
ngx.header["Retry-After"] = nil
host, port, status = resolve(sid)
assert(status == 503 and ngx.header["Retry-After"] == "2", "HTTP/2 wake error must return 503")

os.getenv = orig_getenv
print("sandbox_backend route cache tests passed")
