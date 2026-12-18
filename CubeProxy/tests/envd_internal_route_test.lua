package.path = "./lua/?.lua;" .. package.path

-- Internal envd routes never resolve a backend through the proxy.
--
-- /init is envd's bootstrap endpoint: the host-side runtime reaches envd
-- directly at the sandbox IP, and envd itself exempts /init from its access
-- token check. A request for it that arrives through the proxy therefore has
-- no legitimate sender, and serving it would let any caller re-initialize
-- the guest. Both routing entry points refuse it before backend resolution,
-- answering E2B's 404 so the reply leaks nothing about the sandbox.

local resolved = {}
local response_body

package.loaded["sandbox_backend"] = {
    resolve_backend = function(ins_id, container_port)
        resolved[#resolved + 1] = { ins_id = ins_id, container_port = container_port }
        return "192.168.0.10", "30000", nil
    end,
}
package.loaded["request_host"] = {
    ENVD_PORT = 49983, -- mirrors lua/request_host.lua
    render = function(mask, container_port, original_host)
        return original_host, false, nil
    end,
    apply = function(_mask, _container_port) end,
}

ngx = {
    ERR = "ERR",
    WARN = "WARN",
    var = {},
    header = {},
    status = 0,
    req = { set_uri = function(_uri, _skip_redirect) end },
    log = function() end,
    say = function(body)
        response_body = body
    end,
    exit = function(status)
        error({ status = status }, 0)
    end,
}

local function run(case)
    resolved = {}
    response_body = nil
    ngx.var = {
        http_x_cube_request_id = "test-request",
        uri = case.uri,
        http_host = case.host,
        http_e2b_sandbox_id = case.sandbox_id,
        http_e2b_sandbox_port = case.sandbox_port,
    }
    if case.path_mode then
        -- path_rewrite_phase consumes the raw URI before normalizing it.
        ngx.var.uri = case.raw_uri
    end
    return pcall(dofile, case.script)
end

local function expect_not_found(case, message)
    local ok, err = run(case)
    assert(not ok, message .. ": request must terminate through ngx.exit")
    assert(type(err) == "table" and err.status == 404,
        message .. ": unexpected response status: " .. tostring(type(err) == "table" and err.status or err))
    assert(response_body == '{"error":"not found"}',
        message .. ": unexpected response body: " .. tostring(response_body))
    assert(#resolved == 0, message .. ": backend must not be resolved")
end

local function expect_forwarded(case, message)
    local ok, err = run(case)
    assert(ok, message .. ": phase script raised: " .. tostring(err))
    assert(#resolved == 1, message .. ": backend must be resolved exactly once")
end

-- Host-based routing: 49983-<id> host plus /init is refused before lookup.
expect_not_found(
    { script = "lua/rewrite_phase.lua", uri = "/init",
      host = "49983-7c8fbcd45ffe450fb8f7fb223ad45507.cube.app" },
    "host route /init refused")

-- Trailing slashes and redundant/dot segments normalize to the same reserved
-- path and must be refused as well.
expect_not_found(
    { script = "lua/rewrite_phase.lua", uri = "/init/",
      host = "49983-7c8fbcd45ffe450fb8f7fb223ad45507.cube.app" },
    "host route /init/ refused")
expect_not_found(
    { script = "lua/rewrite_phase.lua", uri = "/x/.././init/",
      host = "49983-7c8fbcd45ffe450fb8f7fb223ad45507.cube.app" },
    "host route dot-segment /init refused")

-- nginx normalizes //init to /init in $uri, so this spelling is covered too.
expect_not_found(
    { script = "lua/rewrite_phase.lua", uri = "/init",
      host = "10.0.0.1", sandbox_id = "7c8fbcd", sandbox_port = "49983" },
    "header route /init refused")

-- Other envd data-plane paths still resolve.
expect_forwarded(
    { script = "lua/rewrite_phase.lua", uri = "/process.Process/Start",
      host = "49983-7c8fbcd45ffe450fb8f7fb223ad45507.cube.app" },
    "host route envd data path forwarded")

-- A /init request for a non-envd port is not the envd bootstrap: it routes
-- to the user service on that port as before.
expect_forwarded(
    { script = "lua/rewrite_phase.lua", uri = "/init",
      host = "3000-7c8fbcd45ffe450fb8f7fb223ad45507.cube.app" },
    "non-envd port /init forwarded")

-- Path-based routing: the prefix is stripped first, then the same rule
-- applies to the remaining path.
expect_not_found(
    { script = "lua/path_rewrite_phase.lua", path_mode = true,
      raw_uri = "/sandbox/7c8fbcd45ffe450fb8f7fb223ad45507/49983/init",
      host = "10.0.0.1" },
    "path route /init refused")

expect_not_found(
    { script = "lua/path_rewrite_phase.lua", path_mode = true,
      raw_uri = "/sandbox/7c8fbcd45ffe450fb8f7fb223ad45507/49983/init/",
      host = "10.0.0.1" },
    "path route /init/ refused")

expect_not_found(
    { script = "lua/path_rewrite_phase.lua", path_mode = true,
      raw_uri = "/sandbox/7c8fbcd45ffe450fb8f7fb223ad45507/49983/x/../init",
      host = "10.0.0.1" },
    "path route dot-segment /init refused")

expect_forwarded(
    { script = "lua/path_rewrite_phase.lua", path_mode = true,
      raw_uri = "/sandbox/7c8fbcd45ffe450fb8f7fb223ad45507/49983/process.Process/Start",
      host = "10.0.0.1" },
    "path route envd data path forwarded")

expect_forwarded(
    { script = "lua/path_rewrite_phase.lua", path_mode = true,
      raw_uri = "/sandbox/7c8fbcd45ffe450fb8f7fb223ad45507/3000/init",
      host = "10.0.0.1" },
    "path route non-envd /init forwarded")

print("envd internal route tests passed")
