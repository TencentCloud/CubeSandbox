-- Shared IPv4 parsing for sandbox policies and original destinations.
local M = {}

function M.parse(s)
    if type(s) ~= "string" then return nil end
    local a, b, c, d = string.match(s, "^([0-9]+)%.([0-9]+)%.([0-9]+)%.([0-9]+)$")
    if not a then return nil end
    local octets = {a, b, c, d}
    local acc = 0
    for i = 1, 4 do
        local o = octets[i]
        if #o > 1 and string.sub(o, 1, 1) == "0" then return nil end
        local n = tonumber(o)
        if not n or n < 0 or n > 255 then return nil end
        acc = acc * 256 + n
    end
    return acc
end

function M.parse_cidr(s)
    if type(s) ~= "string" then return nil end
    local ip_str, prefix_str = string.match(s, "^([^/]+)/([0-9]+)$")
    local prefix
    if ip_str then
        if #prefix_str > 1 and string.sub(prefix_str, 1, 1) == "0" then return nil end
        prefix = tonumber(prefix_str)
        if not prefix or prefix < 0 or prefix > 32 then return nil end
    else
        ip_str = s
        prefix = 32
    end
    local ip_u32 = M.parse(ip_str)
    if not ip_u32 then return nil end
    if prefix == 0 then
        return { net = 0, prefix = 0, div = 4294967296 }
    end
    local host_bits = 32 - prefix
    local div = 2 ^ host_bits
    local net = math.floor(ip_u32 / div)
    return { net = net, prefix = prefix, div = div }
end

function M.is_literal(s)
    return M.parse(s) ~= nil
end

return M
