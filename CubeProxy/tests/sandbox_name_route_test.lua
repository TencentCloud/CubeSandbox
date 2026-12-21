-- Stable routing name resolution (issue #2005): a non-32-hex route slot is
-- resolved through the name→sandbox_id pointer (cube:v1:shared:sandbox:name)
-- before any proxy-hash probe, and a miss degrades to the same 502
-- "sandbox was not found" body as an unknown id, echoing the name.

package.path = "./lua/?.lua;" .. package.path

local cache = {}

function cache:get(key)
    return nil
end

function cache:set(key, value, _ttl)
    return true, nil, false
end

local response_body
local logs = {}

ngx = {
    ERR = "ERR",
    WARN = "WARN",
    var = {
        timeout_min = "500",
        timeout_max = "700",
        -- Caller runs on a different host than the sandbox, so the resolved
        -- backend is the mapped host port (HostIP / container port mapping).
        cube_proxy_host_ip = "10.0.0.9",
        server_addr = "10.0.0.9",
        http_x_cube_request_id = "test-request",
    },
    shared = {
        local_cache = cache,
    },
    ctx = {},
    header = {},
    log = function(level, ...)
        logs[#logs + 1] = { level = level, message = table.concat({ ... }) }
    end,
    say = function(body)
        response_body = body
    end,
    exit = function(status)
        error({ status = status }, 0)
    end,
    location = {
        capture = function(_uri, _opts)
            return { status = 502 }
        end,
    },
}

local NAME_TO_ID = {
    ["code-interpreter"] = "0123456789abcdef0123456789abcdef",
}

local name_gets = 0
package.loaded["redis_iresty"] = {
    new = function()
        return {
            get = function(_, key)
                local name = key:match("^cube:v1:shared:sandbox:name:(.+)$")
                if not name then
                    return nil, nil
                end
                name_gets = name_gets + 1
                return NAME_TO_ID[name], nil
            end,
            hgetall = function(_, key)
                local sandbox_id = key:match("([^:]+)$")
                if sandbox_id == "0123456789abcdef0123456789abcdef" then
                    return {
                        "HostIP", "10.0.0.1",
                        "SandboxIP", "192.168.0.10",
                        "AllowPublicTraffic", "true",
                        "3000", "23000",
                    }, nil
                end
                return {}, nil
            end,
        }
    end,
}

local backend = require "sandbox_backend"

local function expect_exit(status, body, fn)
    response_body = nil
    local ok, exit = pcall(fn)
    assert(not ok, "request must terminate through ngx.exit")
    assert(type(exit) == "table" and exit.status == status,
        "unexpected response status")
    assert(response_body == body, "unexpected response body")
end

-- A name with a healthy route resolves through the pointer and serves the
-- same backend the sandbox_id would.
local host_ip, host_port = backend.resolve_backend("code-interpreter", "3000")
assert(host_ip == "10.0.0.1", "name route must serve the target sandbox host")
assert(host_port == "23000", "name route must serve the mapped container port")
assert(name_gets == 1, "the name pointer must be consulted exactly once")

-- A name without any pointer answers the E2B-style 502 with the name echoed.
expect_exit(502,
    '{"sandboxId":"never-created","message":"The sandbox was not found","code":502}',
    function()
        backend.resolve_backend("never-created", "3000")
    end)
assert(name_gets == 2, "the unknown name must be looked up once more")

-- A name whose pointer went stale (sandbox destroyed without deleting it)
-- resolves to the dead id, whose absent route degrades to the same 502 -
-- never to a wrong backend. The id is 32-hex, so the wake path attempts a
-- capture; the mock answers 502 and the response echoes the resolved id.
NAME_TO_ID["stale-name"] = "dead0000dead0000dead0000dead0000"
expect_exit(502,
    '{"sandboxId":"dead0000dead0000dead0000dead0000","message":"The sandbox was not found","code":502}',
    function()
        backend.resolve_backend("stale-name", "3000")
    end)

-- Generated ids never hit the name-pointer path.
backend.resolve_backend("0123456789abcdef0123456789abcdef", "3000")
assert(name_gets == 3, "32-hex ids must not consult the name pointer")

print("sandbox_name_route_test: all assertions passed")
