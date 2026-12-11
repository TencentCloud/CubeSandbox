package.path = "./lua/?.lua;" .. package.path

local function assert_eq(actual, expected, msg)
    if actual ~= expected then
        error((msg or "assert_eq failed") .. ": expected=" .. tostring(expected) .. " actual=" .. tostring(actual), 2)
    end
end

local FakeDict = {}
FakeDict.__index = FakeDict

function FakeDict:new()
    return setmetatable({ data = {} }, self)
end

function FakeDict:incr(key, value, init)
    if self.data[key] == nil then
        self.data[key] = init or 0
    end
    self.data[key] = self.data[key] + value
    return self.data[key]
end

function FakeDict:get(key)
    return self.data[key]
end

function FakeDict:get_keys()
    local keys = {}
    for k, _ in pairs(self.data) do
        table.insert(keys, k)
    end
    table.sort(keys)
    return keys
end

_G.ngx = {
    var = {},
    shared = { cube_proxy_metrics = FakeDict:new() },
    now = function() return 1000.0 end,
    HTTP_OK = 200,
    status = 200,
    header = {},
    print = function(_) end,
    exit = function(_) end,
    log = function(...) end,
    WARN = "WARN",
}

local metrics = require "metrics"

-- Metrics are opt-in (off unless CUBE_PROXY_METRICS_ENABLE is truthy). Stub
-- os.getenv so the collection assertions below run with the feature enabled;
-- the toggle-specific cases at the end flip it on and off deterministically.
local real_getenv = os.getenv
local fake_env = {}
os.getenv = function(name)
    if fake_env[name] ~= nil then
        return fake_env[name]
    end
    return real_getenv(name)
end

local function set_metrics_enable(value)
    fake_env["CUBE_PROXY_METRICS_ENABLE"] = value
    metrics._reset_enabled_cache()
end

set_metrics_enable("1")

assert_eq(metrics.route_from_uri("/process.Process/Start"), "sandbox_exec", "process start route")
assert_eq(metrics.route_from_uri("/process.Process/Connect"), "sandbox_exec", "process connect route")
assert_eq(metrics.route_from_uri("/sandbox/sb-1/49983/process.Process/Start"), "sandbox_exec", "path process route")
assert_eq(metrics.route_from_uri("/files"), "sandbox_files", "files route")
assert_eq(metrics.route_from_uri("/sandbox/sb-1/49983/files"), "sandbox_files", "path files route")
assert_eq(metrics.route_from_uri("/unknown"), nil, "unknown route skipped")
assert_eq(metrics.normalize_method("GET"), "GET", "GET method")
assert_eq(metrics.normalize_method("POST"), "POST", "POST method")
assert_eq(metrics.normalize_method("DELETE"), nil, "unsupported method skipped")
assert_eq(metrics.result_from_status(200), "success", "200 success")
assert_eq(metrics.result_from_status(302), "success", "302 success")
assert_eq(metrics.result_from_status(404), "fail", "404 fail")
assert_eq(metrics.result_from_status(503), "fail", "503 fail")

-- A long-running stream: the request lasts 600s, but the sandbox started
-- responding after 0.12s. Only the latter is recorded in the histogram.
ngx.var.uri = "/process.Process/Start"
ngx.var.request_method = "POST"
ngx.status = 200
ngx.var.request_time = "600.000"
ngx.var.upstream_header_time = "0.120"
metrics.start_current_request()
metrics.finish_current_request()

ngx.var.uri = "/files"
ngx.var.request_method = "GET"
ngx.status = 503
ngx.var.upstream_header_time = "0.900"
metrics.start_current_request()

local in_flight_body = metrics.render_prometheus()
assert(in_flight_body:find('cube_proxy_inflight_requests{route="sandbox_files"} 1', 1, true), in_flight_body)

metrics.finish_current_request()

ngx.var.uri = "/untracked"
ngx.var.request_method = "POST"
ngx.status = 200
ngx.var.upstream_header_time = "0.010"
metrics.start_current_request()
metrics.finish_current_request()

