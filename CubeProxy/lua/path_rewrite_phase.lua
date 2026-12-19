-- Path-based sandbox routing. Accepts URIs shaped as:
--     /sandbox/<sandbox-id>/<container-port>(/<rest>)?
-- and rewrites the upstream URI to "/<rest>" (preserving the query string),
-- then resolves the same Redis-backed backend metadata used by host-mode
-- routing in rewrite_phase.lua.

local metrics = require "metrics"
local utils = require "utils"
local sb = require "sandbox_backend"
local request_host = require "request_host"
local trace = require "trace"

trace.start("path")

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

local uri = ngx.var.uri or ""
local ins_id, container_port, rest = uri:match("^/sandbox/([%w_%-]+)/(%d+)(/?.*)$")
if not ins_id or not container_port then
    ngx.log(ngx.ERR, "LEVEL_WARN||",
        string.format("request %s invalid path for sandbox/<id>/<port> parse: %s",
            ngx.var.http_x_cube_request_id, uri))
    utils:respond_bad_request()
end

metrics.start_current_request()

if rest == nil or rest == "" then
    rest = "/"
end

-- Expose parsed values so proxy_redirect / proxy_cookie_path in nginx.conf
-- can rewrite Location headers and cookie Path values back into the
-- /sandbox/<id>/<port>/ prefix on the response side.
ngx.var.ins_id = ins_id
trace.set_sandbox_id(ins_id)
ngx.var.container_port = container_port

-- Strip the /sandbox/<id>/<port> prefix from the upstream URI. The second
-- argument is false so nginx does NOT trigger an internal redirect, letting
-- the remaining phases (balancer / header_filter / log) of this location
-- continue to run as configured.
ngx.req.set_uri(rest, false)

-- envd control routes are reserved for the host-side runtime; /init is also
-- envd's bootstrap endpoint, exempt from envd's own access-token check.
-- Same contract as host-mode routing in rewrite_phase.lua: refuse with 404
-- before backend resolution. Normalize the stripped rest path into segments
-- so /init/, //init and dot-segment spellings are all refused.
if tonumber(container_port) == request_host.ENVD_PORT and is_envd_internal_path(rest) then
    ngx.log(ngx.WARN, "LEVEL_WARN||",
        string.format("request %s refused internal envd route: sandbox %s path %s",
            tostring(ngx.var.http_x_cube_request_id), ins_id, rest))
    utils:respond_not_found()
end

local host_ip, host_port, mask_request_host = sb.resolve_backend(ins_id, container_port)
ngx.var.backend_ip = host_ip
ngx.var.backend_port = host_port
request_host.apply(mask_request_host, container_port)
