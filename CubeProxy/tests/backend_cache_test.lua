package.path = "./lua/?.lua;" .. package.path

local store = {}
local cache = {}
local deleted_keys = {}

function cache:get(key)
    return store[key]
end

function cache:set(key, value, _ttl)
    store[key] = value
    return true
end

function cache:delete(key)
    deleted_keys[#deleted_keys + 1] = key
    store[key] = nil
    return true
end

function cache:get_keys(_max)
    error("invalidate_sandbox must not scan the shared cache")
end

ngx = {
    shared = {
        local_cache = cache,
    },
}

local backend_cache = require "backend_cache"

store["sb-1:HostID"] = "node-1"
store["sb-1:HostIP"] = "10.0.0.1"
store["sb-1:SandboxIP"] = "192.168.0.10"
store["sb-1:CreatedAt"] = "1786900000000000000"
store["sb-1:AllowPublicTraffic"] = "false"
store["sb-1:TrafficAccessToken"] = false
store["sb-1:EnvdAccessToken"] = false
store["sb-1:MaskRequestHost"] = false
-- The raw per-port host-port mapping is gated by the fixed keys (HostIP /
-- SandboxIP) and overwritten on the next fill, so invalidate need not delete it.
store["sb-1:49999"] = "30001"
store["sb-2:HostIP"] = "10.0.0.5"
store["cube_proxy_heartbeat_last_pushed_ms"] = "1"

local deleted = backend_cache.invalidate_sandbox("sb-1")
assert(deleted == 8, "deleted=" .. tostring(deleted))

local fixed_suffixes = {
    "HostID",
    "HostIP",
    "SandboxIP",
    "CreatedAt",
    "AllowPublicTraffic",
    "TrafficAccessToken",
    "EnvdAccessToken",
    "MaskRequestHost",
}
for _, suffix in ipairs(fixed_suffixes) do
    assert(store["sb-1:" .. suffix] == nil,
        "fixed route key must be deleted: " .. suffix)
end

-- The per-port mapping is intentionally left in place: with the fixed keys
-- gone the read path misses regardless, and the next fill rewrites it. Other
-- sandboxes and unrelated keys are untouched, and invalidate never scans.
assert(store["sb-1:49999"] == "30001",
    "per-port mapping is gated by the fixed keys, not deleted")
assert(store["sb-2:HostIP"] == "10.0.0.5", "other sandbox untouched")
assert(store["cube_proxy_heartbeat_last_pushed_ms"] == "1")

assert(backend_cache.invalidate_sandbox("") == 0)
assert(backend_cache.invalidate_sandbox("missing") == 0)

-- Exercise the admin listener against the same cache the data plane reads.
-- Keep the codec stub local so the suite also runs on plain Lua without cjson.
local request_obj, response_obj, body_read, env_token
local getenv = os.getenv
os.getenv = function(name)
    if name == "CUBE_PROXY_ADMIN_TOKEN" then return env_token end
    return getenv(name)
end
package.loaded["cjson.safe"] = {
    encode = function(obj) response_obj = obj; return "json" end,
    decode = function(raw)
        if raw == "invalid" then return nil, "bad json" end
        return request_obj
    end,
}
local function admin(method, uri, token, body)
    body_read, response_obj = false, nil
    ngx.var = { uri = uri, cube_admin_token = "secret", http_x_cube_admin_token = token }
    ngx.header = {}
    ngx.HTTP_OK, ngx.HTTP_BAD_REQUEST, ngx.HTTP_FORBIDDEN, ngx.HTTP_NOT_FOUND = 200, 400, 403, 404
    ngx.req = {
        get_method = function() return method end,
        read_body = function() body_read = true end,
        get_body_data = function() return body end,
    }
    ngx.print = function() end
    ngx.exit = function(status) return status end
    return dofile("lua/admin_phase.lua")
end

local purge = "/admin/backend_cache/delete"
request_obj = { sandbox_id = "sb-2" }
assert(admin("POST", purge, "wrong", "json") == 403 and not body_read)
assert(store["sb-2:HostIP"] == "10.0.0.5")
assert(admin("GET", "/admin/healthz", nil) == 403)
assert(admin("GET", "/admin/healthz", "secret") == 200 and response_obj.ok)
assert(response_obj.heartbeat_last_pushed_ms == "1" and not body_read)
assert(admin("POST", "/admin/unknown", "secret", "json") == 404 and not body_read)
assert(admin("GET", purge, "secret") == 404 and not body_read)
assert(admin("POST", purge, "secret", "invalid") == 400)
assert(admin("POST", purge, "secret", "json") == 200 and response_obj.deleted == 1)
assert(store["sb-2:HostIP"] == nil and store["cube_proxy_heartbeat_last_pushed_ms"] == "1")

env_token = "mounted-secret"
assert(admin("GET", "/admin/healthz", "secret") == 403)
assert(admin("GET", "/admin/healthz", "mounted-secret") == 200)
os.getenv = getenv

print("backend cache and admin tests passed")