ngx.var.cube_proxy_metrics_route = ""
ngx.var.uri = "/files"
ngx.var.request_method = "GET"
ngx.status = 400
ngx.var.upstream_header_time = nil
metrics.finish_current_request(400)

local rejected_before_start_body = metrics.render_prometheus()
assert(rejected_before_start_body:find(
    'cube_proxy_inflight_requests{route="sandbox_files"} 0',
    1,
    true
), rejected_before_start_body)
assert(rejected_before_start_body:find(
    'cube_proxy_request_total{method="GET",result="fail",route="sandbox_files"} 1',
    1,
    true
), rejected_before_start_body)
assert(not rejected_before_start_body:find(
    'cube_proxy_upstream_response_seconds_count{method="GET",result="fail",route="sandbox_files"} 2',
    1,
    true
), rejected_before_start_body)
assert(rejected_before_start_body:find(
    'cube_proxy_upstream_response_seconds_sum{method="GET",result="fail",route="sandbox_files"} 0.9',
    1,
    true
), rejected_before_start_body)

ngx.var.uri = "/files"
ngx.var.request_method = "DELETE"
ngx.status = 200
ngx.var.upstream_header_time = "0.010"
metrics.start_current_request()
local unsupported_method_body = metrics.render_prometheus()
assert(unsupported_method_body:find('cube_proxy_inflight_requests{route="sandbox_files"} 1', 1, true), unsupported_method_body)
metrics.finish_current_request()

local body = metrics.render_prometheus()
assert(body:find('cube_proxy_request_total{method="POST",result="success",route="sandbox_exec"} 1', 1, true), body)
assert(body:find('cube_proxy_request_total{method="GET",result="fail",route="sandbox_files"} 1', 1, true), body)
assert(body:find('cube_proxy_inflight_requests{route="sandbox_exec"} 0', 1, true), body)
assert(body:find('cube_proxy_inflight_requests{route="sandbox_files"} 0', 1, true), body)
assert(body:find('cube_proxy_upstream_response_seconds_bucket{le="0.128",method="POST",result="success",route="sandbox_exec"} 1', 1, true), body)
assert(body:find('cube_proxy_upstream_response_seconds_sum{method="POST",result="success",route="sandbox_exec"} 0.12', 1, true), body)
assert(body:find('cube_proxy_upstream_response_seconds_count{method="GET",result="fail",route="sandbox_files"} 1', 1, true), body)
assert(not body:find('method="DELETE"', 1, true), body)
assert(body:find("# HELP cube_proxy_request_total", 1, true), body)
assert(body:find("# TYPE cube_proxy_request_total counter", 1, true), body)
assert(body:find("# HELP cube_proxy_inflight_requests", 1, true), body)
assert(body:find("# TYPE cube_proxy_inflight_requests gauge", 1, true), body)
assert(body:find("# HELP cube_proxy_upstream_response_seconds", 1, true), body)
assert(body:find("# TYPE cube_proxy_upstream_response_seconds histogram", 1, true), body)
assert(not body:find("request_duration", 1, true), body)

-- $upstream_header_time parsing.
assert_eq(metrics.upstream_seconds(nil), nil, "no upstream")
assert_eq(metrics.upstream_seconds(""), nil, "empty upstream")
assert_eq(metrics.upstream_seconds("-"), nil, "no response headers")
assert_eq(metrics.upstream_seconds("0.125"), 0.125, "single attempt")
assert_eq(metrics.upstream_seconds("0.25, 0.5"), 0.75, "retries are summed")
assert_eq(metrics.upstream_seconds("0.25 : 0.5"), 0.75, "internal redirects are summed")
assert_eq(metrics.upstream_seconds("-, 0.5"), 0.5, "attempt without headers is skipped")

