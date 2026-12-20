-- CubeSandbox cube-egress — Prometheus metrics stored in shared dict egress_metrics.

local _M = {}

local function dict()
    return ngx and ngx.shared and ngx.shared.egress_metrics
end

local function incr(key)
    local d = dict()
    if not d then
        return
    end
    d:incr(key, 1, 0)
end

local function escape_label(v)
    v = tostring(v or "")
    v = v:gsub("\\", "\\\\"):gsub("\n", "\\n"):gsub('"', '\\"')
    return v
end

local function status_class(status)
    local code = tonumber(status) or 0
    if code >= 200 and code < 300 then return "2xx" end
    if code >= 300 and code < 400 then return "3xx" end
    if code >= 400 and code < 500 then return "4xx" end
    if code >= 500 and code < 600 then return "5xx" end
    return "other"
end

function _M.record_request(scheme, status, upstream_status)
    local sc = status_class(status)
    local sch = (scheme == "https") and "https" or "http"
    incr("req|" .. sch .. "|" .. sc)
    if upstream_status ~= nil and tostring(upstream_status):match("5%d%d") then
        incr("upstream_errors")
    end
end

function _M.inc_policy_denied(reason)
    incr("denied|" .. tostring(reason or "unknown"))
end

function _M.inc_tls_sign_error()
    incr("tls_sign_errors")
end

function _M.render_prometheus()
    local d = dict()
    local out = {
        "# HELP cube_egress_requests_total Total HTTP/HTTPS requests handled by CubeEgress",
        "# TYPE cube_egress_requests_total counter",
    }
    local keys = d and d:get_keys(0) or {}
    table.sort(keys)

    for _, k in ipairs(keys) do
        local sch, sc = k:match("^req|([^|]+)|([^|]+)$")
        if sch then
            table.insert(out, string.format(
                'cube_egress_requests_total{scheme="%s",status_class="%s"} %s',
                escape_label(sch), escape_label(sc), tostring(d:get(k) or 0)))
        end
    end

    table.insert(out, "# HELP cube_egress_policy_denied_total Total requests denied by CubeEgress policy")
    table.insert(out, "# TYPE cube_egress_policy_denied_total counter")
    for _, k in ipairs(keys) do
        local reason = k:match("^denied|(.+)$")
        if reason then
            table.insert(out, string.format(
                'cube_egress_policy_denied_total{reason="%s"} %s',
                escape_label(reason), tostring(d:get(k) or 0)))
        end
    end

    table.insert(out, "# HELP cube_egress_tls_sign_errors_total Total TLS leaf certificate signing failures")
    table.insert(out, "# TYPE cube_egress_tls_sign_errors_total counter")
    table.insert(out, "cube_egress_tls_sign_errors_total " .. tostring((d and d:get("tls_sign_errors")) or 0))

    table.insert(out, "# HELP cube_egress_upstream_errors_total Total 5xx upstream errors in CubeEgress")
    table.insert(out, "# TYPE cube_egress_upstream_errors_total counter")
    table.insert(out, "cube_egress_upstream_errors_total " .. tostring((d and d:get("upstream_errors")) or 0))

    return table.concat(out, "\n") .. "\n"
end

return _M
