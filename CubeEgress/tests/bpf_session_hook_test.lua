package.path = "./lua/?.lua;" .. package.path

local ffi = require "ffi"

ffi.cdef[[
int socket(int domain, int type, int protocol);
int bind(int sockfd, const void *addr, unsigned int addrlen);
int listen(int sockfd, int backlog);
int accept(int sockfd, void *addr, unsigned int *addrlen);
int connect(int sockfd, const void *addr, unsigned int addrlen);
int getsockname(int sockfd, void *addr, unsigned int *addrlen);
int close(int fd);
]]

local AF_INET = 2
local SOCK_STREAM = 1

local function sockaddr_in(ip_a, ip_b, ip_c, ip_d, port)
    local addr = ffi.new("unsigned char[16]")
    addr[0] = AF_INET
    addr[1] = 0
    addr[2] = bit.rshift(port, 8)
    addr[3] = bit.band(port, 0xff)
    addr[4] = ip_a
    addr[5] = ip_b
    addr[6] = ip_c
    addr[7] = ip_d
    return addr
end

local cgroup = os.getenv("CUBE_L3_FALLBACK_SOCKOPT_CGROUP")
assert(cgroup and cgroup ~= "", "CUBE_L3_FALLBACK_SOCKOPT_CGROUP is required")
local pid_file = io.open("/proc/self/stat", "r")
assert(pid_file)
local pid = pid_file:read("*n")
pid_file:close()
local procs = io.open(cgroup .. "/cgroup.procs", "w")
assert(procs, "cannot join cgroup " .. cgroup)
procs:write(tostring(pid))
procs:close()

-- Distinct addresses so the TPROXY tuple cannot hide behind identical IPs.
local listen_fd = ffi.C.socket(AF_INET, SOCK_STREAM, 0)
assert(listen_fd >= 0)
assert(ffi.C.bind(listen_fd, sockaddr_in(127, 0, 0, 2, 0), 16) == 0)
assert(ffi.C.listen(listen_fd, 1) == 0)

local local_addr = ffi.new("unsigned char[16]")
local local_len = ffi.new("unsigned int[1]", 16)
assert(ffi.C.getsockname(listen_fd, local_addr, local_len) == 0)
local listen_port = local_addr[2] * 256 + local_addr[3]

local client_fd = ffi.C.socket(AF_INET, SOCK_STREAM, 0)
assert(client_fd >= 0)
assert(ffi.C.bind(client_fd, sockaddr_in(127, 0, 0, 3, 0), 16) == 0)
assert(ffi.C.connect(client_fd, sockaddr_in(127, 0, 0, 2, listen_port), 16) == 0)

local peer_addr = ffi.new("unsigned char[16]")
local peer_len = ffi.new("unsigned int[1]", 16)
local server_fd = ffi.C.accept(listen_fd, peer_addr, peer_len)
assert(server_fd >= 0)

local server_local = ffi.new("unsigned char[16]")
local server_local_len = ffi.new("unsigned int[1]", 16)
assert(ffi.C.getsockname(server_fd, server_local, server_local_len) == 0)
local server_port = server_local[2] * 256 + server_local[3]
local peer_port = peer_addr[2] * 256 + peer_addr[3]

io.write(string.format("LISTEN %d.%d.%d.%d %d PEER %d.%d.%d.%d %d\n",
    server_local[4], server_local[5], server_local[6], server_local[7], server_port,
    peer_addr[4], peer_addr[5], peer_addr[6], peer_addr[7], peer_port))
io.flush()

local line = io.read("*l")
assert(line == "CHECK")

_G.ngx = {
    var = {
        remote_addr = string.format("%d.%d.%d.%d", peer_addr[4], peer_addr[5], peer_addr[6], peer_addr[7]),
        remote_port = tostring(peer_port),
        server_addr = string.format("%d.%d.%d.%d", server_local[4], server_local[5], server_local[6], server_local[7]),
        server_port = tostring(server_port),
    },
}

local bpf_session = require "bpf_session"
if bpf_session.l3_fallback_allowed() then
    print("ALLOW")
else
    print("DENY")
end

ffi.C.close(server_fd)
ffi.C.close(client_fd)
ffi.C.close(listen_fd)
