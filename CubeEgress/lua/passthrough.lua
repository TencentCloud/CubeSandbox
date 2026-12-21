-- Worker-local stream ownership. The shared epoch wakes *all* workers, including
-- those holding idle sockets. The admin request waits for their acknowledgments.
local policy = require "policy"
local M = {}
local live, by_ip = {}, {}
local closing = 0
local epoch = "passthrough_epoch"
local HISTORY, BATCH = 256, 512
local reviewed, applied = 0, -1
local pending
local ffi, get_request

function M.track(flow)
    flow.slot = ffi.C.ngx_stream_lua_ffi_cube_slot(get_request())
    local number = ngx.var.connection
    live[number] = flow
    local bucket = by_ip[flow.ip] or {}
    bucket[number] = true
    by_ip[flow.ip] = bucket
end

local function remove(number, flow)
    live[number] = nil
    local bucket = by_ip[flow.ip]
    bucket[number] = nil
    if not next(bucket) then by_ip[flow.ip] = nil end
end

function M.finish()
    local number = ngx.var.connection
    local flow = live[number]
    if flow then
        remove(number, flow)
        if flow.revoked then closing = closing - 1 end
        ngx.log(ngx.INFO, "[stream] sandbox=", flow.ip, " policy=", flow.owner,
                " scheme=https dst=", flow.dst, ":", flow.port,
                " route=", flow.route, " revoked=", tostring(flow.revoked == true))
    end
end

local function event_key(seq)
    return "passthrough_change:" .. (seq % HISTORY)
end

-- Mutations precede the epoch increment. If a publisher is still writing
-- its hint, the ring wrapped, or bootstrap completed, a full
-- review covers every mutation through this snapshot's target.
local function affected(dict, target)
    if target - reviewed > HISTORY then return by_ip end
    local dirty = {}
    for seq = reviewed + 1, target do
        local event = dict:get(event_key(seq))
        local id, ip = (event or ""):match("^(%d+):(.+)$")
        if tonumber(id) ~= seq or ip == "*" then return by_ip end
        dirty[ip] = by_ip[ip]
    end
    return dirty
end

local function acknowledge(dict)
    -- A posted close is not final until log_by_lua runs.
    if closing > 0 or reviewed == applied then return end
    assert(dict:safe_set("applied:" .. ngx.worker.id(), reviewed))
    applied = reviewed
end

local function sweep(allowed)
    local dict = ngx.shared.stream_meta_store
    acknowledge(dict)
    if not pending then
        local target = dict:get(epoch) or 0
        if target == reviewed then return end
        -- Snapshot numbers, not mutable table iterators or native pointers.
        -- Admissions between batches already recheck the current policy.
        local work = { target = target, cursor = 1 }
        for _, bucket in pairs(affected(dict, target)) do
            for number in pairs(bucket) do work[#work + 1] = number end
        end
        pending = work
    end

    local ip, p
    local last = math.min(#pending, pending.cursor + BATCH - 1)
    for i = pending.cursor, last do
        local number = pending[i]
        local flow = live[number]
        if flow and flow.ip ~= ip then
            ip = flow.ip
            p = policy.get(ip)
        end
        if flow and not flow.revoked and not allowed(flow, p) then
            -- The native guard checks the slot AND connection number to
            -- distinguish a reused slot from the original session.
            local rc = ffi.C.ngx_stream_lua_ffi_cube_revoke(flow.slot, tonumber(number))
            if rc == -1 then error("invalid passthrough slot") end
            if rc == 0 then
                flow.revoked = true
                closing = closing + 1
            else
                -- Already finalized, or the slot was recycled.
                remove(number, flow)
            end
        end
    end
    pending.cursor = last + 1
    if last < #pending then return end
    reviewed, pending = pending.target, nil
    acknowledge(dict)
end

function M.start(allowed)
    ffi = require "ffi"
    get_request = require("resty.core.base").get_request
    ffi.cdef[[
        int ngx_stream_lua_ffi_cube_slot(void *request);
        int ngx_stream_lua_ffi_cube_revoke(unsigned int slot, unsigned long number);
    ]]
    assert(ffi.C.ngx_stream_lua_ffi_cube_slot)
    assert(ffi.C.ngx_stream_lua_ffi_cube_revoke)
    assert(ngx.timer.every(0.01, function(premature)
        if not premature then sweep(allowed) end
    end))
end

function M.wait_applied(target)
    local dict = ngx.shared.stream_meta_store
    target = target or dict:get(epoch) or 0
    local deadline = ngx.now() + 1
    for id = 0, ngx.worker.count() - 1 do
        while (dict:get("applied:" .. id) or -1) < target do
            if ngx.now() >= deadline then
                return nil, "stream worker did not acknowledge policy change"
            end
            ngx.sleep(0.005)
        end
    end
    return true
end

function M.notify(ip)
    local dict = ngx.shared.stream_meta_store
    local target, err = dict:incr(epoch, 1, 0)
    if not target then return nil, err end
    -- Hints are optional: a missing or stale generation forces a full review.
    local ok, why = dict:safe_set(event_key(target), target .. ":" .. (ip or "*"))
    if not ok then ngx.log(ngx.WARN, "[stream] change hint unavailable: ", why) end
    return M.wait_applied(target)
end

return M
