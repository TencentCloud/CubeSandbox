-- CubeSandbox cube-egress — Policy storage.
--
-- Storage: ngx.shared.policy_store (lua_shared_dict declared in nginx.conf).
--   key   = sandbox source IP, e.g. "169.254.68.6"
--   value = cjson-encoded policy table
--
-- Index: a special key "__index__" holds a cjson array of all known
-- sandbox_ip strings. We maintain it manually rather than relying on
-- shared_dict:get_keys() because the latter caps at 1024 and is
-- O(n_keys_in_dict) — both unacceptable for large fleets.
--
-- Concurrency: lua_shared_dict get/set are atomic and lock-free, but
-- the index update path (read index, modify, write back) is not. The
-- admin API is single-writer in practice (one external system), so
-- a strict CAS loop would be over-engineering. Instead we
-- serialize index mutations with shared_dict:add() on a sentinel key.

local cjson = require "cjson.safe"
-- resty.openssl.digest is already used by cert_signer.lua (sha256 leaf
-- signing), so the runtime cost of pulling it in here is amortized.
local digest_lib = require "resty.openssl.digest"
local port_scheme = require "port_scheme"
local routing = require "routing"
local ipv4 = require "ipv4"

local _M = {}

local STORE = "policy_store"
local INDEX_KEY = "__index__"
local INDEX_LOCK_KEY = "__index_lock__"
local INDEX_LOCK_TIMEOUT_MS = 1000

-- ---------- validation ----------

local is_valid_sandbox_ip = ipv4.is_literal

-- cjson normally decodes both [] and {} to an empty Lua table. Reject
-- non-array keys and holes rather than letting ipairs silently skip entries.
local function is_array(value)
    if type(value) ~= "table" then return false end
    local n, last = 0, 0
    for key in pairs(value) do
        if type(key) ~= "number" or key < 1 or key ~= math.floor(key) then return false end
        n = n + 1
        last = math.max(last, key)
    end
    return n == last
end

local function validate_host(value, scheme)
    if type(value) ~= "string" or value == "" then return nil, "empty" end
    if string.find(value, "^%s") or string.find(value, "%s$") then
        return nil, "leading or trailing whitespace"
    end
    if routing.valid_domain(value, true) then return true end
    local cidr = ipv4.parse_cidr(value)
    if not cidr then return nil, "invalid domain or IPv4 address" end
    if cidr.prefix < 32 then return nil, "subnet CIDR is not a valid L7 host" end
    if cidr.net == 0 then return nil, "0.0.0.0 is reserved for L7 steering" end
    if scheme ~= "http" then return nil, "IPv4 host requires explicit scheme=http" end
    return true
end

-- Steering has only one listener per (sandbox, port), across both sets.
local function register_port(ports, port, scheme, source)
    local existing = ports[port]
    if existing and existing ~= scheme then
        return false, string.format("%s conflicts on port %d: %s vs %s",
            source, port, existing, scheme)
    end
    ports[port] = scheme
    return true
end

local function validate_match_tuples(match, rule_index, sandbox_ports)
    local tuples, err = port_scheme.expand(match.port, match.scheme)
    if not tuples then
        return false, string.format("rules[%d].match.%s", rule_index, err)
    end

    -- Only an explicit scheme selects one protocol. An omitted scheme
    -- steers both default ports, but an SNI condition only matches HTTPS.
    local scheme = #tuples == 1 and tuples[1].scheme or nil
    if match.host ~= nil then
        local host = routing.rule_host(match, tuples)
        if host == nil then
            return false, string.format(
                "rules[%d].match.host port must equal match.port or a unique scheme default", rule_index)
        end
        local valid, host_err = validate_host(host, scheme)
        if not valid then
            return false, string.format("rules[%d].match.host %q is invalid: %s",
                rule_index, tostring(match.host), host_err)
        end
    end
    if match.sni ~= nil then
        if scheme == "http" then
            return false, string.format("rules[%d].match.sni is not valid for HTTP", rule_index)
        end
        if not routing.valid_domain(match.sni, true) then
            return false, string.format("rules[%d].match.sni must be a DNS name or wildcard", rule_index)
        end
    end

    if match.method ~= nil then
        if not is_array(match.method) then
            return false, string.format("rules[%d].match.method must be an array", rule_index)
        end
        for j, method in ipairs(match.method) do
            if type(method) ~= "string" or method == "" then
                return false, string.format("rules[%d].match.method[%d] must be a non-empty string", rule_index, j)
            end
        end
    end

    for _, tuple in ipairs(tuples) do
        local ok, conflict = register_port(sandbox_ports, tuple.port, tuple.scheme,
            "rules[" .. rule_index .. "].match")
        if not ok then return false, conflict end
    end
    return true
