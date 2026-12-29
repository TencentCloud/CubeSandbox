package.path = "./lua/?.lua;" .. package.path

local ffi = require "ffi"
local bpf_session = require "bpf_session"

assert(bpf_session.ipv4_nbo("10.99.1.1") == 10 + 99 * 256 + 1 * 65536 + 1 * 16777216)
assert(bpf_session.htons(443) == 0xBB01)
assert(bpf_session.htons(80) == 0x5000)

local key = bpf_session.ingress_key("10.99.1.1", 443, "192.168.1.8", 54321)
assert(key ~= nil)
local u32 = ffi.cast("uint32_t *", key)
local u16 = ffi.cast("uint16_t *", key)
assert(u32[0] == bpf_session.ipv4_nbo("10.99.1.1"))
assert(u32[1] == bpf_session.ipv4_nbo("192.168.1.8"))
assert(u16[4] == bpf_session.htons(443))
assert(u16[5] == bpf_session.htons(54321))
assert(u32[3] == 0)
assert(key[16] == 6)

bpf_session._set_fds(-1)
assert(bpf_session.l3_fallback_allowed("192.168.1.8", 54321, "10.99.1.1", 443) == false)

bpf_session._reset()
bpf_session._set_pin_dir("/tmp/cube-egress-missing-bpf-pin")
bpf_session._set_open_retry(2, 0)
local ok, err = pcall(bpf_session.open)
assert(ok == false)
assert(type(err) == "string" and string.find(err, "ingress_sessions unavailable", 1, true))
assert(bpf_session.ready() == false)

bpf_session._reset()
bpf_session._set_pin_dir("/sys/fs/bpf")
bpf_session._set_open_retry(2, 0)
ok, err = pcall(bpf_session.open)
if ok then
    assert(bpf_session.ready() == true)
    assert(bpf_session.open() == true)
else
    assert(type(err) == "string" and string.find(err, "ingress_sessions unavailable", 1, true))
    assert(bpf_session.ready() == false)
end

print("cube-egress bpf_session_test.lua PASS")
