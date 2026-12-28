package.path = "./lua/?.lua;" .. package.path

_G.ngx = {
    var = {
        remote_addr = "192.168.1.8",
        remote_port = "54321",
        server_addr = "10.99.1.1",
        server_port = "443",
    },
}

local bpf_session = require "bpf_session"

-- No matching request socket exists in this unit process, so fallback
-- stays closed.
assert(bpf_session.l3_fallback_allowed() == false)

print("cube-egress bpf_session_test.lua PASS")
