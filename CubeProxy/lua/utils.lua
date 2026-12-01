local metrics = require "metrics"
local ok, new_tab = pcall(require, "table.new")
if not ok or type(new_tab) ~= "function" then
    new_tab = function(narr, nrec)
        return {}
    end
end

local _M = new_tab(0, 10)
_M._VERSION = '0.01'

-- HTTP status → gRPC status code (google.rpc.Code). Used on the plaintext
-- gRPC ingress so native clients get trailers instead of JSON over HTTP 4xx/5xx.
local GRPC_STATUS = {
    [400] = 3,  -- INVALID_ARGUMENT
    [403] = 7,  -- PERMISSION_DENIED
    [404] = 5,  -- NOT_FOUND
    [502] = 14, -- UNAVAILABLE
    [503] = 14, -- UNAVAILABLE
}

local GRPC_MESSAGE = {
    [400] = "bad request",
    [403] = "forbidden",
    [404] = "not found",
    [502] = "bad gateway",
    [503] = "unavailable",
}

-- E2B SDKs tell the two 502 cases apart by the substrings "was not found" and
-- "port is not open", on HTTP and gRPC alike. Keep the wording.
local SANDBOX_NOT_FOUND_MESSAGE = "The sandbox was not found"
local PORT_NOT_OPEN_MESSAGE = "The sandbox is running but port is not open"

--[[
    1 arg:
        - str: the string to check
    1 return value:
        - true if the string is null or empty, false otherwise
--]]
function _M.is_null(self, str)
    return str == nil or str == ""
end

-- True only on the dedicated plaintext gRPC server (:9090 sets
-- $cube_ingress_protocol = "grpc"). Do not key off Content-Type: a client
-- sending application/grpc to :80/:443 must stay on the HTTP error path —
-- those servers lack @grpc_lua_error / $cube_grpc_*.
function _M.is_grpc_request(self)
    return ngx.var.cube_ingress_protocol == "grpc"
end

--[[
    Terminates the request with a uniform client-facing error.

    HTTP ingress: JSON body + matching HTTP status (unchanged).
    gRPC ingress: HTTP 200 + Content-Type application/grpc + grpc-status /
    grpc-message headers (trailers when there is no response body), per
    gRPC over HTTP/2. Do not ngx.say a JSON body on the gRPC path — that
    breaks framing for native clients.

    2 args:
        - status: HTTP status code to exit with (also selects gRPC mapping)
        - body:   response body string (JSON); ignored on the gRPC path
        - grpc_message: optional; overrides the GRPC_MESSAGE text on the gRPC path
--]]
function _M.respond_with(self, status, body, grpc_message)
    metrics.finish_current_request(status)

    if self:is_grpc_request() then
        local gs = GRPC_STATUS[status] or 2 -- UNKNOWN
        local msg = grpc_message or GRPC_MESSAGE[status] or "unknown"
        ngx.var.cube_grpc_status = tostring(gs)
        -- Message is ASCII-only today; escape_uri keeps the trailer safe if
        -- future mappings introduce reserved characters.
        ngx.var.cube_grpc_message = ngx.escape_uri(msg)
        -- Prefer internal redirect over ngx.exit from rewrite: the latter
        -- produces a DATA END_STREAM without trailers that grpcio rejects.
        return ngx.exec("@grpc_lua_error")
    end

    ngx.status = status
    ngx.header["Content-Type"] = "application/json"
    ngx.say(body)
    ngx.exit(status)
end

-- Convenience wrappers for the error shapes the dataplane returns.
-- 400 = malformed request; 403 = traffic-token gate rejection
-- (deliberately distinct from the 502 that a missing sandbox returns,
-- to preserve E2B header/status compatibility for
-- restricted-public-access clients); 404 hides the cause of a broken
-- route; 503 hides the specific failing subsystem.
function _M.respond_bad_request(self)
    self:respond_with(400, '{"error":"bad request"}')
end

function _M.respond_forbidden(self)
    self:respond_with(403, '{"error":"forbidden"}')
end

function _M.respond_not_found(self)
    self:respond_with(404, '{"error":"not found"}')
end

function _M.respond_unavailable(self)
    self:respond_with(503, '{"error":"service unavailable"}')
end

-- The Host route accepts any id character but ".", so echo only plain ids into
-- the hand-built JSON below.
local function json_safe_sandbox_id(ins_id)
    if type(ins_id) == "string" and ins_id:match("^[%w_%-]+$") then
        return ins_id
    end
    return ""
end

-- Routing accepts any number of digits, so an out-of-range port reaches the
-- caller as a string that int64 formatting cannot represent (a 21-digit value
-- prints as -9223372036854775808). Echo 0 for anything outside 1-65535.
local function json_safe_port(port)
    local n = tonumber(port)
    if not n or n < 1 or n > 65535 or n % 1 ~= 0 then
        return 0
    end
    return n
end

-- E2B-shaped 502s. Unlike respond_not_found they reveal whether the sandbox
-- exists, which is accepted because sandbox ids are not guessable.
function _M.respond_sandbox_not_found(self, ins_id)
    self:respond_with(502, string.format(
        '{"sandboxId":"%s","message":"%s","code":502}',
        json_safe_sandbox_id(ins_id), SANDBOX_NOT_FOUND_MESSAGE),
        SANDBOX_NOT_FOUND_MESSAGE)
end

function _M.respond_port_not_open(self, ins_id, port)
    self:respond_with(502, string.format(
        '{"sandboxId":"%s","message":"%s","port":%d,"code":502}',
        json_safe_sandbox_id(ins_id), PORT_NOT_OPEN_MESSAGE, json_safe_port(port)),
        PORT_NOT_OPEN_MESSAGE)
end

return _M
