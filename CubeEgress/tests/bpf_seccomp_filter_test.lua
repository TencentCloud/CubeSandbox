package.path = "./lua/?.lua;" .. package.path

local bpf_session = require "bpf_session"

local BPF_LD_W_ABS = 0x20
local BPF_JMP_JEQ_K = 0x15
local BPF_RET_K = 0x06
local SECCOMP_RET_KILL_PROCESS = 0x80000000
local SECCOMP_RET_ERRNO_EPERM = 0x00050001
local SECCOMP_RET_ALLOW = 0x7fff0000
local AUDIT_ARCH_X86_64 = 0xC000003E
local AUDIT_ARCH_AARCH64 = 0xC00000B7
local BPF_MAP_LOOKUP_ELEM = 1
local BPF_MAP_UPDATE_ELEM = 2
local BPF_OBJ_GET = 7
local BPF_OBJ_GET_INFO_BY_FD = 15

local function bpf_syscall_nr()
    local ffi = require "ffi"
    if ffi.arch == "x64" then
        return 321
    end
    if ffi.arch == "arm64" then
        return 280
    end
    error("unsupported architecture")
end

local function audit_arch()
    local ffi = require "ffi"
    if ffi.arch == "x64" then
        return AUDIT_ARCH_X86_64
    end
    if ffi.arch == "arm64" then
        return AUDIT_ARCH_AARCH64
    end
    error("unsupported architecture")
end

local function load_u32(words, offset)
    local value = words[offset]
    assert(value ~= nil, "seccomp_data load out of range: " .. tostring(offset))
    return value
end

-- Evaluate the classic BPF program against a synthetic seccomp_data image.
local function eval_filter(insn, nr, arch, cmd)
    local lo = cmd % 4294967296
    local hi = math.floor(cmd / 4294967296)
    local words = {
        [0] = nr,
        [4] = arch,
        [16] = lo,
        [20] = hi,
    }
    local pc = 1
    local acc = 0
    for _ = 1, 32 do
        local op = insn[pc]
        assert(op ~= nil, "filter ran off the end at pc=" .. tostring(pc))
        if op.code == BPF_LD_W_ABS then
            acc = load_u32(words, op.k)
            pc = pc + 1
        elseif op.code == BPF_JMP_JEQ_K then
            if acc == op.k then
                pc = pc + 1 + op.jt
            else
                pc = pc + 1 + op.jf
            end
        elseif op.code == BPF_RET_K then
            return op.k
        else
            error("unexpected opcode " .. tostring(op.code))
        end
    end
    error("filter exceeded step limit")
end

local nr_bpf = bpf_syscall_nr()
local arch = audit_arch()
local master = bpf_session._build_bpf_filter(true)
local worker = bpf_session._build_bpf_filter(false)
assert(master ~= nil and worker ~= nil)
assert(#master == 13, "master filter length=" .. tostring(#master) .. ", want 13")
assert(#worker == 11, "worker filter length=" .. tostring(#worker) .. ", want 11")

assert(eval_filter(master, nr_bpf, arch, BPF_MAP_LOOKUP_ELEM) == SECCOMP_RET_ALLOW)
assert(eval_filter(master, nr_bpf, arch, BPF_OBJ_GET) == SECCOMP_RET_ALLOW)
assert(eval_filter(master, nr_bpf, arch, BPF_OBJ_GET_INFO_BY_FD) == SECCOMP_RET_ALLOW)
assert(eval_filter(master, nr_bpf, arch, BPF_MAP_UPDATE_ELEM) == SECCOMP_RET_ERRNO_EPERM)
assert(eval_filter(master, nr_bpf, arch, BPF_MAP_LOOKUP_ELEM + 4294967296) == SECCOMP_RET_ERRNO_EPERM)
assert(eval_filter(master, 1, arch, 0) == SECCOMP_RET_ALLOW)
assert(eval_filter(master, nr_bpf, arch + 1, BPF_MAP_LOOKUP_ELEM) == SECCOMP_RET_KILL_PROCESS)

assert(eval_filter(worker, nr_bpf, arch, BPF_MAP_LOOKUP_ELEM) == SECCOMP_RET_ALLOW)
assert(eval_filter(worker, nr_bpf, arch, BPF_OBJ_GET) == SECCOMP_RET_ERRNO_EPERM)
assert(eval_filter(worker, nr_bpf, arch, BPF_OBJ_GET_INFO_BY_FD) == SECCOMP_RET_ERRNO_EPERM)
assert(eval_filter(worker, nr_bpf, arch, BPF_MAP_UPDATE_ELEM) == SECCOMP_RET_ERRNO_EPERM)
assert(eval_filter(worker, nr_bpf, arch, BPF_MAP_LOOKUP_ELEM + 4294967296) == SECCOMP_RET_ERRNO_EPERM)
assert(eval_filter(worker, 1, arch, 0) == SECCOMP_RET_ALLOW)
assert(eval_filter(worker, nr_bpf, arch + 1, BPF_MAP_LOOKUP_ELEM) == SECCOMP_RET_KILL_PROCESS)

print("cube-egress bpf_seccomp_filter_test.lua PASS")
