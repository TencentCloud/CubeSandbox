package.path = "./lua/?.lua;" .. package.path

local ffi = require "ffi"
local bpf_session = require "bpf_session"

ffi.cdef[[
long syscall(long number, ...);
]]

local BPF_MAP_CREATE = 0
local BPF_MAP_UPDATE_ELEM = 2
local BPF_MAP_TYPE_HASH = 1
local KEY_SIZE = 20
local VALUE_SIZE = 16
local MAX_ENTRIES = 16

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
    return tonumber(ffi.C.syscall(
        ffi.cast("long", nr),
        ffi.cast("long", cmd),
        attr,
        ffi.cast("unsigned int", size)))
end

local function create_session_map()
    local attr = ffi.new("uint8_t[128]")
    ffi.fill(attr, 128)
    local u32 = ffi.cast("uint32_t *", attr)
    u32[0] = BPF_MAP_TYPE_HASH
    u32[1] = KEY_SIZE
    u32[2] = VALUE_SIZE
    u32[3] = MAX_ENTRIES
    return bpf(BPF_MAP_CREATE, attr, 128)
end

local function map_update(fd, key, value)
    local attr = ffi.new("uint8_t[32]")
    ffi.fill(attr, 32)
    local u32 = ffi.cast("uint32_t *", attr)
    local u64 = ffi.cast("uint64_t *", attr)
    u32[0] = fd
    u64[1] = tonumber(ffi.cast("intptr_t", key))
    u64[2] = tonumber(ffi.cast("intptr_t", value))
    return bpf(BPF_MAP_UPDATE_ELEM, attr, 32) == 0
end

local function session_value(fallback)
    local value = ffi.new("uint8_t[16]")
    ffi.fill(value, 16)
    value[10] = fallback
    return value
end

local map_fd = create_session_map()
if map_fd < 0 then
    if os.getenv("CUBE_EGRESS_REQUIRE_BPF") == "1" then
        error("cube-egress bpf_session_map_test.lua: BPF_MAP_CREATE unavailable")
    end
    print("cube-egress bpf_session_map_test.lua SKIP: BPF_MAP_CREATE unavailable")
    os.exit(0)
end

local allow_key = bpf_session.ingress_key("10.99.1.1", 443, "192.168.1.8", 54321)
local deny_key = bpf_session.ingress_key("10.99.1.1", 443, "192.168.1.8", 54322)
local missing_key_port = 54323
assert(allow_key ~= nil and deny_key ~= nil)
assert(map_update(map_fd, allow_key, session_value(1)))
assert(map_update(map_fd, deny_key, session_value(0)))

bpf_session._set_fds(map_fd)
assert(bpf_session.l3_fallback_allowed("192.168.1.8", 54321, "10.99.1.1", 443) == true)
assert(bpf_session.l3_fallback_allowed("192.168.1.8", 54322, "10.99.1.1", 443) == false)
assert(bpf_session.l3_fallback_allowed("192.168.1.8", missing_key_port, "10.99.1.1", 443) == false)

bpf_session._set_fds(-1)
assert(bpf_session.l3_fallback_allowed("192.168.1.8", 54321, "10.99.1.1", 443) == false)

print("cube-egress bpf_session_map_test.lua PASS")
