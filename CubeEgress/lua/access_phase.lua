-- CubeSandbox cube-egress — access-phase decision + credential injection middleware.
--
-- Responsibilities:
--   1. Build the request context from ngx.var (sandbox_ip, sni, host,
--      method, path, dst_ip, scheme).
--   2. Look up the policy for the sandbox source IP.
--   3. Select the governing policy set. For rules, walk in configuration
--      order, first-match-wins. HTTPS MITM requests must stay in rules.
--   4. For an allowed rule, recheck request identity before injecting
--      headers. HTTPS passthrough never enters this HTTP handler.
--   5. Stash the decision in ngx.ctx.cube_decision for audit.
--   6. On deny, return 403 here without touching upstream.
--
-- HTTP requires Host. Inspected HTTPS also requires Host == SNI, with
-- upstream certificate verification performed by nginx.
--
-- Match-field semantics (all optional; missing field → matches anything):
--   sni             string (exact or leading "*." wildcard, case-insensitive)
--   host            string (exact or leading "*." wildcard, case-insensitive; HTTP Host)
--   method          array of strings (any-of)
--   path            string (exact or trailing "*" prefix wildcard on ngx.var.uri)
--   scheme          "http" | "https"
--
-- Bootstrap-status semantics:
--   "ready"   — bootstrap fetched successfully; enforce policy.
--   "skipped" — CUBE_EGRESS_BOOTSTRAP_URL unset (dev / standalone
--               mode); enforce policy. policy_store starts empty,
--               so default-deny applies until admin API loads
--               policies. This lets local tests exercise the full
--               admin → access_phase path without needing an
--               external admin server.
--   "pending" — bootstrap fetch in flight (init_worker scheduled
--               a timer that hasn't completed). Fail CLOSED: return
--               403. CubeEgress is the outbound security boundary
--               for untrusted sandbox code, so serving traffic
--               without policies would let a sandbox bypass
--               host/SNI/method/path controls during every startup
--               or restart window. bootstrap.lua's own header says
--               cube-egress MUST NOT serve data-plane traffic
--               without policies; this gate enforces that invariant.
--   "unknown" — meta_store unavailable (shouldn't happen). Same
--               fail-closed as "pending"; a missing meta_store means
--               we also can't safely look up policies.
--   any other — treated like "unknown" for safety.
--
-- Production deployments MUST set CUBE_EGRESS_BOOTSTRAP_URL so the
-- worker reaches "ready" before serving traffic. Dev/standalone
-- deployments use "skipped" + admin API for policy installation.

local policy            = require "policy"
local port_scheme       = require "port_scheme"
local routing           = require "routing"
local metrics           = require "metrics"
local ipv4              = require "ipv4"

local _M = {}

-- ---------- helpers ----------

local function path_match(pattern, value)
    if type(pattern) ~= "string" or type(value) ~= "string" then return false end
    -- Path supports exact match by default, and a single trailing "*"
    -- for prefix match. Unlike sni/host wildcards, the wildcard direction
    -- is suffix-side because paths grow to the right.
    if string.sub(pattern, -1) == "*" then
        local prefix = string.sub(pattern, 1, -2)
        return string.sub(value, 1, #prefix) == prefix
    end
    return pattern == value
end

-- ---------- match evaluation ----------

-- Returns true if every constraint in `m` passes against `ctx`. `is_allow`
-- selects the port/scheme semantics: an allow rule with an omitted port is
-- narrowed to the default set {80/http,443/https} (fail-closed), while a deny
-- rule with an omitted port is port-agnostic within the host (also fail-closed
-- — a custom-port allow must not bypass a broader host deny).
local function rule_matches(m, ctx, is_allow)
    if type(m) ~= "table" then return false end

    if m.sni ~= nil then
        if ctx.scheme == "http" or not routing.domain_match(m.sni, ctx.sni) then return false end
    end
    if m.host ~= nil then
        if not routing.domain_match(routing.rule_host(m), ctx.host) then return false end
    end
    if m.method ~= nil then
        if type(m.method) ~= "table" then return false end
        local hit = false
        for _, mm in ipairs(m.method) do
            if string.upper(mm) == ctx.method then hit = true; break end
        end
        if not hit then return false end
    end
    if m.path ~= nil then
        if not path_match(m.path, ctx.path) then return false end
    end
    return port_scheme.matches_rule(m, is_allow, ctx.dst_port, ctx.scheme)
end

-- ---------- injection ----------

-- Render a secret value into a header string by replacing "${SECRET}"
-- with the raw secret. Default format is bare "${SECRET}", i.e. the
-- header value is the secret itself (e.g. for X-API-Key style headers).
-- Defensive: if the format does not contain ${SECRET} we treat the
-- whole format as a literal AND log WARN — operators almost never want
-- a constant header value, so this catches typos like "Bearer $SECRET".
local function render_inject(format, secret_value)
    local fmt = format
    if type(fmt) ~= "string" or fmt == "" then
        fmt = "${SECRET}"
    end
    -- string.gsub treats "%" specially in the replacement string
    -- (%0..%9 reference capture groups). Secret values may legitimately
    -- contain "%" (random base64-y tokens do), so escape "%" → "%%"
    -- before substitution. The `%${SECRET}` pattern matches literal
    -- "${SECRET}" because `%$` is an escaped dollar sign.
    local escaped = string.gsub(secret_value, "%%", "%%%%")
    local rendered, n = string.gsub(fmt, "%${SECRET}", escaped, 1)
    if n == 0 then
        ngx.log(ngx.WARN, "[inject] format has no ${SECRET} placeholder: ",
                          "'", fmt, "' — treating as literal header value. ",
                          "Did you mean to write \"${SECRET}\"?")
    end
    return rendered
end

-- Admission and the final injection check share one predicate. Keep the
-- existing request denial and injection audit reason codes distinct.
local function identity_error(ctx)
    if not ctx.host or ctx.host == "" then
        return "missing_host", ctx.scheme == "https" and "g4_missing_sni_or_host" or "g4_missing_host"
    end
    if ctx.scheme == "https" then
        if not routing.same_https_identity(ctx.host, ctx.sni) then
            return "host_sni_mismatch", ctx.sni and "g4_host_sni_mismatch" or "g4_missing_sni_or_host"
        end
    elseif ctx.scheme ~= "http" then
        return "invalid_scheme", "g1_unsupported_scheme"
    end
end

local function apply_injects(decision, inject_list)
    -- With inline secrets there is no longer an
    -- out-of-band lookup that can miss. The only inject-time failures
    -- are (a) malformed inject directive (missing header / missing
    -- inline secret on a stored policy that escaped validation
    -- somehow), or (b) ngx.req.set_header throwing. Both are operator
    -- misconfig: drop that one inject + flag security_event but DO
    -- NOT block the request.
    --
    -- Audit invariant: every applied/skipped record carries a
    -- `secret_ref` field whose value is the synthetic fingerprint
    -- stamped by policy.put. Redaction logic and the
    -- `secret_ids` audit array key off that field name unchanged.
    local applied = {}
    local skipped = {}
    for _, inj in ipairs(inject_list) do
        local header     = inj.header
        local secret_val = inj.secret
        local secret_ref = inj.secret_ref_synthetic or "fp-unknown"
        local fmt        = inj.format
        if type(header) ~= "string" or header == ""
           or type(secret_val) ~= "string" or secret_val == "" then
            skipped[#skipped + 1] = {
                secret_ref = secret_ref,
                reason     = "secret_missing_in_policy",
            }
            ngx.log(ngx.ERR, "[inject] malformed inject directive for sandbox=",
                              tostring(decision.sandbox_ip),
                              " rule=", tostring(decision.rule_id),
                              " secret_ref=", secret_ref)
        else
            local rendered = render_inject(fmt, secret_val)
            local ok, serr = pcall(ngx.req.set_header, header, rendered)
            if not ok then
                ngx.log(ngx.ERR, "[inject] set_header failed: ", serr)
                skipped[#skipped + 1] = {
                    secret_ref = secret_ref,
                    reason     = "set_header_failed",
                }
            else
                -- Record the header name + synthetic secret_ref for
                -- audit. NEVER record the rendered value or the raw
                -- secret (Redaction depends on us not having
                -- either in ctx).
                applied[#applied + 1] = {
                    header     = header,
                    secret_ref = secret_ref,
                }
            end
        end
    end
    decision.injected_headers = applied
    decision.injected_skipped = skipped
    if #skipped > 0 then
        -- Operator misconfig is a security_event class so monitoring
        -- can alert on it (an env that *should* have a secret but
        -- doesn't is a credential-leak risk: traffic flows w/o auth).
        decision.security_event = true
    end
end



-- ---------- decision core ----------

local function build_ctx()
    -- Direct TPROXY sockets expose the original destination via getsockname.
    -- Only the internal TLS terminator receives trusted PROXY metadata. Never
    -- mix an incomplete PROXY tuple with the loopback listener's own address.
    local sandbox_ip, dst_ip, dst_port
    if ngx.var.scheme == "https" then
        sandbox_ip = ngx.var.proxy_protocol_addr
        dst_ip = ngx.var.proxy_protocol_server_addr
        dst_port = ngx.var.proxy_protocol_server_port
    else
        sandbox_ip, dst_ip, dst_port = ngx.var.remote_addr, ngx.var.server_addr, ngx.var.server_port
    end
    dst_port = tonumber(dst_port)
    return {
        sandbox_ip   = sandbox_ip,
        sni          = ngx.var.ssl_server_name,
        host         = routing.authority_host(ngx.var.http_host, dst_port),
        method       = ngx.var.request_method,
        path         = ngx.var.uri,
        dst_ip       = dst_ip,
        dst_port     = dst_port,
        scheme       = ngx.var.scheme,
    }
end

local function deny(reason, decision)
    decision.allow  = false
    decision.reason = reason
    -- Stash for log_by_lua / audit.
    ngx.ctx.cube_decision = decision
    metrics.inc_policy_denied(reason)
    -- Phase β minimal log line; kept even after Pε wires structured
    -- audit because deny is a low-volume event and a single-line ERR
    -- log is convenient for operators tailing /dev/stderr.
    ngx.log(ngx.NOTICE, "[access] DENY sandbox=", tostring(decision.sandbox_ip),
                       " policy=", tostring(decision.policy_id),
                       " rule=", tostring(decision.rule_id),
                       " reason=", reason)
    -- security_event class denies get a dedicated JSONL line in
    -- addition to the http_request line that log_by_lua will write.
    -- The dedicated line is our "definitely captured" guarantee even
    -- if log_by_lua is somehow skipped.
    if decision.security_event then
        local ok, audit = pcall(require, "audit")
        if ok and audit and audit.write_security_event then
            -- pcall the call too — a broken audit module must not
            -- prevent the deny from happening.
            pcall(audit.write_security_event, reason, decision)
        end
    end
    return ngx.exit(403)
end

local function allow(decision)
    if decision.rule_id then
        local host = routing.canonical(decision.host)
        if ipv4.is_literal(host) and host ~= decision.dst_ip then
            decision.security_event = true
            return deny("ip_host_dst_mismatch", decision)
        end
    end
    decision.allow = true

    -- Clear caller-supplied values even if the final check skips injection.
    local injects = decision.inject
    if type(injects) == "table" and #injects > 0 then
        for _, inj in ipairs(injects) do
            if type(inj.header) == "string" and inj.header ~= "" then
                -- ngx.req.clear_header is the documented way to remove
                -- a header from the request (vs set_header "" which
                -- leaves an empty-value header — semantically different
                -- for some servers).
                pcall(ngx.req.clear_header, inj.header)
            end
        end
        local failure, reason = identity_error(decision)
        if failure then
            decision.inject_dropped = reason
            if failure ~= "invalid_scheme" then decision.security_event = true end
            ngx.log(ngx.NOTICE, "[inject] gates failed reason=", reason,
                                 " sandbox=", tostring(decision.sandbox_ip),
                                 " sni=", tostring(decision.sni),
                                 " host=", tostring(decision.host))
        else
            apply_injects(decision, injects)
        end
    end
    ngx.ctx.cube_decision = decision
    -- Audit injection failures separately without changing the allow decision.
    if decision.security_event then
        local ok_a, audit = pcall(require, "audit")
        if ok_a and audit and audit.write_security_event then
            -- Pass nil as the explicit reason so audit.security_reason()
            -- drives the fallback chain (inject_dropped → decision.reason
            -- → injected_skipped[1].reason → "unspecified"). This keeps
            -- the dedicated line's reason field in sync with what the
            -- merged http_request line will compute at log_by_lua, and
            -- preserves the missing-secret case's "secret_not_found"
            -- instead of collapsing to a generic placeholder.
            pcall(audit.write_security_event, nil, decision)
        end
    end
    -- Allow path stays quiet on stderr by default; the structured
    -- audit lines above are the source of truth.
    return  -- proceed with the request
end

-- Public: called from access_by_lua_block.
function _M.decide()
    local ctx = build_ctx()

    local decision = {
        sandbox_ip       = ctx.sandbox_ip,
        sni              = ctx.sni,
        host             = ctx.host,
        method           = ctx.method,
        path             = ctx.path,
        dst_ip           = ctx.dst_ip,
        dst_port         = ctx.dst_port,
        scheme           = ctx.scheme,
        policy_id        = nil,
        rule_id          = nil,
        audit_level      = "metadata",
        inject           = nil,
        security_event   = false,
    }

    -- Bootstrap gate (see module header).
    -- "ready" and "skipped" both proceed to normal policy enforcement.
    -- "pending" / "unknown" / anything else fail CLOSED. CubeEgress is
    -- the documented outbound security boundary for untrusted sandbox
    -- code, so serving data-plane traffic before policies are loaded
    -- would let a sandbox exfiltrate data or bypass host/SNI/method/path
    -- controls during every startup or restart window. bootstrap.lua's
    -- own header says cube-egress MUST NOT serve data-plane traffic
    -- without policies; we enforce that invariant here.
    local meta = ngx.shared.meta_store
    local bootstrap_status = (meta and meta:get("bootstrap_status")) or "unknown"
    if bootstrap_status ~= "ready" and bootstrap_status ~= "skipped" then
        decision.security_event = true
        decision.reason = "bootstrap_not_ready:" .. bootstrap_status
        decision.audit_level = "metadata"
        ngx.ctx.cube_decision = decision
        metrics.inc_policy_denied("bootstrap_not_ready")
        -- Avoid log spam: only warn when this is a fresh worker. A
        -- shared_dict counter keeps it to one line per worker per status.
        if meta then
            local seen_key = "warn_seen:" .. bootstrap_status .. ":" .. (ngx.worker.id() or 0)
            local newly = meta:add(seen_key, 1)
            if newly then
                ngx.log(ngx.WARN, "[access] bootstrap_status=", bootstrap_status,
                                   "; denying all traffic until bootstrap ",
                                   "completes. Set CUBE_EGRESS_BOOTSTRAP_URL ",
                                   "and load policies for production behavior.")
            end
        end
        return ngx.exit(403)
    end

    if not ctx.sandbox_ip or ctx.sandbox_ip == "" then
        decision.security_event = true
        return deny("no_remote_addr", decision)
    end

    local p, perr = policy.get(ctx.sandbox_ip)
    if perr then
        ngx.log(ngx.ERR, "[access] policy.get failed for ",
                          tostring(ctx.sandbox_ip), ": ", perr)
        decision.security_event = true
        return deny("policy_lookup_error", decision)
    end
    if not p then
        decision.security_event = true
        return deny("no_policy_for_sandbox", decision)
    end

    decision.policy_id = p.policy_id

    local reason = identity_error(ctx)
    if reason then
        decision.security_event = reason ~= "invalid_scheme"
        return deny(reason, decision)
    end

    local route = routing.decide(p, ctx.scheme, ctx.host, ctx.dst_ip, ctx.dst_port)
    if ctx.scheme == "http" and (route == "domain" or route == "ip") then
        return allow(decision)
    end
    -- A stream-selected MITM connection must never become passthrough,
    -- including after a policy replacement or on a keepalive request.
    if route ~= "rules" then
        decision.security_event = true
        return deny("no_rule_match", decision)
    end

    for _, r in ipairs(p.rules or {}) do
        if rule_matches(r.match, ctx, r.action ~= nil and r.action.allow == true) then
            decision.rule_id     = r.id
            decision.audit_level = (r.action and r.action.audit) or "metadata"
            decision.inject      = r.action and r.action.inject  -- consumed in Pγ
            if r.action and r.action.allow == true then
                return allow(decision)
            else
                return deny("rule_deny", decision)
            end
        end
    end

    -- No rule matched and policy provided no default → deny.
    decision.security_event = true
    return deny("no_rule_match", decision)
end

-- Exposed for unit-testing the matcher in isolation.
_M._rule_matches = rule_matches

return _M
