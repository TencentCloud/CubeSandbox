-- Run from CubeEgress with lua tests/bootstrap_test.lua or make test-lua.
package.path = "lua/?.lua;" .. package.path
package.preload["resty.openssl.digest"] = function() return {} end
if not pcall(require, "cjson.safe") then
    -- Standalone Lua has no cjson. Keep reads independent of stored values.
    local function copy(t)
        if type(t) ~= "table" then return t end
        local out = {}
        for k, v in pairs(t) do out[k] = copy(v) end
        return out
    end
    package.loaded["cjson.safe"] = {encode = copy, decode = copy}
end

local bootstrap = require "bootstrap"
local policy = require "policy"
local sync = require "policy_sync"
local routing = require "routing"

local function dict()
    local values = {}
    local function set(self, key, value)
        if key == self.fail then return nil, "no memory" end
        values[key] = value
        return true
    end
    return {
        get = function(_, key) return values[key] end,
        get_keys = function(_, limit)
            assert(limit == 0)
            local keys = {}
            for k in pairs(values) do keys[#keys + 1] = k end
            return keys
        end,
        delete = function(_, key) values[key] = nil end,
        set = set, safe_set = set,
        safe_add = function(self, key, value)
            if values[key] ~= nil then return nil, "exists" end
            return set(self, key, value)
        end,
    }
end

local function grant(id, rev)
    return {
        policy_id = id, revision = rev, digest = rev and ("v" .. rev),
        rules = {}, allow_out_ips = {{cidr = "8.8.8.8", port = 0, proto = "tcp"}},
    }
end

local function invalid(rev)
    local p = grant("bad", rev)
    p.rules = {{id = "invalid", match = {host = "api.example.com:443"}, action = {allow = true}}}
    return p
end

local prev_ngx, prev_passthrough = ngx, package.loaded.passthrough
local good, bad, legacy = "192.168.0.1", "192.168.0.2", "192.168.0.3"
for _, subsystem in ipairs({"http", "stream"}) do
    local store, guard, meta, errors = dict(), dict(), dict(), {}
    local prefix = subsystem == "stream" and "stream_" or ""
    local notified, notify_ok = 0, true
    package.loaded.passthrough = {notify = function()
        notified = notified + 1
        return notify_ok, "notify failed"
    end}
    _G.ngx = {
        config = {subsystem = subsystem},
        shared = {
            [prefix .. "policy_store"] = store,
            [prefix .. "policy_guard"] = guard,
            [prefix .. "meta_store"] = meta,
        },
        ERR = 1, EMERG = 2, NOTICE = 3,
        log = function(level, ...)
            if level == ngx.ERR or level == ngx.EMERG then
                errors[#errors + 1] = table.concat({...})
            end
        end,
    }
    local function apply(obj, expected)
        meta:delete("bootstrap_status")
        errors = {}
        assert(bootstrap._apply(obj) == expected)
        assert((meta:get("bootstrap_status") == "ready") == expected)
        if not expected then assert(#errors > 0) end
    end
    local function route(ip)
        return routing.decide(policy.get(ip), "http", "api.example.com", "8.8.8.8", 80)
    end

    -- Seed grants left by a partial bootstrap. A retry must revoke
    -- even a same-digest invalid replay.
    assert(sync.apply("put", bad, grant("bad", 2)))
    assert(sync.apply("put", legacy, grant("legacy")))
    assert(route(bad) == "ip" and route(legacy) == "ip")
    local dump = {policies = {[good] = grant("good", 1), [bad] = invalid(2), [legacy] = false}}
    -- A legacy HTTPS deny with an IP Host must quarantine the whole
    -- policy, including the independent IP grant, on both subsystems.
    dump.policies[bad].rules = {{
        id = "legacy-deny", match = {host = "8.8.8.8", scheme = "https"}, action = {allow = false},
    }}
    apply(dump, true)
    assert(#errors == 2 and table.concat(errors):find(bad, 1, true))
    assert(notified == (subsystem == "stream" and 1 or 0))
    assert(route(good) == "ip" and route(bad) == "deny" and route(legacy) == "deny")
    assert(policy.get(bad).digest == nil and policy.get(legacy) == nil)
    apply(dump, true) -- retrying a quarantine is idempotent
    assert(not sync.apply("put", bad, grant("bad", 2)))
    assert(not sync.apply("put", bad, grant("bad", 1)))
    assert(sync.apply("put", bad, grant("bad", 3)))
    assert(route(bad) == "ip")

    -- Invalid input must not hide revision, digest or ownership conflicts.
    apply(dump, false)
    dump.policies[bad] = invalid(3)
    dump.policies[bad].digest = "different"
    apply(dump, false)
    dump.policies[bad] = invalid(4)
    dump.policies[bad].policy_id = "different"
    apply(dump, false)
    assert(route(bad) == "ip")

    dump.policies[bad] = invalid(4)
    guard.fail = "writing:" .. bad
    apply(dump, false)
    guard.fail, store.fail = nil, bad
    apply(dump, false)
    store.fail = nil
    apply(dump, true)
    assert(route(bad) == "deny" and route(good) == "ip")

    -- Failed cleanup and failed writes must not publish a partial snapshot.
    dump.policies[bad] = nil
    local fence = "deleted:" .. bad .. ":bad"
    guard.fail = fence
    apply(dump, false)
    assert(policy.get(bad) and not guard:get("writing:" .. bad))
    guard.fail = nil
    dump.policies[legacy] = nil
    store:set("legacy_metadata", true)
    apply(dump, true)
    local ips = policy.list_ips()
    assert(#ips == 1 and ips[1] == good and policy.count() == 1)
    assert(guard:get(fence) == 4 and not store:get(fence))
    assert(policy.dump_all()[good].policy_id == "good")
    dump.policies[bad] = invalid(4)
    apply(dump, false) -- cannot resurrect a deleted revision
    dump.policies[bad] = grant("bad", 5)
    store.fail = bad
    apply(dump, false)
    assert(not policy.get(bad))
    store.fail, meta.fail = nil, "bootstrap_status"
    apply(dump, false)
    meta.fail = nil
    if subsystem == "stream" then
        notify_ok = false
        apply(dump, false)
        notify_ok = true
    end
    apply(dump, true)
    assert(route(bad) == "ip")
    apply({}, false)
    store:set(bad, "corrupt")
    dump.policies[bad] = nil
    apply(dump, false)
end
_G.ngx, package.loaded.passthrough = prev_ngx, prev_passthrough
print("bootstrap_test: PASS")
