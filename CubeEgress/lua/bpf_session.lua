-- CubeSandbox cube-egress — read the live L3 fallback verdict for this request.
--
-- Cubelet attaches a cgroup GETSOCKOPT program to the CubeEgress cgroup.
-- Each request calls getsockopt(SO_MARK) on the downstream socket; the BPF
-- program recomputes classify_l3_allowed() from the current policy maps and
-- returns L3_FALLBACK_ALLOW when L3 would SNAT this destination. A missing
-- hook, a missing socket, or any other mark fails closed. CubeEgress never
-- opens bpffs.

local ffi = require "ffi"

local _M = {}

local SOL_SOCKET = 1
local SO_MARK = 36
-- Keep in sync with CubeNet/src/cubevs.h L3_FALLBACK_ALLOW_MARK.
local L3_FALLBACK_ALLOW = 0x63754245

ffi.cdef[[
int getsockopt(int sockfd, int level, int optname, void *optval, unsigned int *optlen);
int getpeername(int sockfd, void *addr, unsigned int *addrlen);
int getsockname(int sockfd, void *addr, unsigned int *addrlen);
typedef struct DIR DIR;
struct dirent {
    unsigned long d_ino;
    unsigned long d_off;
    unsigned short d_reclen;
    unsigned char d_type;
    char d_name[256];
};
DIR *opendir(const char *name);
struct dirent *readdir(DIR *dirp);
int closedir(DIR *dirp);
]]

local function parse_ipv4(addr)
    local family = addr[0] + addr[1] * 256
    if family ~= 2 then
        return nil
    end
    local port = addr[2] * 256 + addr[3]
    local ip = string.format("%d.%d.%d.%d", addr[4], addr[5], addr[6], addr[7])
    return ip, port
end

local function fd_matches_request(fd)
    local peer = ffi.new("unsigned char[16]")
    local local_addr = ffi.new("unsigned char[16]")
    local peer_len = ffi.new("unsigned int[1]", 16)
    local local_len = ffi.new("unsigned int[1]", 16)
    if ffi.C.getpeername(fd, peer, peer_len) ~= 0 then
        return false
    end
    if ffi.C.getsockname(fd, local_addr, local_len) ~= 0 then
        return false
    end
    local peer_ip, peer_port = parse_ipv4(peer)
    local local_ip, local_port = parse_ipv4(local_addr)
    if not peer_ip or not local_ip then
        return false
    end
    return peer_ip == ngx.var.remote_addr
        and peer_port == tonumber(ngx.var.remote_port)
        and local_ip == ngx.var.server_addr
        and local_port == tonumber(ngx.var.server_port)
end

local function request_fd()
    local dir = ffi.C.opendir("/proc/self/fd")
    if dir == nil then
        return nil
    end
    local found
    while true do
        local ent = ffi.C.readdir(dir)
        if ent == nil then
            break
        end
        local name = ffi.string(ent.d_name)
        local fd = tonumber(name)
        if fd and fd_matches_request(fd) then
            found = fd
            break
        end
    end
    ffi.C.closedir(dir)
    return found
end

function _M.l3_fallback_allowed()
    local fd = request_fd()
    if not fd then
        return false
    end
    local mark = ffi.new("int[1]")
    local optlen = ffi.new("unsigned int[1]", ffi.sizeof("int"))
    local rc = ffi.C.getsockopt(fd, SOL_SOCKET, SO_MARK, mark, optlen)
    if rc ~= 0 then
        return false
    end
    return mark[0] == L3_FALLBACK_ALLOW
end

return _M
