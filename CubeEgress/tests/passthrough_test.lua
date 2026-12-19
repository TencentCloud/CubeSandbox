-- From CubeEgress: luajit tests/passthrough_test.lua
-- Two independent worker registries share a dict. Advance timers and posted
-- closes separately so an early acknowledgement cannot hide behind timing.
package.path = "lua/?.lua;" .. package.path
local meta, workers, timers = {}, {}, {}
local id, now, slot = 0, 0, 0
local pause_publish, fail_hint
local dict = {}
function dict:get(k) return meta[k] end
function dict:safe_set(k, v)
    if fail_hint and k:match("^passthrough_change:") then return nil, "no memory" end
    meta[k] = v
    return true
end
function dict:incr(k, delta, init)
    local n = (meta[k] or init) + delta
    meta[k] = n
    if pause_publish then coroutine.yield("publishing") end
    return n
end

local reads, checks, denied, slots, posted = {}, {}, {}, {}, {}
ngx = {
    var = {}, shared = {stream_meta_store = dict}, log = function() end,
    now = function() return now end, sleep = coroutine.yield,
    worker = {id = function() return id end, count = function() return 2 end},
    timer = {every = function(_, fn) timers[id] = fn; return true end},
}
package.loaded.policy = {get = function(ip)
    reads[ip] = (reads[ip] or 0) + 1
    return {policy_id = ip, revision = 3, digest = "hash"}
end}
package.loaded["resty.core.base"] = {get_request = function() return slot end}
package.loaded.ffi = {cdef = function() end, C = {
    ngx_stream_lua_ffi_cube_slot = function(s) return s end,
    ngx_stream_lua_ffi_cube_revoke = function(s, n)
        if slots[s] ~= n then return -5 end -- NGX_DECLINED
        assert(not posted[n], "duplicate close")
        posted[n] = true
        return 0
    end,
}}
for i = 0, 1 do
    id = i
    workers[i] = dofile("lua/passthrough.lua")
    workers[i].start(function(f, p)
        assert(f.ip == p.policy_id)
        checks[f.n] = (checks[f.n] or 0) + 1
        return not denied[f.n]
    end)
end

local function track(worker, n, ip, s)
    id, slot, ngx.var.connection = worker, s or n, tostring(n)
    slots[slot] = n
    workers[id].track({ip = ip, n = n})
end
local function finish(worker, n)
    id, ngx.var.connection = worker, tostring(n)
    workers[id].finish()
end
local function tick()
    for i = 0, 1 do id = i; timers[i](false) end
end
local function notify(ip)
    local step = coroutine.wrap(function() return workers[0].notify(ip) end)
    assert(step() == 0.005)
    return step
end

local a, b, c = "10.0.0.1", "10.0.0.2", "10.0.0.3"
track(0, 1, a)
track(0, 2, a)
track(1, 3, b)
track(1, 4, c)
tick()
denied[1] = true
local first, second = notify(a), notify(b)
tick()
assert(checks[1] and checks[2] and checks[3] and not checks[4])
assert(reads[a] == 1 and reads[b] == 1 and not reads[c])
assert(posted[1] and first() == 0.005 and second() == 0.005)
tick()
assert(first() == 0.005 and checks[2] == 1, "must wait for log phase without rescanning")
finish(0, 1)
tick()
assert(first() and second())

-- Recycle a slot before the old flow's revoke; never close the new occupant.
track(0, 5, c, 2)
denied[2] = true
local stale = notify(a)
tick()
assert(stale() and not posted[2] and not posted[5])
reads, checks = {}, {}
local bootstrap = notify()
tick()
assert(bootstrap() and checks[3] and checks[4] and checks[5] and not reads[a])

-- A writer can pause between incrementing the epoch and writing its hint.
-- Another worker may publish a later change first.
pause_publish = true
local slow = coroutine.wrap(function() return workers[1].notify(b) end)
assert(slow() == "publishing")
pause_publish = false
local fast = notify(a)
checks = {}
tick()
assert(checks[3] and checks[4] and slow() and fast())

-- More notifications than fit in the ring: full review, bounded metadata.
local waiting = {}
for n = 1, 600 do waiting[n] = notify("10.1." .. math.floor(n / 256) .. "." .. n % 256) end
checks = {}
tick()
for _, step in ipairs(waiting) do assert(step()) end
local keys = 0
for _ in pairs(meta) do keys = keys + 1 end
assert(keys <= 256 + 3 and checks[3] and checks[4] and checks[5])
fail_hint, checks = true, {}
local lost = notify(b)
tick()
assert(lost() and checks[3] and checks[4], "stale ring slot must trigger full review")
fail_hint = false

-- A snapshot spans several ticks. Removing an unvisited connection and
-- publishing another update must neither invalidate iteration nor skip work.
for n = 10, 609 do track(0, n, a) end
checks = {}
local large = notify(a)
tick()
assert(large() == 0.005)
local removed
for n = 10, 609 do
    if not checks[n] then removed = n; finish(0, n); break end
end
assert(removed)
track(0, 610, c, removed)
local later = notify(c)
tick()
assert(large() and later() == 0.005 and not checks[610])
for n = 10, 609 do assert(n == removed or checks[n] == 1) end
tick()
assert(later() and checks[610] and checks[4] and not checks[3])

-- Exercise the sync dispatch, including the existing GET completion barrier.
package.loaded.passthrough = workers[0]
package.loaded.policy_sync = {apply = function() return true end}
local cmd, reply
package.loaded["cjson.safe"] = {
    decode = function() return cmd end,
    encode = function(obj) reply = obj; return "encoded" end,
}
ngx.req = {socket = function() return {
    settimeout = function() end, receive = function() return "cmd" end,
    send = function(_, s) reply = reply or s end,
} end}
local stream = require "stream_phase"
local function request(op)
    cmd, reply = {op = op, sandbox_ip = b}, nil
    stream.handle_sync()
    return reply
end
assert(request("ready"):find("bootstrap not ready"))
meta.bootstrap_status = "ready"
assert(request("ready") == '{"ok":true}\n')
checks = {}
local put = coroutine.wrap(request)
assert(put("put") == 0.005)
local get = coroutine.wrap(request)
assert(get("get") == 0.005)
tick()
assert(put() == '{"ok":true}\n' and checks[3] and not checks[4])
local result = get()
assert(result.ok and result.policy_id == b and result.revision == 3 and result.digest == "hash")
-- A hot sandbox must not impose a large rule walk on its neighbours.
-- Count real routing decisions rather than asserting a machine-specific time.
local routing = require "routing"
local rules = {}
for i = 1, 256 do
    rules[i] = {match = {scheme = "https", host = "other" .. i .. ".test"}, action = {allow = true}}
end
local hot, decisions = "10.2.0.1", 0
package.loaded.policy.get = function(ip)
    assert(ip == hot, "read an unrelated policy")
    return {rules = rules, allow_out_domains = {{domain = "keep.test", port = 443, scheme = "https"}}}
end
for i = 0, 1 do
    id = i
    workers[i].start(function(flow, p)
        assert(flow.ip == hot)
        decisions = decisions + 1
        return routing.decide(p, "https", "keep.test", "8.8.8.8", 443) == "domain"
    end)
end
for i = 1, 128 do
    for j = 1, 8 do track(j % 2, 1000 + i * 8 + j, "10.2.0." .. i) end
end
for i = 1, 32 do
    local changed = notify(hot)
    tick()
    assert(changed() and decisions == i * 8)
end
print("passthrough_test: PASS")
