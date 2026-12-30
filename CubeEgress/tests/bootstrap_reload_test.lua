package.path = "./lua/?.lua;" .. package.path

local status = nil
local timer_cb = nil
local exit_code = nil
local loaded = 0
local dump_ok = true
local dump_body = '{"policies":{"10.0.0.8":{"rules":[]}}}'

local FakeDict = {}
FakeDict.__index = FakeDict
function FakeDict:new()
    return setmetatable({ data = {} }, self)
end
function FakeDict:get(k)
    return self.data[k]
end
function FakeDict:set(k, v)
    self.data[k] = v
    if k == "bootstrap_status" then
        status = v
    end
    return true
end
function FakeDict:delete(k)
    self.data[k] = nil
end

_G.ngx = {
    shared = { meta_store = FakeDict:new() },
    worker = { id = function() return 0 end },
    log = function() end,
    NOTICE = 1,
    WARN = 2,
    ERR = 3,
    EMERG = 4,
    sleep = function() end,
    timer = {
        at = function(_, cb)
            timer_cb = cb
            return true
        end,
    },
}

local real_exit = os.exit
os.exit = function(code)
    exit_code = code or 0
    error("os.exit:" .. tostring(exit_code))
end

local real_getenv = os.getenv
os.getenv = function(name)
    if name == "CUBE_EGRESS_BOOTSTRAP_URL" then
        return "http://127.0.0.1:9998/v1/policies/dump"
    end
    return real_getenv(name)
end

package.preload["cjson.safe"] = function()
    return {
        decode = function(raw)
            if raw == dump_body then
                return { policies = { ["10.0.0.8"] = { rules = {} } } }
            end
            return nil
        end,
        encode = function()
            return "{}"
        end,
    }
end

package.preload["policy"] = function()
    return {
        bulk_load = function(policies)
            local n = 0
            for _ in pairs(policies or {}) do
                n = n + 1
            end
            loaded = n
            return n, {}
        end,
    }
end

package.preload["resty.http"] = function()
    return {
        new = function()
            return {
                set_timeouts = function() end,
                request_uri = function()
                    if not dump_ok then
                        return nil, "connection refused"
                    end
                    return { status = 200, body = dump_body }
                end,
            }
        end,
    }
end

local bootstrap = require "bootstrap"

local function run_timer()
    assert(timer_cb ~= nil, "bootstrap.run() must schedule a dump fetch")
    local cb = timer_cb
    timer_cb = nil
    cb(false)
end

-- Cold start still fail-closes until the dump lands.
bootstrap.run()
assert(status == "pending", "cold start must mark pending, got " .. tostring(status))
run_timer()
assert(status == "ready", "successful dump must mark ready, got " .. tostring(status))
assert(loaded == 1)
assert(exit_code == nil)

-- Reload must keep ready while the dump refresh is in flight.
exit_code = nil
bootstrap.run()
assert(status == "ready", "reload must not reset ready to pending, got " .. tostring(status))
run_timer()
assert(status == "ready")
assert(exit_code == nil)

-- Reload dump failure must keep serving and must not exit.
dump_ok = false
exit_code = nil
local ok, err = pcall(function()
    bootstrap.run()
    assert(status == "ready", "failed reload dump must keep ready, got " .. tostring(status))
    run_timer()
end)
assert(ok, err)
assert(status == "ready", "failed reload dump must keep ready, got " .. tostring(status))
assert(exit_code == nil, "reload dump failure must not exit")

-- Cold-start dump failure still exits.
ngx.shared.meta_store:delete("bootstrap_status")
status = nil
dump_ok = false
exit_code = nil
timer_cb = nil
ok, err = pcall(function()
    bootstrap.run()
    assert(status == "pending")
    run_timer()
end)
assert(ok == false)
assert(exit_code == 1, "cold-start dump failure must exit, got " .. tostring(exit_code))
assert(status == "failed")

os.exit = real_exit
print("cube-egress bootstrap_reload_test.lua PASS")
