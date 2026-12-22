-- Unit tests for CubeEgress/lua/audit.lua buffered batch flushing.
package.path = "./lua/?.lua;" .. package.path

-- Minimal JSON encoder/decoder fallback when running under plain luajit
-- without lua-cjson installed (matches CI's unit-test-check.yml).
local has_cjson = pcall(require, "cjson.safe")
if not has_cjson then
    local function escape_str(s)
        return '"' .. s:gsub('[\\"\n\r\t]', {
            ['\\'] = '\\\\',
            ['"']  = '\\"',
            ['\n'] = '\\n',
            ['\r'] = '\\r',
            ['\t'] = '\\t',
        }) .. '"'
    end

    local function encode_val(v)
        local t = type(v)
        if t == "string" then
            return escape_str(v)
        elseif t == "number" then
            return tostring(v)
        elseif t == "boolean" then
            return v and "true" or "false"
        elseif t == "table" then
            if v[1] ~= nil then
                local parts = {}
                for i = 1, #v do
                    parts[i] = encode_val(v[i])
                end
                return "[" .. table.concat(parts, ",") .. "]"
            else
                local keys = {}
                for k, val in pairs(v) do
                    if val ~= nil then
                        keys[#keys + 1] = tostring(k)
                    end
                end
                table.sort(keys)
                local parts = {}
                for i = 1, #keys do
                    local k = keys[i]
                    parts[i] = escape_str(k) .. ":" .. encode_val(v[k])
                end
                return "{" .. table.concat(parts, ",") .. "}"
            end
        end
        return "null"
    end

    package.loaded["cjson.safe"] = {
        encode = function(v) return encode_val(v) end,
        decode = function() return {} end,
    }
end

local orig_io_open = io.open

-- Harness state
local fake_now = 1700000000.0
local logs = {}
local periodic_timers = {}
local at_timers = {}
local fail_timer_at = false
local io_open_calls = 0
local force_io_open_fail = false
local force_io_open_throw = false

io.open = function(path, mode)
    io_open_calls = io_open_calls + 1
    if force_io_open_throw then
        error("unexpected io.open panic")
    end
    if force_io_open_fail then
        return nil, "simulated I/O error"
    end
    return orig_io_open(path, mode)
end

local function reset_harness()
    fake_now = 1700000000.0
    logs = {}
    periodic_timers = {}
    at_timers = {}
    fail_timer_at = false
    io_open_calls = 0
    force_io_open_fail = false
    force_io_open_throw = false

    _G.ngx = {
        EMERG = 1,
        ERR = 4,
        WARN = 5,
        NOTICE = 6,
        now = function() return fake_now end,
        log = function(level, ...)
            local parts = {}
            for i = 1, select("#", ...) do
                parts[i] = tostring(select(i, ...))
            end
            logs[#logs + 1] = { level = level, msg = table.concat(parts) }
        end,
        var = {
            time_iso8601 = "2026-12-21T19:00:00+00:00",
            connection = "10",
            connection_requests = "1",
            remote_addr = "10.0.0.5",
            server_addr = "93.184.216.34",
            server_port = "443",
            ssl_server_name = "api.example.com",
            ssl_cipher = "TLS_AES_256_GCM_SHA384",
            ssl_protocol = "TLSv1.3",
            ssl_alpn_protocol = "h2",
            request_method = "GET",
            cube_audit_host = "api.example.com",
            http_host = "api.example.com",
            request_uri = "/v1/items",
            status = "200",
            request_length = "256",
            bytes_sent = "512",
            request_time = "0.012",
            http_user_agent = "cube-test/1.0",
            upstream_bytes_received = "400",
        },
        ctx = {
            cube_decision = {
                policy_id = "pol-1",
                rule_id = "rule-1",
                allow = true,
            },
        },
        req = {
            get_headers = function()
                return {
                    ["Host"] = "api.example.com",
                    ["Authorization"] = "Bearer secret-abc",
                }
            end,
        },
        timer = {
            every = function(interval, cb)
                periodic_timers[#periodic_timers + 1] = { interval = interval, cb = cb }
                return true
            end,
            at = function(delay, cb)
                if fail_timer_at then
                    return nil, "too many pending timers"
                end
                at_timers[#at_timers + 1] = { delay = delay, cb = cb }
                return true
            end,
        },
    }
end

local function read_lines(path)
    local f = orig_io_open(path, "r")
    if not f then return {} end
    local out = {}
    for line in f:lines() do
        out[#out + 1] = line
    end
    f:close()
    return out
end

local function temp_path(suffix)
    local p = "/tmp/cube_egress_audit_test_" .. suffix .. ".jsonl"
    os.remove(p)
    return p
end

reset_harness()
local audit = require "audit"

-- ---------------------------------------------------------------------------
-- Test 1: No synchronous io.open during write_one / write_security_event /
--         write_tls_handshake_event; periodic timer flushes batch in 1 open
-- ---------------------------------------------------------------------------
do
    reset_harness()
    local path = temp_path("batching")
    audit.bootstrap({
        file_path = path,
        flush_interval_sec = 0.2,
        batch_max_lines = 128,
        batch_max_bytes = 65536,
    })
    audit.init_worker()
    assert(io_open_calls == 1, "init_worker should perform 1 writability check")
    assert(#periodic_timers == 1, "init_worker should register 1 periodic timer")
    assert(periodic_timers[1].interval == 0.2, "periodic timer interval mismatch")

    io_open_calls = 0

    ngx.var.connection_requests = "1"
    audit.write_one()
    assert(io_open_calls == 0, "REGRESSION: write_one must not call io.open synchronously")

    ngx.var.connection_requests = "2"
    audit.write_security_event("host_sni_mismatch", ngx.ctx.cube_decision)
    assert(io_open_calls == 0, "REGRESSION: write_security_event must not call io.open synchronously")

    audit.write_tls_handshake_event("bad.example.com", "1.2.3.4", "cert_signer_failed:boom")
    assert(io_open_calls == 0, "REGRESSION: write_tls_handshake_event must not call io.open synchronously")

    assert(#at_timers == 0, "below batch threshold should not schedule timer.at")
    assert(audit._stats().buffered_lines == 3, "expected 3 buffered lines")

    -- Trigger periodic flush
    periodic_timers[1].cb(false)
    assert(io_open_calls == 1, "periodic flush should do exactly 1 io.open for the batch")
    assert(audit._stats().buffered_lines == 0, "buffer should be empty after flush")

    -- Empty buffer periodic tick should not touch disk
    periodic_timers[1].cb(false)
    assert(io_open_calls == 1, "empty buffer flush must not call io.open")

    -- Verify FIFO ordering and JSONL schema fields
    local lines = read_lines(path)
    assert(#lines == 3, "expected 3 lines written, got " .. #lines)
    assert(lines[1]:find('"event":"http_request"', 1, true), lines[1])
    assert(lines[1]:find('"request_id":"10-1"', 1, true), lines[1])
    assert(lines[1]:find('<redacted:Bearer>', 1, true), "Authorization should be redacted: " .. lines[1])
    assert(lines[2]:find('"event":"security_event"', 1, true), lines[2])
    assert(lines[2]:find('"reason":"host_sni_mismatch"', 1, true), lines[2])
    assert(lines[3]:find('"event":"tls_handshake"', 1, true), lines[3])
    assert(lines[3]:find('"request_id":"tls-10"', 1, true), lines[3])

    os.remove(path)
end

-- ---------------------------------------------------------------------------
-- Test 2: Line-count threshold flush + ngx.timer.at(0) coalescing
-- ---------------------------------------------------------------------------
do
    reset_harness()
    local path = temp_path("threshold_lines")
    audit.bootstrap({
        file_path = path,
        batch_max_lines = 4,
        batch_max_bytes = 1024 * 1024,
    })
    audit.init_worker()
    io_open_calls = 0

    for i = 1, 3 do
        ngx.var.connection_requests = tostring(i)
        audit.write_one()
    end
    assert(#at_timers == 0, "3 lines < batch_max_lines(4) should not schedule immediate flush")

    -- 4th line hits threshold -> schedules timer.at(0)
    ngx.var.connection_requests = "4"
    audit.write_one()
    assert(#at_timers == 1, "4th line should schedule timer.at(0)")
    assert(at_timers[1].delay == 0, "immediate flush delay should be 0")
    assert(io_open_calls == 0, "still zero synchronous io.open")

    -- 5th and 6th lines arrive before timer runs -> coalesced into same timer
    ngx.var.connection_requests = "5"
    audit.write_one()
    ngx.var.connection_requests = "6"
    audit.write_one()
    assert(#at_timers == 1, "additional lines before timer runs must coalesce")

    -- Run the scheduled immediate flush -> flushes all 6 in one io.open
    at_timers[1].cb(false)
    assert(io_open_calls == 1, "coalesced flush should do 1 io.open")
    local lines = read_lines(path)
    assert(#lines == 6, "expected 6 flushed lines, got " .. #lines)

    os.remove(path)
end

-- ---------------------------------------------------------------------------
-- Test 3: Byte-count threshold flush
-- ---------------------------------------------------------------------------
do
    reset_harness()
    local path = temp_path("threshold_bytes")
    audit.bootstrap({
        file_path = path,
        batch_max_lines = 1000,
        batch_max_bytes = 300, -- single http_request line is > 300 bytes
    })
    audit.init_worker()
    io_open_calls = 0

    audit.write_one()
    assert(#at_timers == 1, "exceeding batch_max_bytes should schedule timer.at(0)")
    assert(io_open_calls == 0, "no synchronous io.open")

    at_timers[1].cb(false)
    assert(io_open_calls == 1, "byte-threshold flush should write once")
    assert(#read_lines(path) == 1, "expected 1 line flushed")

    os.remove(path)
end

-- ---------------------------------------------------------------------------
-- Test 4: ngx.timer.at failure fallback (lines stay queued for periodic tick)
-- ---------------------------------------------------------------------------
do
    reset_harness()
    local path = temp_path("timer_at_fail")
    audit.bootstrap({
        file_path = path,
        batch_max_lines = 2,
    })
    audit.init_worker()
    io_open_calls = 0
    fail_timer_at = true

    audit.write_one()
    audit.write_one()
    assert(#at_timers == 0, "timer.at failed so none scheduled")
    assert(audit._stats().buffered_lines == 2, "lines must remain queued when timer.at fails")
    assert(audit._stats().flush_scheduled == false, "flush_scheduled must reset on timer.at failure")

    -- Next periodic tick drains the queued lines
    periodic_timers[1].cb(false)
    assert(io_open_calls == 1, "periodic tick should drain queued lines")
    assert(#read_lines(path) == 2, "all 2 queued lines should be written")

    os.remove(path)
end

-- ---------------------------------------------------------------------------
-- Test 5: Buffer overflow drops + rate-limited ngx.ERR logging
-- ---------------------------------------------------------------------------
do
    reset_harness()
    local path = temp_path("overflow")
    audit.bootstrap({
        file_path = path,
        batch_max_lines = 100,
        max_buffer_lines = 3,
        max_buffer_bytes = 1024 * 1024,
        drop_log_interval_sec = 5.0,
    })
    audit.init_worker()
    io_open_calls = 0

    -- Enqueue 3 (fits) + 4 more (dropped)
    for i = 1, 7 do
        ngx.var.connection_requests = tostring(i)
        audit.write_one()
    end

    local st = audit._stats()
    assert(st.buffered_lines == 3, "buffer must stay capped at max_buffer_lines=3")
    assert(st.dropped_total == 4, "expected 4 dropped lines, got " .. st.dropped_total)
    -- Only 1 ERR log should have been emitted (rate-limited within 5s window)
    local err_logs = 0
    for _, l in ipairs(logs) do
        if l.level == ngx.ERR and l.msg:find("audit buffer full, dropped", 1, true) then
            err_logs = err_logs + 1
        end
    end
    assert(err_logs == 1, "expected 1 rate-limited ERR log, got " .. err_logs)

    -- Advance clock past drop_log_interval_sec and trigger another drop
    fake_now = fake_now + 6.0
    audit.write_one()
    err_logs = 0
    for _, l in ipairs(logs) do
        if l.level == ngx.ERR and l.msg:find("audit buffer full, dropped", 1, true) then
            err_logs = err_logs + 1
        end
    end
    assert(err_logs == 2, "expected 2nd ERR log after rate-limit interval, got " .. err_logs)

    -- Flush drains the 3 kept lines (1, 2, 3)
    periodic_timers[1].cb(false)
    local lines = read_lines(path)
    assert(#lines == 3, "expected 3 buffered lines flushed")
    assert(lines[1]:find('"request_id":"10-1"', 1, true))
    assert(lines[2]:find('"request_id":"10-2"', 1, true))
    assert(lines[3]:find('"request_id":"10-3"', 1, true))

    os.remove(path)
end

-- ---------------------------------------------------------------------------
-- Test 6: Buffer byte-cap overflow drops
-- ---------------------------------------------------------------------------
do
    reset_harness()
    local path = temp_path("overflow_bytes")
    audit.bootstrap({
        file_path = path,
        batch_max_lines = 100,
        batch_max_bytes = 100000,
        max_buffer_lines = 100,
        max_buffer_bytes = 700, -- fits ~1 http_request line, drops subsequent ones
    })
    audit.init_worker()
    io_open_calls = 0

    audit.write_one()
    audit.write_one()
    audit.write_one()
    local st = audit._stats()
    assert(st.buffered_bytes <= 700, "buffered_bytes must not exceed max_buffer_bytes")
    assert(st.dropped_total >= 1, "expected at least 1 byte-cap drop")

    os.remove(path)
end

-- ---------------------------------------------------------------------------
-- Test 7: Premature-timer shutdown drain (SIGQUIT / reload)
-- ---------------------------------------------------------------------------
do
    reset_harness()
    local path = temp_path("premature")
    audit.bootstrap({
        file_path = path,
        batch_max_lines = 128,
    })
    audit.init_worker()
    io_open_calls = 0

    ngx.var.connection_requests = "101"
    audit.write_one()
    ngx.var.connection_requests = "102"
    audit.write_security_event("no_policy_for_sandbox", { allow = false })
    assert(audit._stats().buffered_lines == 2)
    assert(io_open_calls == 0)

    -- OpenResty invokes ngx.timer.every callback with premature=true on SIGQUIT
    periodic_timers[1].cb(true)
    assert(io_open_calls == 1, "premature timer must flush remaining buffer")
    assert(audit._stats().buffered_lines == 0, "buffer must be empty after premature drain")
    local lines = read_lines(path)
    assert(#lines == 2, "expected 2 lines drained on shutdown, got " .. #lines)

    os.remove(path)
end

-- ---------------------------------------------------------------------------
-- Test 8: Upstream 502/504 zero-bytes emits http_request + security_event
--         in order without synchronous I/O
-- ---------------------------------------------------------------------------
do
    reset_harness()
    local path = temp_path("upstream_fail")
    audit.bootstrap({ file_path = path })
    audit.init_worker()
    io_open_calls = 0

    ngx.var.status = "502"
    ngx.var.upstream_bytes_received = "0"
    ngx.var.upstream_status = "502"
    ngx.var.upstream_addr = "93.184.216.34:443"
    audit.write_one()

    assert(io_open_calls == 0, "upstream failure write_one must not call io.open synchronously")
    assert(audit._stats().buffered_lines == 2, "expected 2 lines (http_request + security_event)")

    periodic_timers[1].cb(false)
    local lines = read_lines(path)
    assert(#lines == 2, "expected 2 lines flushed")
    assert(lines[1]:find('"event":"http_request"', 1, true))
    assert(lines[1]:find('"upstream_unreachable_or_unverified"', 1, true))
    assert(lines[2]:find('"event":"security_event"', 1, true))
    assert(lines[2]:find('"upstream_unreachable_or_unverified"', 1, true))

    os.remove(path)
end

-- ---------------------------------------------------------------------------
-- Test 9: External log rotation & disk failure degradation
-- ---------------------------------------------------------------------------
do
    reset_harness()
    local path = temp_path("rotation")
    local rotated = path .. ".1"
    os.remove(rotated)

    audit.bootstrap({ file_path = path })
    audit.init_worker()
    io_open_calls = 0

    ngx.var.connection_requests = "1"
    audit.write_one()
    periodic_timers[1].cb(false)
    assert(#read_lines(path) == 1)

    -- Simulate external logrotate renaming the file
    assert(os.rename(path, rotated))

    ngx.var.connection_requests = "2"
    audit.write_one()
    periodic_timers[1].cb(false)
    assert(#read_lines(rotated) == 1, "rotated file should retain batch 1")
    assert(#read_lines(path) == 1, "new file at FILE_PATH should receive batch 2")

    -- Simulate disk/open failure during flush: degrades to ngx.ERR, counts lost batch, does not crash
    ngx.var.connection_requests = "3"
    audit.write_one()
    ngx.var.connection_requests = "4"
    audit.write_one()
    force_io_open_fail = true
    local ok, err = audit.flush()
    force_io_open_fail = false
    assert(ok == false and err:find("simulated I/O error", 1, true), "expected flush failure")
    assert(audit._stats().buffered_lines == 0, "failed batch must not leak in buffer")
    assert(audit._stats().dropped_total == 2, "failed flush must count lost batch lines in dropped_total")

    local found_err = false
    for _, l in ipairs(logs) do
        if l.level == ngx.ERR
           and l.msg:find("audit flush failed", 1, true)
           and l.msg:find("dropped_lines=2", 1, true)
           and l.msg:find("total_dropped=2", 1, true) then
            found_err = true
        end
    end
    assert(found_err, "disk failure during flush must log ngx.ERR with dropped_lines and total_dropped")

    os.remove(path)
    os.remove(rotated)
end

-- ---------------------------------------------------------------------------
-- Test 10: Lone oversized record (> max_buffer_bytes) is still deliverable
-- ---------------------------------------------------------------------------
do
    reset_harness()
    local path = temp_path("oversized_lone")
    audit.bootstrap({
        file_path = path,
        batch_max_lines = 100,
        batch_max_bytes = 100000,
        max_buffer_lines = 100,
        max_buffer_bytes = 64, -- smaller than a single http_request line
    })
    audit.init_worker()
    io_open_calls = 0

    ngx.var.connection_requests = "1"
    audit.write_one()
    assert(audit._stats().buffered_lines == 1, "lone oversized line should be accepted when buffer is empty")
    assert(audit._stats().dropped_total == 0, "lone oversized line must not be dropped")
    assert(#at_timers == 1, "lone oversized line should schedule immediate flush")

    -- A second line while the oversized line is still buffered should be dropped
    ngx.var.connection_requests = "2"
    audit.write_one()
    assert(audit._stats().buffered_lines == 1, "second line must be rejected while buffer exceeds max_buffer_bytes")
    assert(audit._stats().dropped_total == 1, "second line should be counted as dropped")

    -- Immediate flush writes the oversized line cleanly
    at_timers[1].cb(false)
    local lines = read_lines(path)
    assert(#lines == 1, "expected oversized line to be flushed")
    assert(lines[1]:find('"request_id":"10-1"', 1, true))

    os.remove(path)
end

-- ---------------------------------------------------------------------------
-- Test 11: Recurring periodic timer survives unexpected Lua errors via pcall
-- ---------------------------------------------------------------------------
do
    reset_harness()
    local path = temp_path("timer_pcall")
    audit.bootstrap({ file_path = path })
    audit.init_worker()
    io_open_calls = 0

    ngx.var.connection_requests = "1"
    audit.write_one()

    force_io_open_throw = true
    local ok = pcall(periodic_timers[1].cb, false)
    force_io_open_throw = false
    assert(ok == true, "periodic_flush must catch unexpected errors so ngx.timer.every is not cancelled")

    local found_unexpected = false
    for _, l in ipairs(logs) do
        if l.level == ngx.ERR and l.msg:find("audit flush unexpected error", 1, true) then
            found_unexpected = true
        end
    end
    assert(found_unexpected, "unexpected flush error must be logged at ngx.ERR")

    -- Subsequent tick continues draining normally
    ngx.var.connection_requests = "2"
    audit.write_one()
    periodic_timers[1].cb(false)
    local lines = read_lines(path)
    assert(#lines == 1 and lines[1]:find('"request_id":"10-2"', 1, true),
        "subsequent periodic ticks should still flush normally")

    os.remove(path)
end

print("cube-egress audit_test.lua PASS")
