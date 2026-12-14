-- Session bindings are independent of network grants. Only run after an allow.
local json = require 'cjson.safe'
local M = {}
local token = 'cube_ph_' .. string.rep('[0-9a-f]', 64)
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

local function substitute(value, secrets, escape, limit)
    local delta = 0
    -- One pass: a secret that looks like another placeholder is still data.
    local updated = value:gsub(token_with_end, function(key, after)
        local real = secrets[key]
        if not real then return key end
        local replacement = escape and escape(real) or real
        delta = delta + #replacement - #key
        -- A later match can shrink the unprocessed suffix. Only the bytes
        -- already emitted are final, including escapes and intervening text.
        if after - 1 + delta > limit then error(expansion_limit) end
        return replacement
    end)
    -- Include the literal tail after the last match in the body budget.
    if escape and #updated > limit then error(expansion_limit) end
    return updated
end

local function header_value(name, value, secrets)
    if name == 'authorization' then
        local prefix, encoded = value:match('^(%a+ +)(%S+)$')
        if prefix and prefix:lower():match('^basic ') then
            local raw = ngx.decode_base64(encoded)
            if not raw then return value end
            local updated = substitute(raw, secrets, nil, 8192)
            if raw ~= updated then return prefix .. ngx.encode_base64(updated) end
            return value
        end
    end
    return substitute(value, secrets, nil, 8192)
end

local function json_string(value)
    return assert(json.encode(value)):sub(2, -2)
end

-- Reject an oversized original only when a binding for this host would
-- actually rewrite it. Unknown placeholders pass through untouched.
local function check_oversized(data, secrets)
    for key in data:gmatch(token) do
        if secrets[key] then error(expansion_limit) end
    end
end

-- Nginx may spool the original body. Read it in blocks, retaining only a
-- potential split token between blocks. Keep substituted data out of temp files.
local function replace_file(file, secrets, escape)
    local f = assert(io.open(file, 'rb'))
    local chunks, tail, size, changed = {}, '', 0, false
    local function scan()
        local oversized = assert(f:seek('end')) > max_body
        assert(f:seek('set', 0))
        while true do
            local part, err = f:read(16384)
            if err then error('body read failed') end
            local data = tail .. (part or '')
            local stop = part and math.max(0, #data - 71) or #data
            -- Consume a complete 72-byte match crossing the cut atomically.
            local i, j = data:find(token, math.max(1, stop - 70))
            if i and i <= stop then stop = j end
            local input = data:sub(1, stop)
            tail = data:sub(stop + 1)
            if oversized then
                check_oversized(input, secrets)
            else
                local output = substitute(input, secrets, escape, max_body - size)
                changed = changed or output ~= input
                size = size + #output
                chunks[#chunks+1] = output
            end
            if not part then return end
        end
    end
    local ok, err = pcall(scan)
    f:close()
    if not ok then error(err) end
    if changed then return table.concat(chunks) end
end

local function replace_body(secrets)
    local media = (ngx.var.content_type or ''):lower():match('^%s*([^;%s]+)')
    local form = media == 'application/x-www-form-urlencoded'
    if not form and media ~= 'application/json' and not (media and media:match('^application/[^;]+%+json$')) then return end
    if ngx.var.http_content_encoding and ngx.var.http_content_encoding ~= 'identity' then return end
    ngx.req.read_body()
    local data = ngx.req.get_body_data()
    local file = ngx.req.get_body_file()
    local escape = form and ngx.escape_uri or json_string
    local updated
    if file then
        updated = replace_file(file, secrets, escape)
    elseif data and data:find('cube_ph_', 1, true) then
        if #data > max_body then return check_oversized(data, secrets) end
        updated = substitute(data, secrets, escape, max_body)
    end
    if updated and updated ~= data then
        ngx.req.set_body_data(updated)
        ngx.req.clear_header('Transfer-Encoding')
        ngx.req.set_header('Content-Length', tostring(#updated))
    end
end

function M.apply(list, d)
    if d.scheme ~= 'https' or d.dst_port ~= 443 or not d.sni or not d.host
        or d.host:lower() ~= d.sni:lower() then return end
    local headers, bodies = grants(list, d.host:lower())
    if not next(headers) and not next(bodies) then return end
    d.agent_credentials = true
    if next(bodies) then
        local ok, err = pcall(replace_body, bodies)
        if not ok then
            if err == expansion_limit then return 413 end
            error(err)
        end
    end
    if not next(headers) then return end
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
                values[i] = header_value(name, old, headers)
                if #values[i] > 8192 then return 431 end
                changed = changed or values[i] ~= old
            end
            if changed then ngx.req.set_header(k, values) end
        end
    end
end

return M
