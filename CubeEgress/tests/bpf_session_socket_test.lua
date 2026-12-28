package.path = "./lua/?.lua;" .. package.path

local ffi = require "ffi"
local bpf_session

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

local listen_fd = ffi.C.socket(AF_INET, SOCK_STREAM, 0)
assert(listen_fd >= 0)
local bind_addr = sockaddr_in(127, 0, 0, 1, 0)
assert(ffi.C.bind(listen_fd, bind_addr, 16) == 0)
assert(ffi.C.listen(listen_fd, 1) == 0)

local local_addr = ffi.new("unsigned char[16]")
local local_len = ffi.new("unsigned int[1]", 16)
assert(ffi.C.getsockname(listen_fd, local_addr, local_len) == 0)
local listen_port = local_addr[2] * 256 + local_addr[3]

local client_fd = ffi.C.socket(AF_INET, SOCK_STREAM, 0)
assert(client_fd >= 0)
assert(ffi.C.connect(client_fd, sockaddr_in(127, 0, 0, 1, listen_port), 16) == 0)

local peer_addr = ffi.new("unsigned char[16]")
local peer_len = ffi.new("unsigned int[1]", 16)
local server_fd = ffi.C.accept(listen_fd, peer_addr, peer_len)
assert(server_fd >= 0)

local server_local = ffi.new("unsigned char[16]")
local server_local_len = ffi.new("unsigned int[1]", 16)
assert(ffi.C.getsockname(server_fd, server_local, server_local_len) == 0)
local server_port = server_local[2] * 256 + server_local[3]
local peer_port = peer_addr[2] * 256 + peer_addr[3]

_G.ngx = {
    var = {
        remote_addr = string.format("%d.%d.%d.%d", peer_addr[4], peer_addr[5], peer_addr[6], peer_addr[7]),
        remote_port = tostring(peer_port),
        server_addr = string.format("%d.%d.%d.%d", server_local[4], server_local[5], server_local[6], server_local[7]),
        server_port = tostring(server_port),
    },
}

bpf_session = require "bpf_session"

-- A matching request socket is found. Without the cgroup hook the kernel
-- SO_MARK is not the GETSOCKOPT allow mark, so fallback stays closed.
assert(bpf_session.l3_fallback_allowed() == false)

ngx.var.remote_port = tostring(peer_port + 1)
assert(bpf_session.l3_fallback_allowed() == false)

ffi.C.close(server_fd)
ffi.C.close(client_fd)
ffi.C.close(listen_fd)

print("cube-egress bpf_session_socket_test.lua PASS")
