-- backend_cache.lua
--
-- Helpers for the per-sandbox routing cache in ngx.shared.local_cache
-- (see sandbox_backend.lua). Keys are prefixed with "{sandbox_id}:".

local _M = {}

-- Fixed per-sandbox route metadata mirrored from Redis. The per-port host-port
-- mappings ({sid}:{container_port}) are also served from the cache; the fill
-- records which ports it wrote in {sid}:Ports, and a per-port key is only
-- served while that list names its port (see sandbox_backend.lua).
local ROUTE_CACHE_SUFFIXES = {
    "HostID",
    "HostIP",
    "SandboxIP",
    "CreatedAt",
    "AllowPublicTraffic",
    "TrafficAccessToken",
    "MaskRequestHost",
}

local function cache_dict()
    return ngx.shared.local_cache
end

-- {sid}:Ports holds the container ports of the last fill as ",8080,49983,"
-- ("," when the route maps none). A rewrite can drop a port while keeping
-- SandboxIP, and the fill only overwrites the ports the new route carries, so
-- without this list a dropped port's old host-port key would keep being served
-- (and renewed on every hit) even after its host port went to another sandbox.
local PORTS_SUFFIX = "Ports"

function _M.ports_key(sandbox_id)
    return sandbox_id .. ":" .. PORTS_SUFFIX
end

-- ports: array of container-port strings.
function _M.encode_ports(ports)
    if #ports == 0 then
        return ","
    end
    return "," .. table.concat(ports, ",") .. ","
end

function _M.ports_contain(encoded, port)
    return type(encoded) == "string" and port ~= nil
        and encoded:find("," .. port .. ",", 1, true) ~= nil
end

-- Deletes the per-port keys the encoded list names, except the ports in keep
-- (a set of container-port strings; nil deletes them all).
function _M.drop_listed_ports(cache, sandbox_id, encoded, keep)
    if type(encoded) ~= "string" then
        return
    end
    for port in encoded:gmatch("[^,]+") do
        if not (keep and keep[port]) then
            cache:delete(sandbox_id .. ":" .. port)
        end
    end
end

-- Invalidate this sandbox's cached route by deleting the fixed route metadata
-- mirrored from Redis, plus the per-port keys and port list of the last fill.
-- The next read misses (HostIP/SandboxIP gone) and a single fill rewrites
-- every port's mapping at once, so all ports converge on fresh data from one
-- reload. Returns the number of fixed keys that existed. Safe when the dict
-- is missing.
function _M.invalidate_sandbox(sandbox_id)
    if type(sandbox_id) ~= "string" or sandbox_id == "" then
        return 0
    end
    local cache = cache_dict()
    if not cache then
        return 0
    end

    local prefix = sandbox_id .. ":"

    local ports_key = _M.ports_key(sandbox_id)
    _M.drop_listed_ports(cache, sandbox_id, cache:get(ports_key), nil)
    cache:delete(ports_key)

    local deleted = 0
    for _, suffix in ipairs(ROUTE_CACHE_SUFFIXES) do
        local key = prefix .. suffix
        if cache:get(key) ~= nil then
            deleted = deleted + 1
        end
        cache:delete(key)
    end
    return deleted
end

return _M
