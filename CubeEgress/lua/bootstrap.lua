-- CubeSandbox cube-egress — startup state recovery.
--
-- Behavior (worker 0 only, runs from init_worker_by_lua):
--   1. Read CUBE_EGRESS_BOOTSTRAP_URL env. If unset → log WARN, mark
--      bootstrap_status=skipped, return. (Allows local dev / tests
--      without an external admin server; production deployment MUST
--      set it.)
--   2. HTTP GET <url> with timeout + 3 retries (exponential backoff).
--   3. Parse JSON body { "policies": {...} }.  A top-level "secrets"
--      key (legacy) triggers a WARN and is dropped — values must be
--      embedded in the per-rule inject[].secret field instead.
--   4. Bulk-load policies, isolating invalid rules as deny-only. Mark ready.
--   5. Keep the data plane closed on failure and retry with bounded backoff.
--
-- The HTTP fetch itself happens in init_worker context, where ngx.timer
-- and cosockets are available. We use lua-resty-http (installed in
-- Dockerfile via luarocks).

local cjson             = require "cjson.safe"
local policy            = require "policy"
local sync              = require "policy_sync"

local _M = {}

local DEFAULT_TIMEOUT_MS = 10 * 1000
local MAX_RETRIES        = 3
local BACKOFF_BASE_MS    = 500

local function get_meta_store()
    if not (ngx and ngx.shared) then return nil end
    if ngx.config and ngx.config.subsystem == "stream" then
        return ngx.shared.stream_meta_store
    end
    return ngx.shared.meta_store
end

local function set_status(s)
    local meta = get_meta_store()
    if not meta then return false end
    local ok, err = meta:set("bootstrap_status", s)
    if not ok then ngx.log(ngx.ERR, "[bootstrap] failed to set status: ", err) end
    return ok
end

-- Worker 0 only — call from init_worker_by_lua.
function _M.run()
    if ngx.worker.id() ~= 0 then return end

    local url = os.getenv("CUBE_EGRESS_BOOTSTRAP_URL")
    if not url or url == "" then
        ngx.log(ngx.WARN, "[bootstrap] CUBE_EGRESS_BOOTSTRAP_URL not set; ",
                          "skipping recovery (dev mode). Production deployments ",
                          "MUST set this env to the external admin /dump endpoint.")
        set_status("skipped")
        return
    end

    set_status("pending")

    -- ngx.timer.at lets the fetch run after init_worker returns; resty.http
    -- can't open cosockets directly inside init_worker.
    local ok, err = ngx.timer.at(0, function(premature)
        while not premature and not ngx.worker.exiting() do
            local success, loaded = pcall(_M._fetch_and_load, url)
            if success and loaded then return end
            set_status("failed")
            ngx.log(ngx.ERR, "[bootstrap] recovery failed; retrying in 5s",
                    success and "" or ": " .. tostring(loaded))
            ngx.sleep(5)
        end
    end)
    if not ok then
        ngx.log(ngx.EMERG, "[bootstrap] timer.at failed: ", err)
        set_status("failed")
    end
end

-- Internal: actually fetch + parse + load. Runs in timer context where
-- cosockets are available.
function _M._fetch_and_load(url)
    local http_ok, http = pcall(require, "resty.http")
    if not http_ok then
        ngx.log(ngx.EMERG, "[bootstrap] lua-resty-http not installed: ", http)
        return false
    end

    local last_err
    for attempt = 1, MAX_RETRIES do
        local httpc, err = http.new()
        if not httpc then
            last_err = "http.new: " .. tostring(err)
        else
            httpc:set_timeouts(DEFAULT_TIMEOUT_MS, DEFAULT_TIMEOUT_MS, DEFAULT_TIMEOUT_MS)
            local res, rerr = httpc:request_uri(url, {
                method  = "GET",
                headers = { ["Accept"] = "application/json" },
            })
            if not res then
                last_err = "request_uri: " .. tostring(rerr)
            elseif res.status ~= 200 then
                last_err = "status " .. tostring(res.status)
            else
                local obj, derr = cjson.decode(res.body or "")
                if not obj then
                    last_err = "decode: " .. tostring(derr)
                else
                    return _M._apply(obj)
                end
            end
        end
        ngx.log(ngx.WARN, "[bootstrap] attempt ", attempt, "/", MAX_RETRIES, " failed: ", last_err)
        if attempt < MAX_RETRIES then
            ngx.sleep((BACKOFF_BASE_MS * (2 ^ (attempt - 1))) / 1000)
        end
    end

    ngx.log(ngx.ERR, "[bootstrap] failed after ", MAX_RETRIES,
                       " attempts; last error: ", last_err)
    return false
end

-- Only a sandbox's policy validation failure is local. Invalid dump shape,
-- conflicting revisions and store failures block ready.
function _M._apply(obj)
    if type(obj) ~= "table" or type(obj.policies) ~= "table" then
        ngx.log(ngx.ERR, "[bootstrap] dump must contain policies")
        return false
    end

    -- A previous failed attempt may have loaded a sandbox since removed
    -- from Cubelet. Never make that partial snapshot visible on retry.
    local ips, index_err = policy.list_ips()
    if not ips then
        ngx.log(ngx.ERR, "[bootstrap] failed to read policy index: ", index_err)
        return false
    end
    for _, ip in ipairs(ips) do
        if obj.policies[ip] == nil then
            local old, err = policy.get(ip)
            if err then
                ngx.log(ngx.ERR, "[bootstrap] failed to read policy for ", ip, ": ", err)
                return false
            end
            local ok, why = sync.apply("delete", ip, old or {})
            if not ok then
                ngx.log(ngx.ERR, "[bootstrap] failed to delete policy for ", ip, ": ", why)
                return false
            end
        end
    end
    local n_pol, rejected = 0, 0
    for ip, p in pairs(obj.policies) do
        -- Validate even on an idempotent revision replay. Never infer a
        -- validation failure from a storage error or a sync status code.
        local valid, reason = policy.validate_policy(p)
        if not valid then
            ngx.log(ngx.ERR, "[bootstrap] rejecting invalid policy for ", ip, ": ", reason)
            rejected = rejected + 1
        end
        local ok, err = sync.apply("put", ip, type(p) == "table" and p or {}, not valid)
        if not ok then
            ngx.log(ngx.ERR, "[bootstrap] failed to load policy for ", ip, ": ", err)
            return false
        end
        if valid then n_pol = n_pol + 1 end
    end

    if ngx.config.subsystem == "stream" then
        local ok, err = require("passthrough").notify()
        if not ok then
            ngx.log(ngx.ERR, "[bootstrap] ", err)
            return false
        end
    end
    if not set_status("ready") then return false end
    ngx.log(ngx.NOTICE, "[bootstrap] loaded ", n_pol, " policies; rejected ", rejected)
    return true
end

return _M
