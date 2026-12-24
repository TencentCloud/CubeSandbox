-- CubeSandbox cube-egress — read CubeVS ingress sessions for L3 fallback.
--
-- Master opens the pinned ingress_sessions map read-only in init_by_lua,
-- before workers drop to uid 8049. Workers inherit the fd and look up the
-- L3 fallback bit CubeVS stamped on the L7 ingress session.
-- Pins stay root:root 0600; workers never need CAP_BPF.

local ffi = require "ffi"
local bit = require "bit"

local _M = {}

local BPF_MAP_LOOKUP_ELEM = 1
local BPF_OBJ_GET = 7
local BPF_F_RDONLY = 8
local IPPROTO_TCP = 6
local L3_FALLBACK_ALLOW = 1
local pin_dir = "/sys/fs/bpf"
-- Cubelet may still be pinning maps when CubeEgress starts. Wait up to
-- 60s for OBJ_GET to succeed, then fail closed.
local OPEN_ATTEMPTS = 300
local OPEN_RETRY_MS = 200

ffi.cdef[[
long syscall(long number, ...);
struct timespec {
    long tv_sec;
    long tv_nsec;
};
int nanosleep(const struct timespec *req, struct timespec *rem);
]]

local ingress_fd = -1
local open_attempts = OPEN_ATTEMPTS
local open_retry_ms = OPEN_RETRY_MS

local function bpf_syscall_nr()
    if ffi.arch == "x64" then
        return 321
    end
    if ffi.arch == "arm64" then
        return 280
    end
    return nil
end

local function bpf(cmd, attr, size)
    local nr = bpf_syscall_nr()
    if not nr then
        return -1
    end
    -- LuaJIT varargs must be passed as C longs; bare Lua numbers make
    -- bpf() return EINVAL even when the attr is well-formed.
    return tonumber(ffi.C.syscall(
        ffi.cast("long", nr),
        ffi.cast("long", cmd),
        attr,
        ffi.cast("unsigned int", size)))
end

local function obj_get(path)
    local pathname = ffi.new("char[?]", #path + 1)
    ffi.copy(pathname, path)
    local attr = ffi.new("uint8_t[16]")
    ffi.fill(attr, 16)
    local ptr = ffi.cast("uint64_t *", attr)
    ptr[0] = tonumber(ffi.cast("intptr_t", pathname))
    -- bpf_attr.file_flags sits at offset 12. A read-only fd can lookup
    -- l3_fallback and cannot update or delete session map entries.
    ffi.cast("uint32_t *", attr + 12)[0] = BPF_F_RDONLY
    local fd = bpf(BPF_OBJ_GET, attr, 16)
    if fd < 0 then
        return -1
    end
    return fd
end

local function map_lookup(fd, key, key_len, value, value_len)
    if fd < 0 then
        return false
    end
    local attr = ffi.new("uint8_t[32]")
    ffi.fill(attr, 32)
    local u32 = ffi.cast("uint32_t *", attr)
    local u64 = ffi.cast("uint64_t *", attr)
    u32[0] = fd
    u64[1] = tonumber(ffi.cast("intptr_t", key))
    u64[2] = tonumber(ffi.cast("intptr_t", value))
    return bpf(BPF_MAP_LOOKUP_ELEM, attr, 32) == 0
end

function _M.ipv4_nbo(s)
    if type(s) ~= "string" then
        return nil
    end
    local a, b, c, d = string.match(s, "^(%d+)%.(%d+)%.(%d+)%.(%d+)$")
    if not a then
        return nil
    end
    a, b, c, d = tonumber(a), tonumber(b), tonumber(c), tonumber(d)
    if not a or a > 255 or b > 255 or c > 255 or d > 255 then
        return nil
    end
    return a + b * 256 + c * 65536 + d * 16777216
end

function _M.htons(port)
    port = tonumber(port)
    if not port or port < 0 or port > 65535 then
        return nil
    end
    return bit.rshift(bit.bswap(port), 16)
end

-- Ingress key as CubeVS writes it for an L7 flow: original destination
-- is the client-facing source of the reverse tuple, sandbox is dest.
function _M.ingress_key(dst_ip, dst_port, sandbox_ip, sandbox_port)
    local src = _M.ipv4_nbo(dst_ip)
    local dst = _M.ipv4_nbo(sandbox_ip)
    local sport = _M.htons(dst_port)
    local dport = _M.htons(sandbox_port)
    if not src or not dst or not sport or not dport then
        return nil
    end
    local key = ffi.new("uint8_t[20]")
    ffi.fill(key, 20)
    local u32 = ffi.cast("uint32_t *", key)
    local u16 = ffi.cast("uint16_t *", key)
    u32[0] = src
    u32[1] = dst
    u16[4] = sport
    u16[5] = dport
    u32[3] = 0
    key[16] = IPPROTO_TCP
    return key
end

local function sleep_ms(ms)
    if not ms or ms <= 0 then
        return
    end
    local ts = ffi.new("struct timespec")
    ts.tv_sec = math.floor(ms / 1000)
    ts.tv_nsec = (ms % 1000) * 1000000
    ffi.C.nanosleep(ts, nil)
end

-- Open the pinned ingress_sessions map. Cubelet may still be pinning maps
-- when CubeEgress starts, so wait for the pin. A remaining failure is fatal:
-- L3 fallback cannot run without this fd, and serving with fallback closed
-- would deny shared-IP traffic that L3 policy allows.
function _M.open()
    if ingress_fd >= 0 then
        return true
    end
    local path = pin_dir .. "/ingress_sessions"
    for attempt = 1, open_attempts do
        ingress_fd = obj_get(path)
        if ingress_fd >= 0 then
            if ngx and ngx.log then
                ngx.log(ngx.INFO, "[bpf_session] opened ingress_sessions fd=", ingress_fd)
            end
            return true
        end
        if ngx and ngx.log and (attempt == 1 or attempt == open_attempts or attempt % 25 == 0) then
            ngx.log(ngx.WARN, "[bpf_session] open ingress_sessions failed attempt=",
                    attempt, "/", open_attempts)
        end
        if attempt < open_attempts then
            sleep_ms(open_retry_ms)
        end
    end
    error("[bpf_session] ingress_sessions unavailable after " .. tostring(open_attempts) .. " attempts")
end

function _M.ready()
    return ingress_fd >= 0
end

-- Test hook: inject an already-opened fd.
function _M._set_fds(ingress)
    ingress_fd = ingress or -1
end

-- Test hook: drop the cached fd so open() can run again.
function _M._reset()
    ingress_fd = -1
end

-- Test hook: point open() at a different pin directory.
function _M._set_pin_dir(dir)
    pin_dir = dir or "/sys/fs/bpf"
end

-- Test hook: shrink retry so a missing pin fails quickly.
function _M._set_open_retry(attempts, delay_ms)
    open_attempts = attempts or OPEN_ATTEMPTS
    open_retry_ms = delay_ms or OPEN_RETRY_MS
end

function _M.l3_fallback_allowed(sandbox_ip, sandbox_port, dst_ip, dst_port)
    if not _M.ready() then
        return false
    end
    local ikey = _M.ingress_key(dst_ip, dst_port, sandbox_ip, sandbox_port)
    if not ikey then
        return false
    end
    local ival = ffi.new("uint8_t[16]")
    ffi.fill(ival, 16)
    if not map_lookup(ingress_fd, ikey, 20, ival, 16) then
        return false
    end
    -- ingress_session.l3_fallback sits after vm_port: 4+4+2 = 10.
    return ival[10] == L3_FALLBACK_ALLOW
end

return _M
