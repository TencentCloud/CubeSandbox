-- Session bindings are independent of network grants. Only run after an allow.
local json = require 'cjson.safe'
local M = {}
local prefix = 'cube_ph_'
local token = prefix .. string.rep('[0-9a-f]', 64)
local token_bytes = #prefix + 64
local max_header = 8192
local token_with_end = '(' .. token .. ')()'
local max_body = 8 * 1024 * 1024
local expansion_limit = {}
local excluded = {}
for key in string.gmatch([[
    host connection upgrade keep-alive transfer-encoding te trailer expect
    content-length content-encoding content-type content-range forwarded
    proxy-authorization proxy-connection via x-real-ip x-http-method-override
    origin referer destination location
]], '%S+') do excluded[key] = true end

local function valid_host(h)
    if type(h) ~= 'string' or #h > 253 then return false end
    if h == '*' then return true end
    h = h:gsub('^%*%.', '')
    if h == '' or h:find('%.%.') or h:find('^%.') or h:find('%.$') then return false end
    for label in h:gmatch('[^.]+') do
        if #label > 63 or label:find('[^a-z0-9%-]') or label:find('^%-') or label:find('%-$') then return false end
    end
    return true
end

function M.valid(list)
    if type(list) ~= 'table' or #list > 32 then return false end
    local seen = {}
    for i,c in pairs(list) do
        if type(i) ~= 'number' or type(c) ~= 'table' or type(c.placeholder) ~= 'string'
            or not c.placeholder:match('^' .. token .. '$') or seen[c.placeholder]
            or type(c.secret) ~= 'string' or #c.secret == 0 or #c.secret > 4096 or c.secret:find('%c')
            or (c.header ~= true and c.body ~= true)
            or type(c.allowed_hosts) ~= 'table' or #c.allowed_hosts == 0 or #c.allowed_hosts > 64 then
            return false
        end
        seen[c.placeholder] = true
        for _, h in ipairs(c.allowed_hosts) do if not valid_host(h) then return false end end
    end
    return true
end

local function grants(list, host)
    local headers, bodies = {}, {}
    for _, c in ipairs(list) do
        for _, pattern in ipairs(c.allowed_hosts) do
            if pattern == '*' or pattern == host or
               (pattern:sub(1,2) == '*.' and host:sub(1-#pattern) == pattern:sub(2)) then
                if c.header == true then headers[c.placeholder] = c.secret end
                if c.body == true then bodies[c.placeholder] = c.secret end
                break
            end
        end
    end
    return headers, bodies
end

local function substitute(value, secrets, escape, limit, decision)
    if not value:find(prefix, 1, true) then return value end
    local delta = 0
    -- One pass: a secret that looks like another placeholder is still data.
    local updated = value:gsub(token_with_end, function(key, after)
        local real = secrets[key]
        if not real then return key end
        -- Set before writing anything, including on a subsequent failure.
        decision.agent_credentials = true
        local replacement = escape and escape(real) or real
        delta = delta + #replacement - #key
        -- A later match can shrink the unprocessed suffix. Only the bytes
        -- already emitted are final, including escapes and intervening text.
        if after - 1 + delta > limit then error(expansion_limit) end
        return replacement
    end)
    -- The cap applies to a rewrite, never to an unrelated incoming field.
    if updated ~= value and #updated > limit then error(expansion_limit) end
    return updated
end

local function header_value(name, value, secrets, decision)
    if name == 'authorization' then
        local prefix, encoded = value:match('^(%a+ +)(%S+)$')
        if prefix and prefix:lower():match('^basic ') then
            local raw = ngx.decode_base64(encoded)
            if not raw then return value end
            local updated = substitute(raw, secrets, nil, max_header, decision)
            if raw ~= updated then return prefix .. ngx.encode_base64(updated) end
            return value
        end
    end
    return substitute(value, secrets, nil, max_header, decision)
end

local function json_string(value)
    return assert(json.encode(value)):sub(2, -2)
end

-- The guest may upload a large dataset to the same host as an OAuth
-- endpoint. Only materialize a spooled body after an authorized match.
local function read_matching_file(file, secrets)
    local f = assert(io.open(file, 'rb'))
    local function scan()
        local size = assert(f:seek('end'))
        if size > max_body then return end
        assert(f:seek('set', 0))
        local tail = ''
        while true do
            local block, err = f:read(64 * 1024)
            if err then error('body read failed') end
            if not block then return end
            local data = tail .. block
            if data:find(prefix, 1, true) then
                for key in data:gmatch(token) do
                    if secrets[key] then
                        assert(f:seek('set', 0))
                        local raw = assert(f:read(size))
                        if #raw ~= size then error('short body read') end
                        return raw
                    end
                end
            end
            -- Carry a possible split token, never the accumulated output.
            tail = data:sub(1 - token_bytes)
        end
    end
    local ok, data = pcall(scan)
    f:close()
    if not ok then error(data) end
    return data
end

local function replace_body(secrets, decision)
    -- Oversized uploads are outside the opt-in rewrite window. Do not
    -- force buffering on known lengths. Check the actual size for chunked.
    if (tonumber(ngx.var.content_length) or 0) > max_body then return end
    local media = (ngx.var.content_type or ''):lower():match('^%s*([^;%s]+)')
    local form = media == 'application/x-www-form-urlencoded'
    if not form and media ~= 'application/json' and not (media and media:match('^application/[^;]+%+json$')) then return end
    if ngx.var.http_content_encoding and ngx.var.http_content_encoding ~= 'identity' then return end
    ngx.req.read_body()
    local file = ngx.req.get_body_file()
    local data
    if file then
        data = read_matching_file(file, secrets)
    else
        data = ngx.req.get_body_data()
    end
    if not data or #data > max_body then return end
    local updated = substitute(data, secrets, form and ngx.escape_uri or json_string, max_body, decision)
    if updated ~= data then
        ngx.req.set_body_data(updated)
        ngx.req.clear_header('Transfer-Encoding')
        ngx.req.set_header('Content-Length', tostring(#updated))
    end
end

local function replace_headers(headers, decision)
    local all, err = ngx.req.get_headers(100, true)
    if err then return 431 end
    local skip = {}
    for k,v in pairs(all) do
        if k:lower() == 'connection' then
            for _,line in ipairs(type(v)=='table' and v or {v}) do
                for key in line:lower():gmatch('[^,%s]+') do skip[key] = true end
            end
        end
    end
    for k,v in pairs(all) do
        local name = k:lower():gsub('_','-')
        if not (excluded[name] or skip[name] or name:match('^x%-forwarded%-') or name:match('^proxy%-')) then
            local changed, values = false, {}
            for i,old in ipairs(type(v)=='table' and v or {v}) do
                values[i] = header_value(name, old, headers, decision)
                if values[i] ~= old then
                    -- Include the Basic scheme and base64 padding.
                    if #values[i] > max_header then return 431 end
                    changed = true
                end
            end
            if changed then ngx.req.set_header(k, values) end
        end
    end
end

function M.apply(list, d)
    if d.scheme ~= 'https' or d.dst_port ~= 443 or not d.sni or not d.host
        or d.host:lower() ~= d.sni:lower() then return end
    local headers, bodies = grants(list, d.host:lower())
    if next(bodies) then
        local ok, err = pcall(replace_body, bodies, d)
        if not ok then
            if err == expansion_limit then return 413 end
            error(err)
        end
    end
    if next(headers) then
        local ok, status = pcall(replace_headers, headers, d)
        if not ok then
            if status == expansion_limit then return 431 end
            error(status)
        end
        return status
    end
end

return M
