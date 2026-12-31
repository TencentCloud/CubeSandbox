-- Shared backend resolution helpers used by both host-based and path-based
-- sandbox routing entry points (rewrite_phase.lua / path_rewrite_phase.lua).
--
-- Looks up the sandbox proxy metadata written by CubeMaster
-- (cube:v1:shared:sandbox:proxy:{id}, with a fallback to the legacy
-- bypass_host_proxy:{id} key) and returns the upstream host:port that the
-- nginx balancer phase should connect to.

local utils = require "utils"
local redis_keys = require "redis_keys"
local metrics = require "metrics"

local _M = { _VERSION = "0.01" }

-- enforce_traffic_token rejects requests targeting a sandbox whose
-- AllowPublicTraffic flag is "false" unless the request carries a matching
-- token in either the e2b-traffic-access-token (E2B-compatible) or
-- cube-traffic-access-token (CubeSandbox-native) header.
--
-- Both args are the raw values stored in Redis (string form). expected_token
-- being empty while allow_public is "false" indicates a server-side
-- inconsistency. Both failure paths return 403 (not the 502 used
-- for "sandbox not found") to preserve E2B behavioral compatibility — E2B's
-- restrict-public-access contract, our public docs, and the SDK all promise
-- that unauthenticated / mismatched tokens are rejected with 403. This does
-- leak the fact that the sandbox exists (vs. non-existent → 502), but the
-- sandbox ID space is already unguessable and the wire compatibility win
-- outweighs the enumeration signal.
local function enforce_traffic_token(allow_public, expected_token, ins_id)
    if allow_public ~= "false" then
        return
    end
    if utils:is_null(expected_token) then
        ngx.log(ngx.ERR, "LEVEL_ERROR||",
            string.format("request %s sandbox %s marked restricted but token missing in metadata",
                ngx.var.http_x_cube_request_id, ins_id))
        utils:respond_forbidden()
    end
    local provided = ngx.var.http_e2b_traffic_access_token
                  or ngx.var.http_cube_traffic_access_token
    if not provided or provided ~= expected_token then
        ngx.log(ngx.ERR, "LEVEL_WARN||",
            string.format("request %s sandbox %s traffic token mismatch",
                ngx.var.http_x_cube_request_id, ins_id))
        utils:respond_forbidden()
    end
end

local function get_cache_timeout()
    return math.random(tonumber(ngx.var.timeout_min), tonumber(ngx.var.timeout_max))
end

local function get_caller_host_ip()
    if not utils:is_null(ngx.var.cube_proxy_host_ip) then
        return ngx.var.cube_proxy_host_ip
    end
    if not utils:is_null(ngx.var.server_addr) then
        return ngx.var.server_addr
    end
    return ""
end

-- Optional metadata must still have a cache entry when absent. ngx.shared.DICT
-- returns nil both for "not cached" and "evicted"; boolean false is therefore
-- used as an unambiguous negative-cache value (Redis values are strings).
local function encode_optional_cache_value(value)
    if utils:is_null(value) then
        return false
    end
    return value
end

local function decode_optional_cache_value(value)
    if value == false then
        return nil
    end
    return value
end

local NODE_ENDPOINT_CACHE_PREFIX = "node_endpoint:"
local NODE_ENDPOINT_LAST_PREFIX = "node_endpoint_last:"
local NODE_ENDPOINT_LOCK_PREFIX = "node_endpoint_lock:"
-- Short fixed TTL (not renewed on hit) so compute-node IP changes converge
-- within seconds without scanning or purging per-sandbox caches.
local NODE_ENDPOINT_CACHE_TTL = 10
-- Retain the last successfully resolved live IP longer than the freshness TTL
-- so a transient Redis outage keeps routing to the latest live IP rather than
-- reverting to the static HostIP written at sandbox creation.
local NODE_ENDPOINT_LAST_TTL = 300
-- Short backoff after a Redis error so requests do not pile up waiting on
-- Redis timeouts during an outage.
local NODE_ENDPOINT_ERROR_BACKOFF_TTL = 1
local NODE_ENDPOINT_LOCK_TTL = 1

local function new_redis_client()
    local redis = require "redis_iresty"
    return redis:new({
        redis_ip = ngx.var.redis_ip,
        redis_port = ngx.var.redis_port,
        redis_pd = ngx.var.redis_pd,
        redis_index = ngx.var.redis_index,
        redis_cluster_nodes = ngx.var.redis_cluster_nodes,
        redis_master_name = ngx.var.redis_master_name,
        redis_sentinel_nodes = ngx.var.redis_sentinel_nodes,
        redis_sentinel_pd = ngx.var.redis_sentinel_pd,
    })
