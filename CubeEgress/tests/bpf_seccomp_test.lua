package.path = "./lua/?.lua;" .. package.path

local ffi = require "ffi"
local bpf_session = require "bpf_session"

ffi.cdef[[
long syscall(long number, ...);
int getpid(void);
]]

local BPF_MAP_CREATE = 0
local BPF_MAP_LOOKUP_ELEM = 1
local BPF_MAP_UPDATE_ELEM = 2
local BPF_OBJ_PIN = 6
local BPF_OBJ_GET = 7
local BPF_MAP_TYPE_HASH = 1
local EPERM = 1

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
    u32[1] = 20
    u32[2] = 16
    u32[3] = 16
    return bpf(BPF_MAP_CREATE, attr, 128)
end

local function map_lookup(fd, key, value)
    local attr = ffi.new("uint8_t[32]")
    ffi.fill(attr, 32)
    local u32 = ffi.cast("uint32_t *", attr)
    local u64 = ffi.cast("uint64_t *", attr)
    u32[0] = fd
    u64[1] = tonumber(ffi.cast("intptr_t", key))
    u64[2] = tonumber(ffi.cast("intptr_t", value))
    return bpf(BPF_MAP_LOOKUP_ELEM, attr, 32)
end

local function map_update(fd, key, value)
    local attr = ffi.new("uint8_t[32]")
    ffi.fill(attr, 32)
    local u32 = ffi.cast("uint32_t *", attr)
    local u64 = ffi.cast("uint64_t *", attr)
    u32[0] = fd
    u64[1] = tonumber(ffi.cast("intptr_t", key))
    u64[2] = tonumber(ffi.cast("intptr_t", value))
    return bpf(BPF_MAP_UPDATE_ELEM, attr, 32)
end

local function obj_get(path)
    local pathname = ffi.new("char[?]", #path + 1)
    ffi.copy(pathname, path)
    local attr = ffi.new("uint8_t[16]")
    ffi.fill(attr, 16)
    ffi.cast("uint64_t *", attr)[0] = tonumber(ffi.cast("intptr_t", pathname))
    return bpf(BPF_OBJ_GET, attr, 16)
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

local function assert_eperm(rc, what)
    assert(rc < 0, what .. " unexpectedly succeeded")
    assert(ffi.errno() == EPERM, what .. " errno=" .. tostring(ffi.errno()) .. ", want EPERM")
end

local map_fd = create_session_map()
if map_fd < 0 then
    if os.getenv("CUBE_EGRESS_REQUIRE_BPF") == "1" then
        error("cube-egress bpf_seccomp_test.lua: BPF_MAP_CREATE unavailable")
    end
    print("cube-egress bpf_seccomp_test.lua SKIP: BPF_MAP_CREATE unavailable")
    os.exit(0)
end

local key = bpf_session.ingress_key("10.99.1.1", 443, "192.168.1.8", 54321)
local value = ffi.new("uint8_t[16]")
ffi.fill(value, 16)
value[10] = 1
local update_attr = ffi.new("uint8_t[32]")
ffi.fill(update_attr, 32)
do
    local u32 = ffi.cast("uint32_t *", update_attr)
    local u64 = ffi.cast("uint64_t *", update_attr)
    u32[0] = map_fd
    u64[1] = tonumber(ffi.cast("intptr_t", key))
    u64[2] = tonumber(ffi.cast("intptr_t", value))
    assert(bpf(BPF_MAP_UPDATE_ELEM, update_attr, 32) == 0)
end

bpf_session._set_fds(map_fd)
assert(bpf_session.l3_fallback_allowed("192.168.1.8", 54321, "10.99.1.1", 443) == true)

-- Pin a private object so master OBJ_GET does not depend on CubeVS pins.
local pin_path = "/sys/fs/bpf/cube-egress-seccomp-test-" .. tostring(ffi.C.getpid())
os.remove(pin_path)
assert(obj_pin(map_fd, pin_path) == 0, "pin test map failed errno=" .. tostring(ffi.errno()))

local ok, err = pcall(function()
    assert(bpf_session.restrict_master() == true)

    local lookup_value = ffi.new("uint8_t[16]")
    assert(map_lookup(map_fd, key, lookup_value) == 0)
    assert(lookup_value[10] == 1)
    assert_eperm(map_update(map_fd, key, value), "master UPDATE")
    assert_eperm(create_session_map(), "master MAP_CREATE")
    assert_eperm(bpf(BPF_MAP_LOOKUP_ELEM + 4294967296, update_attr, 32), "master high-bit LOOKUP")

    local pin_fd = obj_get(pin_path)
    assert(pin_fd >= 0, "master OBJ_GET test pin failed errno=" .. tostring(ffi.errno()))

    assert(bpf_session.restrict_worker() == true)
    assert(map_lookup(map_fd, key, lookup_value) == 0)
    assert_eperm(obj_get(pin_path), "worker OBJ_GET")
    assert_eperm(map_update(map_fd, key, value), "worker UPDATE")
    assert_eperm(bpf(BPF_MAP_LOOKUP_ELEM + 4294967296, update_attr, 32), "worker high-bit LOOKUP")
    assert(bpf_session.l3_fallback_allowed("192.168.1.8", 54321, "10.99.1.1", 443) == true)
end)
os.remove(pin_path)
if not ok then
    error(err)
end
print("cube-egress bpf_seccomp_test.lua PASS")
