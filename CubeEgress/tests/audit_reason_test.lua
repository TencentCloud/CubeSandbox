package.path = "./lua/?.lua;" .. package.path

local encoded

package.preload["cjson.safe"] = function()
    local function encode_value(v)
        local tv = type(v)
        if v == nil then
            return "null"
        end
        if tv == "boolean" or tv == "number" then
            return tostring(v)
        end
        if tv == "string" then
            return string.format("%q", v)
        end
        if tv ~= "table" then
            return "null"
        end
        local n = #v
        if n > 0 then
            local parts = {}
            for i = 1, n do
                parts[i] = encode_value(v[i])
            end
            return "[" .. table.concat(parts, ",") .. "]"
        end
        local parts = {}
        for k, val in pairs(v) do
            parts[#parts + 1] = string.format("%q", tostring(k)) .. ":" .. encode_value(val)
        end
        table.sort(parts)
        return "{" .. table.concat(parts, ",") .. "}"
    end
    return {
        encode = function(v)
            encoded = v
            return encode_value(v)
        end,
        decode = function()
            return nil
        end,
    }
end

package.preload["redactor"] = function()
    return {
        redact_headers = function(h)
            return h
        end,
    }
end

local tmp = os.tmpname()
_G.ngx = {
    var = {
        time_iso8601 = "2026-12-29T21:12:00+08:00",
        request_time = "0.01",
        server_port = "443",
        request_length = "10",
        bytes_sent = "20",
        status = "200",
        remote_addr = "192.168.1.8",
        server_addr = "10.99.1.1",
        ssl_server_name = "b.vip.com",
        ssl_cipher = "TLS_AES_128_GCM_SHA256",
        ssl_protocol = "TLSv1.3",
        request_method = "GET",
        cube_audit_host = "b.vip.com",
        request_uri = "/",
        connection = "42",
        connection_requests = "1",
        upstream_bytes_received = "20",
    },
    ctx = {
        cube_decision = {
            allow = true,
            reason = "l3_fallback",
            policy_id = "shared",
        },
    },
    req = {
        get_headers = function()
            return {}
        end,
    },
    log = function() end,
    ERR = 1,
}

local audit = require "audit"
audit.bootstrap({ file_path = tmp })
audit.write_one()

assert(encoded ~= nil, "audit.write_one did not encode a record")
assert(encoded.policy ~= nil, "audit record missing policy block")
assert(encoded.policy.decision == "allow")
assert(encoded.policy.matched_rule == nil)
assert(encoded.policy.reason == "l3_fallback",
    "L3 fallback allow must emit policy.reason=l3_fallback")

os.remove(tmp)
print("cube-egress audit_reason_test.lua PASS")
