-- Run in both OpenResty subsystems with a deliberately small policy zone.
-- There are no stream workers to acknowledge revocations during init_by_lua.
local stream = ngx.config.subsystem == "stream"
if stream then package.loaded.passthrough = {notify = function() return true end} end
local bootstrap = require "bootstrap"
local policy = require "policy"
local sync = require "policy_sync"
local store = stream and ngx.shared.stream_policy_store or ngx.shared.policy_store
local guard = stream and ngx.shared.stream_policy_guard or ngx.shared.policy_guard
local meta = stream and ngx.shared.stream_meta_store or ngx.shared.meta_store

local function snapshot(n)
    local policies = {}
    for i = 1, n do
        -- Cubelet uses 32 hex digits. Short fixture IDs can make deletion
        -- fences fit in the same slab class as write locks and mask OOM.
        local ip = "172.16." .. (10 + math.floor(i / 150)) .. "." .. (100 + i % 150)
        policies[ip] = {
            policy_id = string.format("%032x", i), revision = 1, digest = string.rep("a", 64),
            rules = {{id = "allow-example", match = {
                scheme = "https", host = "api.example.com", path = "/v1/*",
            }, action = {allow = true}}},
            deny_out_ips = {"0.0.0.0/0", "127.0.0.0/8", "10.0.0.0/8",
                            "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16"},
        }
    end
    return {policies = policies}
end

local function check(n, expected)
    local dump = snapshot(n)
    meta:delete("bootstrap_status")
    assert(bootstrap._apply(dump) == expected)
    assert((meta:get("bootstrap_status") == "ready") == expected)

    -- Check the actual records independently of the admin listing. A stale
    -- authorization must not survive just because it is absent from that list.
    local listed, actual = policy.dump_all(), 0
    for _, key in ipairs(store:get_keys(0)) do
        actual = actual + 1
        assert(dump.policies[key], "unexpected policy key: " .. key)
        assert(listed[key].policy_id == dump.policies[key].policy_id)
        listed[key] = nil
    end
    assert(not next(listed) and policy.count() == actual)
    if expected then
        assert(actual == n)
    else
        assert(actual > 1024 and actual < n and store:free_space() == 0)
    end
    return actual
end

local loaded = check(4500, false) -- no memory; never publish a partial snapshot

-- Exercise a normal DELETE at capacity, outside the next snapshot.
local ip, old
for _, key in ipairs(policy.list_ips()) do
    local candidate = policy.get(key)
    if tonumber(candidate.policy_id, 16) > 1000 then
        ip, old = key, candidate
        break
    end
end
assert(old)
assert(sync.apply("delete", ip, old))
local fence = "deleted:" .. ip .. ":" .. old.policy_id
assert(not policy.get(ip) and guard:get(fence) == 1)
local ok, err, status = sync.apply("put", ip, old)
assert(not ok and status == 409, err)
check(1000, true)
check(0, true)
assert(#guard:get_keys(0) >= loaded)
old.revision = 2
assert(sync.apply("put", ip, old))
assert(sync.apply("delete", ip, old))
assert(guard:get(fence) == 2)

-- Force the opposite failure: the guard has no room for a new fence.
-- Keep a lock slab available so the failure happens after taking the lock.
local successor = {policy_id = string.rep("f", 32), revision = 1, digest = "new", rules = {}}
assert(sync.apply("put", ip, successor))
assert(guard:safe_add("writing:172.16.10.254", true, 5))
local filler = "deleted:172.16.10.254:"
local i = 1
while guard:safe_add(filler .. string.format("%032x", i), 1, 300) do i = i + 1 end
ok, err, status = sync.apply("delete", ip, successor)
assert(not ok and status == 503 and err:find("policy deletion fence: no memory", 1, true), err)
assert(not guard:get("writing:" .. ip) and guard:get(fence) == 2)
meta:delete("bootstrap_status")
assert(not bootstrap._apply({policies = {}}))
assert(meta:get("bootstrap_status") ~= "ready" and policy.get(ip).policy_id == successor.policy_id)

-- Release a test slot deterministically instead of waiting for the 300s TTL.
guard:delete(filler .. string.format("%032x", 1))
check(0, true)
assert(guard:get("deleted:" .. ip .. ":" .. successor.policy_id) == 1)
