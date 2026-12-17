package.path = "./lua/?.lua;" .. package.path

local FakeDict = {}
FakeDict.__index = FakeDict
function FakeDict:new() return setmetatable({ data = {} }, self) end
function FakeDict:incr(k, v, init)
    self.data[k] = (self.data[k] or init or 0) + v
    return self.data[k]
end
function FakeDict:get(k) return self.data[k] end
function FakeDict:get_keys()
    local keys = {}
    for k in pairs(self.data) do table.insert(keys, k) end
    return keys
end

_G.ngx = { shared = { egress_metrics = FakeDict:new() } }

local metrics = require "metrics"
metrics.record_request("http", 200, "200")
-- Local 5xx (no upstream contacted) must count as a 5xx request, not an upstream error.
metrics.record_request("https", 500, nil)
metrics.record_request("https", 502, "502")
metrics.record_request("http", 504, "502, 504")
metrics.inc_policy_denied("no_rule_match")
metrics.inc_tls_sign_error()

local body = metrics.render_prometheus()
assert(body:find('cube_egress_requests_total{scheme="http",status_class="2xx"} 1', 1, true), body)
assert(body:find('cube_egress_requests_total{scheme="http",status_class="5xx"} 1', 1, true), body)
assert(body:find('cube_egress_requests_total{scheme="https",status_class="5xx"} 2', 1, true), body)
assert(body:find('cube_egress_policy_denied_total{reason="no_rule_match"} 1', 1, true), body)
assert(body:find('cube_egress_tls_sign_errors_total 1', 1, true), body)
assert(body:find('cube_egress_upstream_errors_total 2', 1, true), body)

print("cube-egress metrics_test.lua PASS")
