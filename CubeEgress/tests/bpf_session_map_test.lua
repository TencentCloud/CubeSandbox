package.path = "./lua/?.lua;" .. package.path

local ffi = require "ffi"
local bpf_session = require "bpf_session"

ffi.cdef[[
long syscall(long number, ...);
int getpid(void);
int mkdir(const char *path, unsigned int mode);
int rmdir(const char *path);
]]

local BPF_MAP_CREATE = 0
local BPF_MAP_UPDATE_ELEM = 2
local BPF_OBJ_PIN = 6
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

local function obj_pin(fd, path)
    local pathname = ffi.new("char[?]", #path + 1)
    ffi.copy(pathname, path)
    local attr = ffi.new("uint8_t[16]")
    ffi.fill(attr, 16)
    ffi.cast("uint64_t *", attr)[0] = tonumber(ffi.cast("intptr_t", pathname))
    ffi.cast("uint32_t *", attr + 8)[0] = fd
    return bpf(BPF_OBJ_PIN, attr, 16)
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

-- Replacing the export pin must make open() look up the new map.
local pin_dir = "/sys/fs/bpf/cube-egress-reopen-test-" .. tostring(ffi.C.getpid())
local pin_path = pin_dir .. "/ingress_sessions"
os.remove(pin_path)
ffi.C.rmdir(pin_dir)
assert(ffi.C.mkdir(pin_dir, 448) == 0, "mkdir test pin dir failed errno=" .. tostring(ffi.errno())) -- 0700
assert(obj_pin(map_fd, pin_path) == 0, "pin first map failed errno=" .. tostring(ffi.errno()))

local reopen_ok, reopen_err = pcall(function()
    bpf_session._reset()
    bpf_session._set_pin_dir(pin_dir)
    bpf_session._set_open_retry(2, 0)

    os.remove(pin_path)
    assert(bpf_session.open() == false)
    assert(bpf_session.ready() == false)
    assert(bpf_session.needs_reload() == false)
    assert(obj_pin(map_fd, pin_path) == 0, "pin after degraded start failed errno=" .. tostring(ffi.errno()))
    assert(bpf_session.needs_reload() == true)

    assert(bpf_session.open() == true)
    assert(bpf_session.needs_reload() == false)
    assert(bpf_session.l3_fallback_allowed("192.168.1.8", 54321, "10.99.1.1", 443) == true)

    local replacement_fd = create_session_map()
    assert(replacement_fd >= 0)
    assert(map_update(replacement_fd, allow_key, session_value(0)))
    os.remove(pin_path)
    assert(obj_pin(replacement_fd, pin_path) == 0, "pin replacement map failed errno=" .. tostring(ffi.errno()))
    assert(bpf_session.needs_reload() == true)
    assert(bpf_session.open() == true)
    assert(bpf_session.needs_reload() == false)
    assert(bpf_session.l3_fallback_allowed("192.168.1.8", 54321, "10.99.1.1", 443) == false)
end)
os.remove(pin_path)
ffi.C.rmdir(pin_dir)
bpf_session._reset()
bpf_session._set_pin_dir("/sys/fs/bpf")
if not reopen_ok then
    error(reopen_err)
end

print("cube-egress bpf_session_map_test.lua PASS")