-- Responses CubeProxy generates itself (e.g. 502 for an unknown sandbox) never
-- reach a sandbox: they are counted in the total but kept out of the histogram.
_G.ngx.shared.cube_proxy_metrics = FakeDict:new()
ngx.var.uri = "/files"
ngx.var.request_method = "GET"
ngx.status = 404
ngx.var.upstream_header_time = nil
metrics.start_current_request()
metrics.finish_current_request(404)
local local_response_body = metrics.render_prometheus()
assert(local_response_body:find(
    'cube_proxy_request_total{method="GET",result="fail",route="sandbox_files"} 1',
    1,
    true
), local_response_body)
assert(local_response_body:find('cube_proxy_inflight_requests{route="sandbox_files"} 0', 1, true), local_response_body)
assert(not local_response_body:find("cube_proxy_upstream_response_seconds_count{", 1, true), local_response_body)

-- ── Feature toggle (CUBE_PROXY_METRICS_ENABLE) ───────────────────────────────
-- Metrics are opt-in: disabled unless explicitly turned on.

-- Disabled when unset (default).
set_metrics_enable(nil)
assert_eq(metrics.enabled(), false, "metrics disabled by default when unset")

-- Disabled for an empty value.
set_metrics_enable("")
assert_eq(metrics.enabled(), false, "metrics disabled for empty value")

-- Only truthy spellings enable the feature.
for _, v in ipairs({ "1", "on", "true", "yes", "ON", "True" }) do
    set_metrics_enable(v)
    assert_eq(metrics.enabled(), true, "metrics enabled for value " .. v)
end

-- Any other value leaves it disabled.
for _, v in ipairs({ "0", "off", "false", "no", "2", "enable" }) do
    set_metrics_enable(v)
    assert_eq(metrics.enabled(), false, "metrics disabled for value " .. v)
end

-- When disabled, the data-plane hooks (start/finish) are no-ops and record
-- nothing. The /metrics endpoint itself is not reachable when disabled because
-- start.sh omits the whole metrics server block, so render is not exercised here.
set_metrics_enable("0")
_G.ngx.shared.cube_proxy_metrics = FakeDict:new()
ngx.ctx = {}
ngx.var.uri = "/process.Process/Start"
ngx.var.request_method = "POST"
ngx.status = 200
ngx.var.upstream_header_time = "0.120"
assert_eq(metrics.start_current_request(), false, "start is a no-op when disabled")
metrics.finish_current_request()
assert_eq(next(_G.ngx.shared.cube_proxy_metrics.data), nil, "no samples recorded when disabled")

-- Re-enable and confirm the de-dup marker guard holds (bot finding): a second
-- finish on the same request must not double-count. ngx.ctx carries the marker.
set_metrics_enable("1")
_G.ngx.shared.cube_proxy_metrics = FakeDict:new()
ngx.ctx = {}
ngx.var.cube_proxy_metrics_route = ""
ngx.var.uri = "/files"
ngx.var.request_method = "GET"
ngx.status = 200
ngx.var.upstream_header_time = "0.050"
metrics.start_current_request()
metrics.finish_current_request()
metrics.finish_current_request() -- second call must be a no-op via ngx.ctx marker
local dedup_body = metrics.render_prometheus()
assert(dedup_body:find(
    'cube_proxy_upstream_response_seconds_count{method="GET",result="success",route="sandbox_files"} 1',
    1,
    true
), dedup_body)

metrics.inc_route_cache("hit")
metrics.inc_route_cache("miss")
metrics.inc_route_cache("stale_hit")
metrics.inc_redis_error()
local extra_body = metrics.render_prometheus()
assert(extra_body:find('cube_proxy_route_cache_total{result="hit"} 1', 1, true), extra_body)
assert(extra_body:find('cube_proxy_route_cache_total{result="miss"} 1', 1, true), extra_body)
assert(extra_body:find('cube_proxy_route_cache_total{result="stale_hit"} 1', 1, true), extra_body)
assert(extra_body:find('cube_proxy_redis_errors_total 1', 1, true), extra_body)

os.getenv = real_getenv
metrics._reset_enabled_cache()

print("metrics_test.lua PASS")