end

local function load_node_endpoint(host_id)
    local red = new_redis_client()
    local value, err = red:hget(redis_keys.node_endpoint(), host_id)
    if err then
        metrics.inc_redis_error()
        ngx.log(ngx.ERR, "LEVEL_WARN||",
            string.format("request %s load node endpoint %s err: %s",
                ngx.var.http_x_cube_request_id, host_id, tostring(err)))
        return nil, err
    end
    if type(value) ~= "string" or value == "" then
        return nil, nil
    end
    return value, nil
end

-- Resolve a sandbox's host_id to the node's current dialable IP via the shared
-- NodeID -> HostIP Hash, falling back to fallback_ip for legacy entries or
-- when the endpoint table has no entry. On a Redis error, keep routing to the
-- last known live IP (if any) with a short backoff so an outage neither stalls
-- every request nor reverts traffic to a stale static HostIP.
local function resolve_node_ip(cache, host_id, fallback_ip)
    if utils:is_null(host_id) then
        return fallback_ip
    end
    local cache_key = NODE_ENDPOINT_CACHE_PREFIX .. host_id
    local cached = cache:get(cache_key)
    if cached ~= nil then
        return decode_optional_cache_value(cached) or fallback_ip
    end

    local last_key = NODE_ENDPOINT_LAST_PREFIX .. host_id
    local lock_key = NODE_ENDPOINT_LOCK_PREFIX .. host_id
    if cache.add then
        local acquired = cache:add(lock_key, true, NODE_ENDPOINT_LOCK_TTL)
        if not acquired then
            return cache:get(last_key) or fallback_ip
        end
    end

    local live_ip, err = load_node_endpoint(host_id)
    if err then
        local last_ip = cache:get(last_key)
        if last_ip then
            cache:set(last_key, last_ip, NODE_ENDPOINT_LAST_TTL)
        end
        cache:set(cache_key, encode_optional_cache_value(last_ip), NODE_ENDPOINT_ERROR_BACKOFF_TTL)
        if cache.delete then
            cache:delete(lock_key)
        end
        return last_ip or fallback_ip
    end

    if live_ip then
        cache:set(last_key, live_ip, NODE_ENDPOINT_LAST_TTL)
    elseif cache.delete then
        cache:delete(last_key)
    end
    cache:set(cache_key, encode_optional_cache_value(live_ip), NODE_ENDPOINT_CACHE_TTL)
    if cache.delete then
        cache:delete(lock_key)
    end
    return live_ip or fallback_ip
end

local function load_sandbox_proxy_metadata(ins_id)
    local red = new_redis_client()

    -- During migration we try the new namespaced key first and fall back to the
    -- legacy "bypass_host_proxy:<id>" key.
    local keys = redis_keys.read_keys_with_fallback(
        redis_keys.sandbox_proxy(ins_id),
        redis_keys.legacy_sandbox_proxy(ins_id))

    local last_err
    for _, key in ipairs(keys) do
        local value, err
        for i = 1, 3 do
            value, err = red:hgetall(key)
            if not err then
                break
            end
            ngx.log(ngx.ERR, "LEVEL_WARN||",
                string.format("request %s using key %s get redis err: %s, retry %d",
                    ngx.var.http_x_cube_request_id, key, err, i))
        end
        if err then
            last_err = err
        elseif value and #value > 0 then
            return value, nil
        end
    end

    if last_err then
        return nil, string.format("request %s using keys for %s get redis err: %s",
            ngx.var.http_x_cube_request_id, ins_id, last_err)
    end
    return nil, nil
end

