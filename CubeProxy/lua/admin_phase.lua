-- The admin listener is separate from sandbox ingress. Both supported routes
-- honor the admin token configured on that listener.
local cjson = require "cjson.safe"
local backend_cache = require "backend_cache"

local function reply(status, body)
    ngx.status = status
    ngx.header["Content-Type"] = "application/json"
    ngx.print(cjson.encode(body))
    return ngx.exit(status)
end

local function reply_error(status, msg)
    return reply(status, { error = msg })
end

local expected = os.getenv("CUBE_PROXY_ADMIN_TOKEN")
if not expected or expected == "" then
    expected = ngx.var.cube_admin_token
end
if expected and expected ~= "" and ngx.var.http_x_cube_admin_token ~= expected then
    return reply_error(ngx.HTTP_FORBIDDEN, "admin token mismatch")
end

local uri = ngx.var.uri
local method = ngx.req.get_method()
if uri == "/admin/healthz" and method == "GET" then
    local cache = ngx.shared.local_cache
    return reply(ngx.HTTP_OK, {
        ok = true,
        heartbeat_last_pushed_ms = cache and cache:get("cube_proxy_heartbeat_last_pushed_ms"),
    })
end

if uri == "/admin/backend_cache/delete" and method == "POST" then
    ngx.req.read_body()
    local raw = ngx.req.get_body_data()
    if not raw or raw == "" then
        return reply_error(ngx.HTTP_BAD_REQUEST, "empty body")
    end
    local obj, err = cjson.decode(raw)
    if err then
        return reply_error(ngx.HTTP_BAD_REQUEST, "invalid json: " .. tostring(err))
    end
    if type(obj) ~= "table" or type(obj.sandbox_id) ~= "string" or obj.sandbox_id == "" then
        return reply_error(ngx.HTTP_BAD_REQUEST, 'field "sandbox_id" must be a non-empty string')
    end
    return reply(ngx.HTTP_OK, { ok = true, deleted = backend_cache.invalidate_sandbox(obj.sandbox_id) })
end

return reply_error(ngx.HTTP_NOT_FOUND, "unknown admin route")
