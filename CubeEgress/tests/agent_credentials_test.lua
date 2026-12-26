-- Exercise the file path without relying on timing or process RSS.
package.path = "./lua/?.lua;" .. package.path
-- The standalone LuaJIT job has no cjson. JSON escaping runs under OpenResty.
package.preload["cjson.safe"] = function() return {} end
local credentials = require "agent_credentials"
local key = "cube_ph_" .. string.rep("a", 64)
local binding = {placeholder=key, allowed_hosts={"api.test"}, header=true, secret="synthetic"}
local max = 8 * 1024 * 1024
local size, input, replacement, reads, headers, opened, closed
local function reset(data)
    input, size, replacement, reads, headers, opened, closed = data, #data, nil, 0, {}, false, false
end
local decision
local function apply()
    decision = {scheme="https", dst_port=443, host="api.test", sni="api.test"}
    return credentials.apply({binding}, decision)
end
local open = io.open
io.open = function(path)
    assert(path == "/spool")
    opened = true
    local pos = 0
    return {
        seek=function(_,where,n) pos = where=="end" and size or n; return pos end,
        read=function(_,n)
            assert(size <= max, "oversize file read")
            if pos >= size then return nil end
            local block=input:sub(pos+1,pos+n)
            pos=pos+#block
            reads=reads+#block
            return block
        end,
        close=function() closed=true end,
    }
end
ngx = {
    var={content_type="application/x-www-form-urlencoded"},
    escape_uri=function(v) return v end,
    req={
        get_headers=function() return headers end,
        set_header=function(k,v) headers[k]=v end,
        clear_header=function(k) headers[k]=nil end,
        get_body_file=function() return "/spool" end,
        get_body_data=function() return nil end,
        set_body_data=function(v) replacement=v end,
        read_body=function() assert(binding.body,"header-only policy read body") end,
    },
}
reset("token="..key)
assert(not apply() and not opened and not decision.agent_credentials, "unmatched request lost audit metadata")
headers.Authorization="Bearer "..key
assert(not apply() and not opened and decision.agent_credentials)
assert(headers.Authorization[1]=="Bearer synthetic")

binding.body=true
reset(string.rep("x", 128 * 1024))
local gsub=string.gsub
string.gsub=function(value,pattern,...)
    assert(not pattern:find("cube_ph_",1,true),"unmatched block entered substitution")
    return gsub(value,pattern,...)
end
assert(not apply() and reads==size and closed and not replacement and not decision.agent_credentials)
string.gsub=gsub
reset("cube_ph_"..string.rep("b",64))
assert(not apply() and not decision.agent_credentials and not replacement)
reset("")
size=max+1
assert(not apply() and closed and reads==0 and not decision.agent_credentials)
ngx.var.content_length=tostring(size)
opened=false
assert(not apply() and not opened)
ngx.var.content_length=nil

for _,split in ipairs({1,7,8,9,36,71}) do
    local prefix=string.rep("x",65536-split)
    reset(prefix..key.."&rest=ok")
    assert(not apply() and closed and decision.agent_credentials)
    assert(replacement==prefix.."synthetic&rest=ok")
    assert(headers["Content-Length"]==tostring(#replacement))
end
io.open=open
print("agent credential spool and audit tests: PASS")
