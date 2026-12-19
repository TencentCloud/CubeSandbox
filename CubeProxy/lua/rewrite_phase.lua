local metrics = require "metrics"
local utils = require "utils"
local sb = require "sandbox_backend"
local request_host = require "request_host"
local trace = require "trace"

trace.start("host")

-- envd's token-exempt bootstrap route is /init; normalize the decoded URI
-- into path segments so trailing slashes, duplicate slashes and dot
-- segments cannot spell around the exact reserved path.
local function is_envd_internal_path(path)
    local parts = {}
    for seg in tostring(path or ""):gmatch("[^/]+") do
        if seg == "." then
        elseif seg == ".." then
            if #parts > 0 then table.remove(parts) end
        else
            parts[#parts + 1] = seg
        end
    end
    return #parts == 1 and parts[1] == "init"
end

-- Parse Host: <container_port>-<sandbox_id>.<domain> e.g. 49983-7c8fbcd45ffe450fb8f7fb223ad45507.cube.app
-- Returns container_port, ins_id (sandbox / instance id), or nil, nil on failure.
local function parse_port_and_instance_from_host(host)
    if utils:is_null(host) then
        return nil, nil
    end
    local hostname = host:match("^([^%:]+)")
    if utils:is_null(hostname) then
        hostname = host
    end
    local container_port, ins_id = hostname:match("^(%d+)%-([^%.]+)")
    if not container_port or not ins_id or ins_id == "" then
        return nil, nil
    end
    return container_port, ins_id
end

-- E2B header routing (official SDKs): E2b-Sandbox-Id is required,
-- E2b-Sandbox-Port defaults to the envd port.
local function parse_port_and_instance_from_headers()
    local ins_id = ngx.var.http_e2b_sandbox_id
    if utils:is_null(ins_id) or not ins_id:match("^[%w_%-]+$") then
        return nil, nil
    end
    local container_port = ngx.var.http_e2b_sandbox_port
    if utils:is_null(container_port) then
        container_port = tostring(request_host.ENVD_PORT)
    elseif not container_port:match("^%d+$") then
        return nil, nil
    end
    return container_port, ins_id
end

-- Host routing wins; headers are the fallback for fixed-address (IP:port) access.
local container_port, ins_id = parse_port_and_instance_from_host(ngx.var.http_host)
if not container_port or not ins_id then
    container_port, ins_id = parse_port_and_instance_from_headers()
end
if not container_port or not ins_id then
    ngx.log(ngx.ERR, "LEVEL_WARN||",
        string.format("request %s carries no routing attributes in Host or E2b-Sandbox-* headers: host=%s sandbox_id=%s",
            tostring(ngx.var.http_x_cube_request_id), tostring(ngx.var.http_host), tostring(ngx.var.http_e2b_sandbox_id)))
    utils:respond_bad_request()
end

metrics.start_current_request()
-- Keep $ins_id populated so named gRPC error locations (which clear ngx.ctx)
-- can still attach cube.sandbox_id to the finished span.
ngx.var.ins_id = ins_id
trace.set_sandbox_id(ins_id)

-- envd control routes are reserved for the host-side runtime, which reaches
-- envd directly at the sandbox IP. /init is envd's bootstrap endpoint, exempt
-- from envd's own access-token check, so serving it through the proxy would
-- let any caller re-initialize the guest. Refuse before backend resolution;
-- E2B answers these with 404 so the reply leaks nothing about whether the
-- sandbox exists. The segment normalization covers /init/, //init and
-- dot-segment spellings; keep this helper in sync if envd adds reserved routes.
if tonumber(container_port) == request_host.ENVD_PORT and is_envd_internal_path(ngx.var.uri) then
    ngx.log(ngx.WARN, "LEVEL_WARN||",
        string.format("request %s refused internal envd route: sandbox %s path %s",
            tostring(ngx.var.http_x_cube_request_id), ins_id, ngx.var.uri))
    utils:respond_not_found()
end

local host_ip, host_port, mask_request_host = sb.resolve_backend(ins_id, container_port)
ngx.var.backend_ip = host_ip
ngx.var.backend_port = host_port
request_host.apply(mask_request_host, container_port)
