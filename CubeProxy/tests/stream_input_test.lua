-- A PTY client keeps the request open between keystrokes. Only StreamInput
-- should opt out of request buffering, on both listeners and both routes.
local function read(path)
    local file = assert(io.open(path))
    local text = file:read("*a")
    file:close()
    return text
end

local config = read("nginx.conf"):gsub("#[^\n]*", ""):gsub("%s+", " ")
local servers = {}
for block in config:gmatch("server%s*(%b{})") do
    local port = block:match("listen (%d+)[ ;]")
    if port then
        servers[tonumber(port)] = block
    end
end

local locations = {
    host = "location = /process.Process/StreamInput {",
    path = [[location ~ ^/sandbox/[^/]+/\d+/process\.Process/StreamInput$ {]],
}
for _, port in ipairs({8081, 8080}) do
    local server = assert(servers[port], port .. ": missing server block")
    for route, location in pairs(locations) do
        local context = port .. ": " .. location
        local _, brace = server:find(location, 1, true)
        assert(brace, port .. ": missing " .. location)
        local body = assert(server:match("^%b{}", brace), context .. ": unmatched braces")
        local include = "conf/includes/envd_streaming_" .. route .. "_route.inc"
        -- One-click mounts nginx.conf over an image that supplies the route includes.
        assert(body:find("conf/global/global.conf;", 1, true), context .. ": missing global config")
        assert(body:find(include, 1, true), context .. ": missing " .. include)
        assert(body:find("proxy_request_buffering off;", 1, true), context .. ": request buffering enabled")
        assert(body:find("client_body_timeout 7206s;", 1, true), context .. ": missing idle timeout")
        -- Nginx needs HTTP/1.1 to stream a chunked request upstream.
        local shared = read(include)
        assert(not shared:find("global.conf", 1, true), include .. ": duplicate global config")
        assert(shared:find("proxy_http_version 1.1;", 1, true), include)
        assert(not shared:match("proxy_request_buffering%s+off%s*;"), include)
        assert(not shared:match("client_body_timeout%s+"), include)
    end
end

-- The four locations above must be the only overrides, including inherited ones.
local _, unbuffered = config:gsub("proxy_request_buffering%s+off%s*;", "")
local _, extended = config:gsub("client_body_timeout%s+7206s%s*;", "")
assert(unbuffered == 4, "unexpected request buffering override outside StreamInput")
assert(extended == 4, "unexpected idle timeout override outside StreamInput")