end

local function validate_grants(p, ports)
    for _, field in ipairs({"allow_out_domains", "allow_out_ips", "deny_out_ips"}) do
        if p[field] ~= nil and not is_array(p[field]) then
            return false, "policy." .. field .. " must be an array"
        end
    end
    for i, entry in ipairs(p.allow_out_domains or {}) do
        local source = "allow_out_domains[" .. i .. "]"
        if type(entry) ~= "table" or not routing.valid_domain(entry.domain, true) then
            return false, source .. ".domain must be a DNS name or wildcard"
        end
        if not port_scheme.normalize_port(entry.port) then
            return false, source .. ".port must be an integer in [1, 65535]"
        end
        local scheme = port_scheme.normalize_scheme(entry.scheme)
        if not scheme then return false, source .. ".scheme must be http or https" end
        local ok, err = register_port(ports, entry.port, scheme, source)
        if not ok then return false, err end
    end
    for i, entry in ipairs(p.allow_out_ips or {}) do
        local source = "allow_out_ips[" .. i .. "]"
        local cidr = type(entry) == "table" and ipv4.parse_cidr(entry.cidr)
        if not cidr then
            return false, source .. ".cidr must be an IPv4 address or CIDR"
        end
        if cidr.prefix == 32 and cidr.net == 0 then
            return false, source .. ".cidr cannot be the reserved L7 steering address"
        end
        if entry.port ~= 0 and not port_scheme.normalize_port(entry.port) then
            return false, source .. ".port must be an integer in [0, 65535]"
        end
        if entry.proto ~= "any" and entry.proto ~= "tcp" then
            return false, source .. ".proto must be any or tcp"
        end
    end
    for i, cidr in ipairs(p.deny_out_ips or {}) do
        if not ipv4.parse_cidr(cidr) then
            return false, "deny_out_ips[" .. i .. "] must be an IPv4 address or CIDR"
        end
    end
    return true
end

-- Validate policy structure. Returns (true, nil) or (false, err_string).
-- Strict on required fields; permissive on unrelated optional fields.
local function validate_policy(p)
    if type(p) ~= "table" then return false, "policy must be an object" end
    if type(p.policy_id) ~= "string" or p.policy_id == "" then
        return false, "policy.policy_id required (non-empty string)"
    end
    if not is_array(p.rules) then
        return false, "policy.rules required (array)"
    end
    local seen_ids = {}
    local sandbox_ports = {}
    for i = 1, #p.rules do
        local r = p.rules[i]
        if type(r) ~= "table" then
            return false, "rules[" .. i .. "] must be an object"
        end
        if type(r.id) ~= "string" or r.id == "" then
            return false, "rules[" .. i .. "].id required (non-empty string)"
        end
        if seen_ids[r.id] then
            return false, "rules[" .. i .. "].id duplicates earlier rule '" .. r.id .. "'"
        end
        seen_ids[r.id] = true
        if type(r.match) ~= "table" then
            return false, "rules[" .. i .. "].match required (object; empty {} allowed)"
        end
        if type(r.action) ~= "table" then
            return false, "rules[" .. i .. "].action required (object)"
        end
        local match_ok, match_err = validate_match_tuples(r.match, i, sandbox_ports)
        if not match_ok then return false, match_err end
        if type(r.action.allow) ~= "boolean" then
            return false, "rules[" .. i .. "].action.allow required (boolean)"
        end
        -- inject is optional; if present must be array of {header, secret, format}.
        if r.action.inject ~= nil then
            if not is_array(r.action.inject) then
                return false, "rules[" .. i .. "].action.inject must be array"
            end
            for j, inj in ipairs(r.action.inject) do
                if type(inj) ~= "table" then
                    return false, string.format("rules[%d].action.inject[%d] must be object", i, j)
                end
                if type(inj.header) ~= "string" or inj.header == "" then
                    return false, string.format("rules[%d].action.inject[%d].header required", i, j)
                end
                if type(inj.secret) ~= "string" or inj.secret == "" then
                    return false, string.format(
                        "rules[%d].action.inject[%d].secret required (non-empty string)", i, j)
                end
                -- format optional; defaults to "${SECRET}" at inject time
            end
        end
        -- audit optional; default "metadata" at decision time
        if r.action.audit ~= nil and r.action.audit ~= "full" and r.action.audit ~= "metadata" and r.action.audit ~= "none" then
            return false, string.format("rules[%d].action.audit must be full|metadata|none", i)
        end
    end
    return validate_grants(p, sandbox_ports)
