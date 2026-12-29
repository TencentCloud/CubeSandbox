-- CubeSandbox cube-egress — read CubeVS ingress sessions for L3 fallback.
--
-- Master opens the pinned ingress_sessions map read-only in init_by_lua,
-- then installs a seccomp filter that allows BPF_MAP_LOOKUP_ELEM,
-- BPF_OBJ_GET, and BPF_OBJ_GET_INFO_BY_FD. Worker 0 keeps that filter so
-- it can notice a replaced export pin and reload nginx. Other workers
-- inherit the map fd and tighten bpf() to lookup only. Pins stay
-- root:root 0600.

local ffi = require "ffi"
local bit = require "bit"

local _M = {}

local BPF_MAP_LOOKUP_ELEM = 1
local BPF_OBJ_GET = 7
local BPF_OBJ_GET_INFO_BY_FD = 15
local BPF_F_RDONLY = 8
local IPPROTO_TCP = 6
local L3_FALLBACK_ALLOW = 1
local pin_dir = "/sys/fs/bpf"
-- start.sh already waits a short window for the pin. open() only retries
-- briefly, then degrades: named L7 keeps serving and fallback stays closed.
local OPEN_ATTEMPTS = 5
local OPEN_RETRY_MS = 200

ffi.cdef[[
long syscall(long number, ...);
struct timespec {
    long tv_sec;
    long tv_nsec;
};
int nanosleep(const struct timespec *req, struct timespec *rem);
int close(int fd);
struct sock_filter {
    uint16_t code;
    uint8_t jt;
    uint8_t jf;
    uint32_t k;
};
struct sock_fprog {
    unsigned short len;
    struct sock_filter *filter;
};
]]

local ingress_fd = -1
local ingress_map_id = nil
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

local function close_fd(fd)
    if fd and fd >= 0 then
        ffi.C.close(fd)
    end
end

-- bpf_map_info.id sits at offset 4. Used to tell a replaced export pin
-- from the map this process already opened.
local function map_id(fd)
    if not fd or fd < 0 then
        return nil
    end
    local info = ffi.new("uint8_t[64]")
    ffi.fill(info, 64)
    local attr = ffi.new("uint8_t[16]")
    ffi.fill(attr, 16)
    local u32 = ffi.cast("uint32_t *", attr)
    local u64 = ffi.cast("uint64_t *", attr)
    u32[0] = fd
    u32[1] = 64
    u64[1] = tonumber(ffi.cast("intptr_t", info))
    if bpf(BPF_OBJ_GET_INFO_BY_FD, attr, 16) ~= 0 then
        return nil
    end
    return ffi.cast("uint32_t *", info)[1]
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

-- Open the pinned ingress_sessions map. A missing pin is not fatal:
-- named L7 rules do not need this map. Fallback stays closed until the
-- pin appears and worker 0 reloads nginx.
--
-- Always re-OBJ_GET: nginx reload and a replaced export pin must pick up
-- the live map instead of keeping a stale fd from a previous open().
function _M.open()
    local path = pin_dir .. "/ingress_sessions"
    for attempt = 1, open_attempts do
        local fd = obj_get(path)
        if fd >= 0 then
            if ingress_fd >= 0 and ingress_fd ~= fd then
                close_fd(ingress_fd)
            end
            ingress_fd = fd
            ingress_map_id = map_id(fd)
            if ngx and ngx.log then
                ngx.log(ngx.INFO, "[bpf_session] opened ingress_sessions fd=", ingress_fd,
                        " id=", tostring(ingress_map_id))
            end
            return true
        end
        if ngx and ngx.log and (attempt == 1 or attempt == open_attempts) then
            ngx.log(ngx.WARN, "[bpf_session] open ingress_sessions failed attempt=",
                    attempt, "/", open_attempts)
        end
        if attempt < open_attempts then
            sleep_ms(open_retry_ms)
        end
    end
    if ngx and ngx.log then
        ngx.log(ngx.ERR, "[bpf_session] ingress_sessions unavailable; named L7 continues, L3 fallback closed")
    end
    return false
end