-- Read path. Returns host_ip, host_port, mask_request_host on a valid hit,
-- nil on a miss. Completeness is the presence of every served field (false is
-- a valid negative-cache sentinel; only nil means missing): a partial fill or
-- a field lost to TTL skew / LRU eviction leaves a nil and forces a reload
-- instead of serving an incomplete entry or silently skipping the traffic-token
-- check.
--
-- The serving backend is computed from the raw route fields the fill mirrors
-- for the whole sandbox (HostIP / SandboxIP / the per-port host-port mapping),
-- resolved for the caller's host. A single fill writes every port's mapping at
-- once, so after an invalidate all ports converge on fresh data from one
-- reload.
--
-- A hit does not renew the TTLs: every entry is re-read from Redis at most
-- timeout_max seconds after its fill. CubeMaster purges a route when its
-- addresses may go to another sandbox, but a purge can fail; renewing on hits
-- would then keep a busy stale entry, and its traffic on the new owner of the
-- address, alive until the proxy restarts.
--
-- With stale set, expired entries are read too (ngx.shared.DICT:get_stale).
-- Used only when Redis cannot be read, so a Redis outage does not take down
-- sandboxes that were reachable a moment ago. A purged entry is deleted, not
-- expired, so it is never served this way. There is no age limit: a replica
-- that missed a purge before the outage serves that route until Redis is back.
local function read_cached_backend(cache, ins_id, container_port, caller_host_ip, stale)
    local get = function(key)
        return cache:get(key)
    end
    if stale then
        if not cache.get_stale then
            return nil
        end
        get = function(key)
            return (cache:get_stale(key))
        end
    end
    local target_host_id = get(ins_id .. ":HostID")
    local target_host_ip = get(ins_id .. ":HostIP")
    local target_sandbox_ip = get(ins_id .. ":SandboxIP")
    local mapped_port = get(ins_id .. ":" .. container_port)
    local allow_public = get(ins_id .. ":AllowPublicTraffic")
    local traffic_token = get(ins_id .. ":TrafficAccessToken")
    local mask_request_host = get(ins_id .. ":MaskRequestHost")

    if not (target_host_ip and target_sandbox_ip
            and target_host_id ~= nil
            and allow_public ~= nil and traffic_token ~= nil
            and mask_request_host ~= nil) then
        return nil
    end

    local resolved_host_ip = resolve_node_ip(
        cache, decode_optional_cache_value(target_host_id), target_host_ip)

    -- Same-host callers dial the sandbox IP + container port directly; only a
    -- cross-host caller needs the mapped host port.
    local same_host = not utils:is_null(caller_host_ip) and caller_host_ip == resolved_host_ip
    if not same_host and mapped_port == nil then
        return nil
    end

    -- The cache-hit path must still enforce the per-sandbox traffic token,
    -- otherwise a single warm entry would let unauthenticated callers bypass
    -- the gate for the whole cache TTL.
    enforce_traffic_token(decode_optional_cache_value(allow_public),
                          decode_optional_cache_value(traffic_token), ins_id)

    local host_ip, host_port
    if same_host then
        host_ip = target_sandbox_ip
        host_port = container_port
    else
        host_ip = resolved_host_ip
        host_port = mapped_port
    end

    return host_ip, host_port, decode_optional_cache_value(mask_request_host)
end

local function parse_master_addr(addr)
    if not addr or addr == "" then
        return nil, nil
    end
    local v6, v6port = addr:match("^%[([^%]]+)%]:(%d+)$")
    if v6 then
        return v6, tonumber(v6port)
    end
    local host, port = addr:match("^([^:]+):(%d+)$")
    if host then
        return host, tonumber(port)
    end
    return addr, 80
end

