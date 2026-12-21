-- Shared HTTP / stream policy-set selection. A score selects a set, never
-- a particular rule: only the subsequent ordered walk can authorize a rule.
local port_scheme = require "port_scheme"
local ipv4 = require "ipv4"

local _M = {}

local function canonical(name)
    if type(name) ~= "string" then return nil end
    return (name:lower():gsub("%.$", ""))
end
_M.canonical = canonical

-- Compare just the name, leaving the original Host header intact upstream.
-- A suffix confirms an already known port; it never selects a listener.
function _M.authority_host(raw, expected_port)
    if type(raw) ~= "string" or raw == "" then return nil end
    if not raw:find(":", 1, true) then return raw end
    local host, port = raw:match("^([^:]+):(%d+)$")
    if not host or tonumber(port) ~= expected_port then return nil end
    return host
end

function _M.rule_host(match, tuples)
    local raw = match.host
    if type(raw) ~= "string" or not raw:find(":", 1, true) then return raw end
    if raw:find(":0", 1, true) then return nil end -- require canonical decimal in policy
    tuples = tuples or port_scheme.expand(match.port, match.scheme)
    if not tuples or #tuples ~= 1 then return nil end
    return _M.authority_host(raw, tuples[1].port)
end

-- DNS names only. In particular, a numeric SNI is not a domain grant, even
-- under "*". Policy patterns may have a single leading wildcard label.
function _M.valid_domain(name, pattern)
    local domain = canonical(name)
    if not domain or #domain > 253 then return false end
    if pattern and domain == "*" then return true end
    if pattern then domain = domain:gsub("^%*%.", "") end
    if domain == "" or domain:find("^[%d.]+$") or domain:find("^%.")
       or domain:find("%.$") or domain:find("..", 1, true) then
        return false
    end
    for label in domain:gmatch("[^.]+") do
        if #label > 63 or label:find("[^a-z0-9-]") or label:find("^-") or label:find("-$") then
            return false
        end
    end
    return true
end

-- Both admission and credential injection require the same DNS identity.
-- Compare names only; never rewrite the original HTTP Host header.
function _M.same_https_identity(host, sni)
    return _M.valid_domain(sni) and canonical(host) == canonical(sni)
end

-- -1 = no match, 0 = catch-all, suffix length = wildcard, infinity = exact.
local function score(pattern, name)
    if not name or name == "" then return -1 end
    if pattern == "*" then return 0 end
    if pattern == name then return math.huge end
    if pattern:sub(1, 2) == "*." then
        local suffix = pattern:sub(2)
        if #name > #suffix and name:sub(-#suffix) == suffix then return #suffix end
    end
    return -1
end

local function rule_pattern(pattern)
    return (canonical(pattern):gsub("/32$", ""))
end

function _M.domain_match(pattern, value)
    return type(pattern) == "string" and score(rule_pattern(pattern), canonical(value)) >= 0
end

local function rule_score(m, name, dst_ip, tuples)
    local best = 0
    for _, field in ipairs({"host", "sni"}) do
        if m[field] ~= nil then
            local raw = m[field]
            if field == "host" then raw = _M.rule_host(m, tuples) end
            if not raw then return -1 end
            local pattern = rule_pattern(raw)
            if field == "host" and ipv4.is_literal(pattern) then
                -- An HTTP Host must not hide a rule pinned to this destination.
                -- The full walk still checks the actual header.
                if pattern ~= dst_ip then return -1 end
                best = math.huge
            else
                local rank = score(pattern, name)
                if rank < 0 then return -1 end
                best = math.max(best, rank)
            end
        end
    end
    return best
end

-- Mirror the sandbox TAP's fallback only after L7 selection. Global denies
-- have already been checked by CubeVS before steering.
local function ip_allowed(p, ip, port, unknown_sni)
    for _, entry in ipairs(p.allow_out_ips or {}) do
        if (entry.port == 0 or entry.port == port)
           and (entry.proto == "any" or entry.proto == "tcp") then
            local cidr = ipv4.parse_cidr(entry.cidr)
            if cidr and math.floor(ip / cidr.div) == cidr.net then return true end
        end
    end
    -- Legacy policies never carried the effective denies. Like a connection
    -- without a valid SNI, they require an explicit IP grant.
    if unknown_sni or p.deny_out_ips == nil then return false end
    for _, raw in ipairs(p.deny_out_ips) do
        local cidr = ipv4.parse_cidr(raw)
        if not cidr or math.floor(ip / cidr.div) == cidr.net then return false end
    end
    return true
end

function _M.decide(p, scheme, hostname, dst_ip, dst_port)
    local port = port_scheme.normalize_port(tonumber(dst_port))
    local ip = ipv4.parse(dst_ip)
    scheme = port_scheme.normalize_scheme(scheme)
    if type(p) ~= "table" or type(p.rules) ~= "table" or not port or not ip or not scheme then
        return "deny"
    end

    local name = canonical(hostname)
    local is_domain = _M.valid_domain(hostname)
    local unknown_sni = scheme ~= "http" and not is_domain
    if scheme == "http" and not is_domain and not ipv4.is_literal(name) then
        return "deny"
    end

    local rules, domains = -1, -1
    for _, rule in ipairs(p.rules) do
        local m = rule.match
        -- The proxy can receive an old mark during a policy update. Never
        -- fall back to an IP grant on a listener the new policy replaced.
        local matches = false
        local tuples = port_scheme.expand(m.port, m.scheme)
        for _, tuple in ipairs(tuples) do
            if tuple.port == port then
                if tuple.scheme ~= scheme then return "deny" end
                matches = true
            end
        end
        -- HTTP Host cannot satisfy an SNI constraint, even for a wildcard
        -- or a portless deny. Still check the listener scheme above.
        if not (scheme == "http" and m.sni ~= nil)
           and (matches or (not rule.action.allow and port_scheme.matches_rule(m, false, port, scheme))) then
            -- HTTPS rules cannot be pinned to an IP. Without valid SNI,
            -- no rule covering this port and scheme can be ruled out.
            if unknown_sni then return "deny" end
            local rank = rule_score(m, name, dst_ip, tuples)
            -- Nothing can outrank an exact rule, and ties go to rules.
            if rank == math.huge then return "rules" end
            rules = math.max(rules, rank)
        end
    end
    for _, grant in ipairs(p.allow_out_domains or {}) do
        if grant.port == port then
            if port_scheme.normalize_scheme(grant.scheme) ~= scheme then return "deny" end
            if is_domain then domains = math.max(domains, score(canonical(grant.domain), name)) end
        end
    end
    if rules >= 0 and rules >= domains then return "rules" end
    if domains >= 0 then return "domain" end
    if ip_allowed(p, ip, port, unknown_sni) then return "ip" end
    return "deny"
end

return _M