-- True when worker 0 should reload nginx: the export pin appeared after a
-- degraded start, or it now names a different map than the fd this process
-- is looking up. A still-missing pin is not a reload trigger.
function _M.needs_reload()
    local fd = obj_get(pin_dir .. "/ingress_sessions")
    if fd < 0 then
        return false
    end
    local id = map_id(fd)
    close_fd(fd)
    if ingress_fd < 0 then
        return true
    end
    if id == nil or ingress_map_id == nil then
        return false
    end
    return id ~= ingress_map_id
end

function _M.pin_replaced()
    return _M.needs_reload()
end

function _M.ready()
    return ingress_fd >= 0
end

-- Test hook: inject an already-opened fd.
function _M._set_fds(ingress)
    ingress_fd = ingress or -1
    ingress_map_id = map_id(ingress_fd)
end

-- Test hook: drop the cached fd so open() can run again.
function _M._reset()
    if ingress_fd >= 0 then
        close_fd(ingress_fd)
    end
    ingress_fd = -1
    ingress_map_id = nil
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

-- Classic BPF / seccomp constants. amd64 and arm64 are little-endian, so
-- args[0] low/high 32-bit halves sit at offsets 16 and 20.
local PR_SET_NO_NEW_PRIVS = 38
local PR_SET_SECCOMP = 22
local SECCOMP_MODE_FILTER = 2
local SECCOMP_RET_KILL_PROCESS = 0x80000000
local SECCOMP_RET_ERRNO_EPERM = 0x00050001
local SECCOMP_RET_ALLOW = 0x7fff0000
local AUDIT_ARCH_X86_64 = 0xC000003E
local AUDIT_ARCH_AARCH64 = 0xC00000B7
local BPF_LD_W_ABS = 0x20
local BPF_JMP_JEQ_K = 0x15
local BPF_RET_K = 0x06
local SECCOMP_DATA_NR = 0
local SECCOMP_DATA_ARCH = 4
local SECCOMP_DATA_ARG0_LO = 16
local SECCOMP_DATA_ARG0_HI = 20

-- Keep the installed program alive for the process lifetime. The kernel
-- copies the filter, but LuaJIT must not collect it during prctl.
local installed_filters = nil
local installed_prog = nil

local function prctl_syscall_nr()
    if ffi.arch == "x64" then
        return 157
    end
    if ffi.arch == "arm64" then
        return 167
    end
    return nil
end

local function audit_arch()
    if ffi.arch == "x64" then
        return AUDIT_ARCH_X86_64
    end
    if ffi.arch == "arm64" then
        return AUDIT_ARCH_AARCH64
    end
    return nil
end

local function bpf_stmt(code, k)
    return { code = code, jt = 0, jf = 0, k = k }
end

local function bpf_jump(code, k, jt, jf)
    return { code = code, jt = jt, jf = jf, k = k }
end

