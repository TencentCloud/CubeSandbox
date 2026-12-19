-- Executed by websocket_test.sh against two real workers. The HTTPS upstream
-- accepts no PROXY header and presents its own certificate.
local http = require "resty.http"
local json = require "cjson.safe"
local endpoint = "/policies/127.0.0.1"
local function admin(method, path, body, status)
    local client = http.new()
    client:set_timeout(3000)
    local res = assert(client:request_uri("http://127.0.0.1:9091/admin/v1" .. path, {
        method = method, body = body and assert(json.encode(body)),
        headers = {["Content-Type"] = "application/json"},
    }))
    assert(res.status == (status or 200), method .. ": " .. res.status .. " " .. res.body)
    return json.decode(res.body)
end

local function connect(name)
    local s = ngx.socket.tcp()
    s:settimeout(1500)
    assert(s:connect("127.0.0.1", 8443))
    assert(s:sslhandshake(false, name, true))
    return s
end

local function closed(s)
    local data, err = s:receive(1)
    assert(not data and err == "closed", "expected idle socket close: " .. tostring(err or data))
end

assert(admin("GET", "/health").bootstrap_status == "ready")
assert(admin("GET", "/ready").status == "ready")
local p = {
    policy_id = "websocket-test", revision = 1, digest = "one",
    rules = {},
    allow_out_domains = {
        {scheme = "https", port = 8443, domain = "keep.test"},
        {scheme = "https", port = 8443, domain = "drop.test"},
    },
}
admin("PUT", endpoint, p)
local keep = connect("keep.test")
local idle = connect("keep.test")
local drop = {}
for i = 1, 8 do drop[i] = connect("drop.test") end
p.revision, p.digest = 2, "two"
p.rules[1] = {id = "inspect", match = {scheme = "https", port = 8443, host = "drop.test"},
              action = {allow = true}}
admin("PUT", endpoint, p)
for _, s in ipairs(drop) do closed(s) end
assert(keep:send("GET /probe HTTP/1.1\r\nHost: keep.test\r\n\r\n"))
assert(assert(keep:receive("*l")):find("204"))
keep:close()
admin("PUT", endpoint, p)
local v = admin("GET", endpoint)
assert(v.policy_id == p.policy_id and v.stream_policy_id == p.policy_id)
assert(v.revision == 2 and v.stream_revision == 2 and v.digest == "two" and v.stream_digest == "two")
p.digest = "conflict"
admin("PUT", endpoint, p, 409)
p.revision = 1
admin("PUT", endpoint, p, 409)
admin("DELETE", endpoint .. "?policy_id=websocket-test&revision=1", nil, 409)
admin("DELETE", endpoint .. "?policy_id=other&revision=2", nil, 409)
admin("DELETE", endpoint .. "?policy_id=websocket-test&revision=2")
closed(idle)
admin("GET", endpoint, nil, 404)
admin("PUT", endpoint, p, 409)

-- IP reuse: a delayed delete for the old sandbox cannot affect its successor.
p.policy_id, p.revision, p.digest = "next", 1797528212345, "three"
admin("PUT", endpoint, p)
admin("DELETE", endpoint .. "?policy_id=websocket-test&revision=2", nil, 409)
local next_status = admin("GET", endpoint)
assert(next_status.revision == p.revision and next_status.stream_revision == p.revision)
connect("keep.test"):close()
print("stream: passthrough, idle revocation, unaffected peers and revision fences passed")
