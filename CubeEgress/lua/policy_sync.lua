-- Apply the same revision fences on the HTTP and stream sides. Replaying a
-- successful HTTP PUT must still reach stream after a partial sync failure.
local policy = require "policy"
local M = {}

local function valid_revision(n)
    return type(n) == "number" and n >= 1 and n < 2^53 and n == math.floor(n)
end

local function mutate(guard, op, ip, body, reject)
    local old, err = policy.get(ip)
    if err then return nil, err end
    if op == "patch" then
        if old and old.revision then
            return nil, "versioned policies require a full PUT", 409
        end
        return policy.patch(ip, body)
    end
    if type(body) ~= "table" then return nil, "expected policy object" end
    local id, rev = body.policy_id, body.revision
    if rev ~= nil and (not valid_revision(rev) or type(id) ~= "string" or id == "") then
        return nil, "invalid policy revision or identity"
    end
    if old and old.revision then
        if old.policy_id ~= id or not rev or rev < old.revision then
            return nil, "stale policy revision or owner", 409
        end
    end
    local key = "deleted:" .. ip .. ":" .. tostring(id)
    local deleted = guard:get(key)
    if op == "delete" then
        if old and id and id ~= old.policy_id then
            return nil, "different policy owner", 409
        end
        if rev then
            -- Fence late in-flight writes even when the IP is currently free.
            local ok, why = guard:safe_set(key, math.max(deleted or 0, rev), 300)
            if not ok then return nil, "policy deletion fence: " .. tostring(why), 503 end
        end
        return policy.delete(ip)
    end
    if op ~= "put" then return nil, "unknown operation" end
    if deleted and (not rev or rev <= deleted) then
        return nil, "revision already deleted", 409
    end
    if rev then
        if type(body.digest) ~= "string" or body.digest == "" then
            return nil, "versioned policy requires digest"
        end
        if old and rev == old.revision then
            local digest = old.digest or (reject and old.rejected_digest)
            if digest ~= body.digest then return nil, "revision digest conflict", 409 end
            if not reject then return true end
        end
    end
    if reject then
        if not rev then return policy.delete(ip) end
        -- Keep the revision fence but never acknowledge an invalid digest
        -- as installed. Even a same-version replay must revoke old grants.
        return policy.put(ip, {
            policy_id = id, revision = rev, rejected_digest = body.digest, rules = {},
        })
    end
    return policy.put(ip, body)
end

-- Only bootstrap sets reject, for a PUT that failed policy validation.
-- This flag is separate from the wire operation and untrusted policy fields.
function M.apply(op, ip, body, reject)
    if not policy.is_valid_sandbox_ip(ip) then return nil, "invalid sandbox_ip" end
    -- Deleting a policy still needs space for a lock and a revision fence
    -- even when the policy body dictionary has no free pages.
    local guard = ngx.shared[ngx.config.subsystem == "stream" and "stream_policy_guard" or "policy_guard"]
    local key = "writing:" .. ip
    local locked, why = guard:safe_add(key, true, 5)
    if not locked then return nil, "policy write busy: " .. tostring(why), 503 end
    -- No yielding between reading the revision and replacing the value.
    local success, ok, err, status = pcall(mutate, guard, op, ip, body, reject)
    guard:delete(key)
    if not success then return nil, "policy write failed", 500 end
    return ok, err, status
end

return M
