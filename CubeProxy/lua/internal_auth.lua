-- Copyright (c) 2026 Tencent Inc.
-- SPDX-License-Identifier: Apache-2.0

-- Hot-reload cache (30s TTL) for CUBE_CONTROL_PLANE_TOKEN_FILE.
local _M = {}
local TTL = 30
local cached_auth, cached_at, cached_file_ok, has_cached = "", 0, false, false

local function first_bearer(raw)
    for part in (raw or ""):gmatch("[^,]+") do
        local tok = part:match("^%s*(.-)%s*$")
        if tok ~= "" then
            return "Bearer " .. tok
        end
    end
    return ""
end

function _M.control_plane_auth()
    local now = ngx.now()
    if has_cached and (now - cached_at) < TTL then
        return cached_auth
    end
    local path = os.getenv("CUBE_CONTROL_PLANE_TOKEN_FILE")
    if path and path ~= "" then
        local f = io.open(path, "r")
        if f then
            local raw = f:read("*a")
            f:close()
            cached_auth, cached_at, cached_file_ok, has_cached = first_bearer(raw), now, true, true
            return cached_auth
        end
        if cached_file_ok then
            cached_at = now
            return cached_auth
        end
    end
    cached_auth, cached_at, has_cached = first_bearer(os.getenv("CUBE_CONTROL_PLANE_TOKEN")), now, true
    return cached_auth
end

return _M