end

_M.is_valid_sandbox_ip = is_valid_sandbox_ip
_M.validate_policy     = validate_policy

-- ---------- inline-secret fingerprint ----------
--
-- Inject directives now embed the secret value inline (`inject[].secret`)
-- rather than reference an out-of-band secret_id. To keep the audit
-- schema (`secret_ids: [...]`) and admin redaction logic stable, we
-- synthesize a content-derived ID for each inline secret and stamp it
-- onto the inject entry as `secret_ref_synthetic`.
--
-- Format: "fp-" + first 8 hex chars of sha256(value).
--   - "fp-" prefix distinguishes synthetic refs from any historical
--     operator-chosen secret_id (no collision risk).
--   - 8 hex chars (32 bits) is plenty to disambiguate within a single
--     policy's audit log; this is an opaque debug handle, not a
--     security primitive — DO NOT use it for auth or as a unique key.
--   - Identical secret values produce identical fingerprints. That is
--     intentional: it lets the audit reader correlate uses of the same
--     credential across requests without exposing the credential itself.
--
-- Failure mode: if the digest API fails (very unlikely — same lib that
-- signs every TLS leaf), we fall back to "fp-unknown" and log. The
-- inject still proceeds; the synthetic ref is decorative for audit only.
local function compute_fingerprint(value)
    local d, err = digest_lib.new("sha256")
    if not d then
        ngx.log(ngx.ERR, "fingerprint digest.new failed: ", tostring(err))
        return "fp-unknown"
    end
    local ok, uerr = d:update(value)
    if not ok then
        ngx.log(ngx.ERR, "fingerprint digest.update failed: ", tostring(uerr))
        return "fp-unknown"
    end
    local raw, ferr = d:final()
    if not raw then
        ngx.log(ngx.ERR, "fingerprint digest.final failed: ", tostring(ferr))
        return "fp-unknown"
    end
    -- Take first 4 bytes -> 8 hex chars.
    local b1, b2, b3, b4 = string.byte(raw, 1, 4)
    return string.format("fp-%02x%02x%02x%02x", b1, b2, b3, b4)
end
_M._compute_fingerprint = compute_fingerprint  -- exported for tests

-- ---------- index helpers ----------

local function store_name()
    if ngx and ngx.config and ngx.config.subsystem == "stream" then
        return "stream_" .. STORE
    end
    return STORE
end

local function shared()
    local name = store_name()
    local d = ngx.shared[name]
    if not d then
        error("lua_shared_dict '" .. name .. "' not declared in nginx.conf")
    end
    return d
end

local function read_index()
    local d = shared()
    local raw = d:get(INDEX_KEY)
    if not raw then return {} end
    local arr = cjson.decode(raw)
    if not is_array(arr) then return nil, "corrupt policy index" end
    return arr
end

-- Atomic-ish index update. Single-writer assumption (see file header).
local function with_index_lock(fn)
    local d = shared()
    local got, err = d:safe_add(INDEX_LOCK_KEY, 1, INDEX_LOCK_TIMEOUT_MS / 1000)
    if not got then
        return nil, "index lock contended: " .. (err or "unknown")
    end
    local ok, ret_or_err = pcall(fn)
    d:delete(INDEX_LOCK_KEY)
    if not ok then return nil, "index op failed: " .. tostring(ret_or_err) end
    return ret_or_err, nil
end

local function write_index(arr)
    local encoded = assert(cjson.encode(arr))
    local ok, err = shared():safe_set(INDEX_KEY, encoded)
    if not ok then error("index set: " .. tostring(err)) end
    return true
end

local function index_add(sandbox_ip)
    return with_index_lock(function()
        local arr = assert(read_index())
        for _, ip in ipairs(arr) do
            if ip == sandbox_ip then return true end
        end
        table.insert(arr, sandbox_ip)
        return write_index(arr)
    end)
end

local function index_remove(sandbox_ip)
    return with_index_lock(function()
        local arr = assert(read_index())
        local out = {}
        for _, ip in ipairs(arr) do
            if ip ~= sandbox_ip then table.insert(out, ip) end
        end
        if #out == #arr then return true end
        return write_index(out)
    end)