-- OpenResty's ngx.location.capture rejects HTTP/2 requests ("http2 requests
-- not supported yet"), which breaks cold-route wake and missing-sandbox error
-- handling on the :9090 gRPC ingress and any HTTP/2 listener. Use a cosocket
-- with the exact same whitelisted headers and timeouts as master_wake.inc.
local function wake_via_cosocket(body, traceparent)
    local addr = os.getenv("CUBE_IDLE_MASTER_ADDR")
    local host, port = parse_master_addr(addr)
    if not host or not port or not ngx.socket or not ngx.socket.tcp then
        ngx.log(ngx.ERR, "LEVEL_ERROR||HTTP/2 wake unavailable: CUBE_IDLE_MASTER_ADDR=", tostring(addr))
        return nil
    end
    local sock = ngx.socket.tcp()
    if sock.settimeouts then
        sock:settimeouts(2000, 115000, 115000)
    elseif sock.settimeout then
        sock:settimeout(115000)
    end
    local ok, err = sock:connect(host, port)
    if not ok then
        ngx.log(ngx.ERR, "LEVEL_ERROR||HTTP/2 wake connect failed: ", tostring(err))
        return nil
    end
    local headers = {
        "POST /internal/v1/idle/wake HTTP/1.1",
        "Host: " .. addr,
        "Connection: close",
        "Content-Type: application/json",
        "Content-Length: " .. tostring(#body),
    }
    if traceparent and traceparent ~= "" and not traceparent:find("[\r\n]") then
        headers[#headers + 1] = "traceparent: " .. traceparent
    end
    local e2b_tok = ngx.var.http_e2b_traffic_access_token
    if e2b_tok and e2b_tok ~= "" and not e2b_tok:find("[\r\n]") then
        headers[#headers + 1] = "E2b-Traffic-Access-Token: " .. e2b_tok
    end
    local cube_tok = ngx.var.http_cube_traffic_access_token
    if cube_tok and cube_tok ~= "" and not cube_tok:find("[\r\n]") then
        headers[#headers + 1] = "Cube-Traffic-Access-Token: " .. cube_tok
    end
    local sent, send_err = sock:send(table.concat(headers, "\r\n") .. "\r\n\r\n" .. body)
    if not sent then
        sock:close()
        ngx.log(ngx.ERR, "LEVEL_ERROR||HTTP/2 wake send failed: ", tostring(send_err))
        return nil
    end
    local status_line, read_err = sock:receive("*l")
    sock:close()
    if not status_line then
        ngx.log(ngx.ERR, "LEVEL_ERROR||HTTP/2 wake receive failed: ", tostring(read_err))
        return nil
    end
    local status = tonumber(status_line:match("^HTTP/%d%.%d (%d%d%d)") or "")
    if not status then
        ngx.log(ngx.ERR, "LEVEL_ERROR||HTTP/2 wake invalid status line: ", tostring(status_line))
        return nil
    end
    return { status = status }
end

-- Only call after Redis confirmed absence, or after checking the retained
-- access fields on a stripped route. Master independently verifies access.
local function wake_or_not_found(ins_id, container_port, after_wake)
    if not after_wake and #ins_id == 32 and ins_id:match("^%x+$") then
        local body = '{"sandbox_id":"' .. ins_id .. '"}'
        -- Only propagate our own sampled span, never arbitrary client headers.
        local span = ngx.ctx.cube_trace
        local traceparent = span and string.format("00-%s-%s-01", span.trace_id, span.span_id) or nil
        local http_ver = ngx.req and ngx.req.http_version and ngx.req.http_version() or 1.1
        local res
        if http_ver >= 2 then
            res = wake_via_cosocket(body, traceparent)
        else
            res = ngx.location.capture("/_master_wake", {
                ctx = traceparent and { wake_traceparent = traceparent } or nil,
                method = ngx.HTTP_POST,
                body = body,
            })
        end
        if res and res.status == 200 then
            return _M.resolve_backend(ins_id, container_port, true)
        end
        if res and res.status == 403 then
            return utils:respond_forbidden()
        end
        if not res or res.status ~= 502 then
            ngx.header["Retry-After"] = "2"
            return utils:respond_unavailable()
        end
    end
    return utils:respond_sandbox_not_found(ins_id)
end

--[[
    Resolve the upstream backend for a sandbox + container port.

    2 args:
        - ins_id: string, sandbox / instance id
        - container_port: string, e.g. "8080" or "32000"
    3 return values:
        - host_ip: string
        - host_port: string
        - mask_request_host: optional unexpanded Host template

    On unrecoverable error this function calls ngx.exit() and does not return.
--]]
function _M.resolve_backend(ins_id, container_port, after_wake)
    local caller_host_ip = get_caller_host_ip()
    local cache = ngx.shared.local_cache
    local timeout = get_cache_timeout()

    local host_ip, host_port, mask_request_host
    if not after_wake then
        host_ip, host_port, mask_request_host =
            read_cached_backend(cache, ins_id, container_port, caller_host_ip, false)
        if host_ip then
            metrics.inc_route_cache("hit")
            return host_ip, host_port, mask_request_host
        end
        metrics.inc_route_cache("miss")
    end

    local metadata, err = load_sandbox_proxy_metadata(ins_id)
    if err then
        metrics.inc_redis_error()
        ngx.log(ngx.ERR, "LEVEL_ERROR||", err)
        if after_wake then
            return utils:respond_unavailable()
        end
        host_ip, host_port, mask_request_host =
            read_cached_backend(cache, ins_id, container_port, caller_host_ip, true)
        if host_ip then
            metrics.inc_route_cache("stale_hit")
            ngx.log(ngx.ERR, "LEVEL_WARN||",
                string.format("request %s serving instance %s from an expired cache entry: Redis unavailable",
                    ngx.var.http_x_cube_request_id, ins_id))
            return host_ip, host_port, mask_request_host
        end
        utils:respond_unavailable()
    end
    if not metadata then
        ngx.log(ngx.WARN, "LEVEL_WARN||",
            string.format("request %s using instance %s has no Redis route",
                ngx.var.http_x_cube_request_id, ins_id))
        return wake_or_not_found(ins_id, container_port, after_wake)
    end

    -- Fill path: mirror every metadata key (including every port's host-port
    -- mapping), so one fill refreshes the whole sandbox's route. The read gate
    -- then sees every served field present, which is the completeness signal.
    local metadata_map = {}
    local has_port_mapping = false
    for i = 1, #metadata, 2 do
        local k = metadata[i]
        local v = metadata[i + 1]
        metadata_map[k] = v
        if k:match("^%d+$") then
            has_port_mapping = true
        end
        cache:set(ins_id .. ":" .. k, v, timeout)
    end
    -- Optional fields must be re-written with encode_optional_cache_value so a
    -- missing Redis key becomes an explicit false negative-cache sentinel
    -- (ngx.shared.DICT returns nil for both "missing" and "evicted").
    local target_host_id = metadata_map["HostID"]
    local allow_public = metadata_map["AllowPublicTraffic"]
    local traffic_token = metadata_map["TrafficAccessToken"]
    local mask_request_host = metadata_map["MaskRequestHost"]
    cache:set(ins_id .. ":HostID", encode_optional_cache_value(target_host_id), timeout)
    cache:set(ins_id .. ":AllowPublicTraffic", encode_optional_cache_value(allow_public), timeout)
    cache:set(ins_id .. ":TrafficAccessToken", encode_optional_cache_value(traffic_token), timeout)
    cache:set(ins_id .. ":MaskRequestHost", encode_optional_cache_value(mask_request_host), timeout)

    -- Restrict Public Access: gate the request before exposing any backend
    -- info. Legacy entries written before this feature have no
    -- AllowPublicTraffic field, which evaluates as nil here and therefore
    -- skips enforcement (publicly reachable, the historical default).
    enforce_traffic_token(
        allow_public,
        traffic_token,
        ins_id)

    local target_host_ip = metadata_map["HostIP"]
    local target_sandbox_ip = metadata_map["SandboxIP"]
    local mapped_port = metadata_map[container_port]
    if utils:is_null(target_host_ip) then
        ngx.log(ngx.ERR, "LEVEL_WARN||",
            string.format("request %s using instance %s misses HostIP",
                ngx.var.http_x_cube_request_id, ins_id))
        utils:respond_not_found()
    end

    -- Pause and displacement remove every dial field at once, so a route that
    -- kept neither SandboxIP nor any port mapping has no address left. Answer
    -- it like a missing route: the E2B SDK reads only a 502 as "not running".
    -- Key off the whole route, not the requested port: a legacy route without
    -- SandboxIP that still maps other ports has an address, and the port it
    -- does not map is the ordinary "port is not open" case below.
    if utils:is_null(target_sandbox_ip) and not has_port_mapping then
        ngx.log(ngx.WARN, "LEVEL_WARN||",
            string.format("request %s using instance %s has no dial fields",
                ngx.var.http_x_cube_request_id, ins_id))
        return wake_or_not_found(ins_id, container_port, after_wake)
    end

    local resolved_host_ip = resolve_node_ip(cache, target_host_id, target_host_ip)

    if not utils:is_null(caller_host_ip) and caller_host_ip == resolved_host_ip then
        if utils:is_null(target_sandbox_ip) then
            ngx.log(ngx.ERR, "LEVEL_ERROR||",
                string.format("request %s instance %s on local host %s misses SandboxIP",
                    ngx.var.http_x_cube_request_id, ins_id, caller_host_ip))
            utils:respond_not_found()
        end
        host_ip = target_sandbox_ip
        host_port = container_port
    else
        host_ip = resolved_host_ip
        host_port = mapped_port
        if utils:is_null(host_port) then
            ngx.log(ngx.ERR, "LEVEL_ERROR||",
                string.format("request %s instance %s misses host port mapping for container_port %s",
                    ngx.var.http_x_cube_request_id, ins_id, container_port))
            utils:respond_port_not_open(ins_id, container_port)
        end
    end

    -- The serving backend is recomputed from the mirrored raw fields on the
    -- read path, so there is no separate resolved-backend key to write here.
    return host_ip, host_port, mask_request_host
end

return _M
