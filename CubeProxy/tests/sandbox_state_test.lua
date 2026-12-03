package.path = "./lua/?.lua;" .. package.path

local states = {}
local response_body

ngx = {
    ERR = "ERR",
    WARN = "WARN",
    var = { http_x_cube_request_id = "test-request" },
    shared = {
        cube_sandbox_state = {
            get = function(_, key) return states[key] end,
        },
    },
    header = {},
    log = function() end,
    say = function(body)
        response_body = body
    end,
    exit = function(status)
        error({ status = status }, 0)
    end,
}

local state = require "sandbox_state"

for _, killed_state in ipairs({ "killing", "killed" }) do
    states["sb-" .. killed_state] = killed_state
    response_body = nil
    local ok, exit = pcall(state.gate, "sb-" .. killed_state)
    assert(not ok and type(exit) == "table" and exit.status == 502,
        killed_state .. " sandbox must answer 502")
    assert(response_body == string.format(
        '{"sandboxId":"sb-%s","message":"The sandbox was not found","code":502}',
        killed_state), "unexpected body for " .. killed_state)
end

states["sb-running"] = "running"
assert(pcall(state.gate, "sb-running"), "running sandbox must pass")
assert(pcall(state.gate, "sb-untracked"), "untracked sandbox must pass")

print("sandbox_state tests passed")