end

-- ---------- public CRUD ----------

-- list_ips() -> table of sandbox_ip strings (no values), or nil and an error
function _M.list_ips()
    return read_index()
end

-- get(sandbox_ip) -> (policy_table | nil, err)
function _M.get(sandbox_ip)
    if not is_valid_sandbox_ip(sandbox_ip) then
        return nil, "invalid sandbox_ip"
    end
    local raw = shared():get(sandbox_ip)
    if not raw then return nil, nil end
    local p = cjson.decode(raw)
    if type(p) ~= "table" then
        return nil, "policy decode failed (corrupt entry)"
    end
    return p, nil
end

-- put(sandbox_ip, policy_table) -> (true | nil, err)
-- Full replace; validates policy first.
--
-- Side effect: after validation succeeds, every inject entry has a
-- `secret_ref_synthetic` field stamped onto it (sha256 fingerprint of
-- the inline secret value). This is computed once here, on the write
-- path, so the data plane (access_phase.apply_injects) never spends
-- digest cycles per request and audit emits stable IDs across requests
-- for the same secret. The mutation is in-place on the caller's table
-- so the encoded payload includes the field.
function _M.put(sandbox_ip, policy)
    if not is_valid_sandbox_ip(sandbox_ip) then
        return nil, "invalid sandbox_ip"
    end
    local ok, err = validate_policy(policy)
    if not ok then return nil, err end
    -- Stamp fingerprints. Validation has already guaranteed shape, so
    -- defensive type-checks here would be dead code.
    for _, r in ipairs(policy.rules) do
        if r.action.inject then
            for _, inj in ipairs(r.action.inject) do
                inj.secret_ref_synthetic = compute_fingerprint(inj.secret)
            end
        end
    end
    local encoded = cjson.encode(policy)
    if not encoded then return nil, "policy encode failed" end
    -- Index first: if a write fails, bootstrap can prune a dangling index
    -- entry, but it cannot discover an unindexed authorization on retry.
    local _, idx_err = index_add(sandbox_ip)
    if idx_err then
        ngx.log(ngx.ERR, "policy index_add failed for ", sandbox_ip, ": ", idx_err)
        return nil, idx_err, 503
    end
    -- Memory pressure must not evict another sandbox's policy or revision fence.
    local set_ok, set_err = shared():safe_set(sandbox_ip, encoded)
    if not set_ok then return nil, "shared_dict set: " .. tostring(set_err), 503 end
    return true, nil
end

-- delete(sandbox_ip) -> (true | nil, err). Idempotent.
function _M.delete(sandbox_ip)
    if not is_valid_sandbox_ip(sandbox_ip) then
        return nil, "invalid sandbox_ip"
    end
    shared():delete(sandbox_ip)
    local _, idx_err = index_remove(sandbox_ip)
    if idx_err then
        ngx.log(ngx.ERR, "policy index_remove failed for ", sandbox_ip, ": ", idx_err)
        return nil, idx_err, 503
    end
    return true, nil
end

-- patch(sandbox_ip, rule) -> (true | nil, err)
-- Insert or replace a single rule by its id; preserves rule order
-- (replace in place; new rules append). The whole policy is re-validated.
function _M.patch(sandbox_ip, rule)
    local p, err = _M.get(sandbox_ip)
    if err then return nil, err end
    if not p then return nil, "policy not found" end
    if type(rule) ~= "table" or type(rule.id) ~= "string" then
        return nil, "rule.id required"
    end
    local replaced = false
    for i, r in ipairs(p.rules) do
        if r.id == rule.id then
            p.rules[i] = rule
            replaced = true
            break
        end
    end
    if not replaced then table.insert(p.rules, rule) end
    return _M.put(sandbox_ip, p)
end

-- dump_all() -> table { sandbox_ip = policy_table, ... }
-- Used by GET /admin/v1/policies and /admin/v1/dump.
function _M.dump_all()
    local out = {}
    for _, ip in ipairs(assert(read_index())) do
        local p, err = _M.get(ip)
        if p then
            out[ip] = p
        elseif err then
            ngx.log(ngx.ERR, "dump skip ", ip, ": ", err)
        end
    end
    return out
end

-- count() -> integer (number of policies in index)
function _M.count()
    return #assert(read_index())
end

return _M