-- allow_obj_get: master and worker 0 keep LOOKUP, OBJ_GET, and
-- OBJ_GET_INFO_BY_FD so reload can reopen the pin and detect a replaced
-- map. Other workers allow LOOKUP only.
local function build_bpf_filter(allow_obj_get)
    local nr_bpf = bpf_syscall_nr()
    local arch = audit_arch()
    if not nr_bpf or not arch then
        return nil, "unsupported architecture for bpf seccomp"
    end

    local insn
    if allow_obj_get then
        -- 0 arch; 1 jeq; 2 kill; 3 nr; 4 jeq bpf; 5 ld hi; 6 jeq 0;
        -- 7 ld lo; 8 jeq 1; 9 jeq 7; 10 jeq 15; 11 errno; 12 allow
        insn = {
            bpf_stmt(BPF_LD_W_ABS, SECCOMP_DATA_ARCH),
            bpf_jump(BPF_JMP_JEQ_K, arch, 1, 0),
            bpf_stmt(BPF_RET_K, SECCOMP_RET_KILL_PROCESS),
            bpf_stmt(BPF_LD_W_ABS, SECCOMP_DATA_NR),
            bpf_jump(BPF_JMP_JEQ_K, nr_bpf, 0, 7),
            bpf_stmt(BPF_LD_W_ABS, SECCOMP_DATA_ARG0_HI),
            bpf_jump(BPF_JMP_JEQ_K, 0, 0, 4),
            bpf_stmt(BPF_LD_W_ABS, SECCOMP_DATA_ARG0_LO),
            bpf_jump(BPF_JMP_JEQ_K, BPF_MAP_LOOKUP_ELEM, 3, 0),
            bpf_jump(BPF_JMP_JEQ_K, BPF_OBJ_GET, 2, 0),
            bpf_jump(BPF_JMP_JEQ_K, BPF_OBJ_GET_INFO_BY_FD, 1, 0),
            bpf_stmt(BPF_RET_K, SECCOMP_RET_ERRNO_EPERM),
            bpf_stmt(BPF_RET_K, SECCOMP_RET_ALLOW),
        }
    else
        -- 0 arch; 1 jeq; 2 kill; 3 nr; 4 jeq bpf; 5 ld hi; 6 jeq 0;
        -- 7 ld lo; 8 jeq 1; 9 errno; 10 allow
        insn = {
            bpf_stmt(BPF_LD_W_ABS, SECCOMP_DATA_ARCH),
            bpf_jump(BPF_JMP_JEQ_K, arch, 1, 0),
            bpf_stmt(BPF_RET_K, SECCOMP_RET_KILL_PROCESS),
            bpf_stmt(BPF_LD_W_ABS, SECCOMP_DATA_NR),
            bpf_jump(BPF_JMP_JEQ_K, nr_bpf, 0, 5),
            bpf_stmt(BPF_LD_W_ABS, SECCOMP_DATA_ARG0_HI),
            bpf_jump(BPF_JMP_JEQ_K, 0, 0, 2),
            bpf_stmt(BPF_LD_W_ABS, SECCOMP_DATA_ARG0_LO),
            bpf_jump(BPF_JMP_JEQ_K, BPF_MAP_LOOKUP_ELEM, 1, 0),
            bpf_stmt(BPF_RET_K, SECCOMP_RET_ERRNO_EPERM),
            bpf_stmt(BPF_RET_K, SECCOMP_RET_ALLOW),
        }
    end
    return insn
end

-- Test hook: build the classic BPF program without installing it.
function _M._build_bpf_filter(allow_obj_get)
    return build_bpf_filter(allow_obj_get)
end

local function prctl(option, arg2, arg3, arg4, arg5)
    local nr = prctl_syscall_nr()
    if not nr then
        return -1
    end
    return tonumber(ffi.C.syscall(
        ffi.cast("long", nr),
        ffi.cast("long", option),
        arg2,
        arg3,
        arg4 or ffi.cast("long", 0),
        arg5 or ffi.cast("long", 0)))
end

local function install_bpf_filter(allow_obj_get)
    local insn, err = build_bpf_filter(allow_obj_get)
    if not insn then
        error("[bpf_session] " .. err)
    end

    local filters = ffi.new("struct sock_filter[?]", #insn)
    for i = 1, #insn do
        filters[i - 1].code = insn[i].code
        filters[i - 1].jt = insn[i].jt
        filters[i - 1].jf = insn[i].jf
        filters[i - 1].k = insn[i].k
    end
    local prog = ffi.new("struct sock_fprog")
    prog.len = #insn
    prog.filter = filters

    if prctl(PR_SET_NO_NEW_PRIVS, ffi.cast("long", 1), ffi.cast("long", 0)) ~= 0 then
        error("[bpf_session] PR_SET_NO_NEW_PRIVS failed errno=" .. tostring(ffi.errno()))
    end
    if prctl(PR_SET_SECCOMP, ffi.cast("long", SECCOMP_MODE_FILTER),
            ffi.cast("intptr_t", ffi.cast("void *", prog))) ~= 0 then
        error("[bpf_session] PR_SET_SECCOMP failed errno=" .. tostring(ffi.errno()))
    end

    installed_filters = filters
    installed_prog = prog
    if ngx and ngx.log then
        if allow_obj_get then
            ngx.log(ngx.INFO, "[bpf_session] master bpf seccomp allows lookup+obj_get+map_info")
        else
            ngx.log(ngx.INFO, "[bpf_session] worker bpf seccomp allows lookup only")
        end
    end
    return true
end

-- Master filter: bpf() may LOOKUP or OBJ_GET. Install after open().
function _M.restrict_master()
    return install_bpf_filter(true)
end

-- Worker filter: bpf() may LOOKUP only. Install in init_worker_by_lua.
function _M.restrict_worker()
    return install_bpf_filter(false)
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
