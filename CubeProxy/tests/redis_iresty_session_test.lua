-- Setup errors must never send application commands or return a dirty socket
-- to the pool. Exercise ordinary commands and application pipelines equally.
package.path = "./lua/?.lua;" .. package.path
ngx = { null = {}, WARN = "WARN", shared = {}, log = function() end }
local state
package.loaded["resty.redis"] = { new = function()
    local sock = {}
    function sock:set_timeout() end
    function sock:connect() return true end
    function sock:init_pipeline() self.pending = {} end
    function sock:auth(password)
        self.pending[#self.pending + 1] = { "auth", password }
    end
    function sock:select(db)
        self.pending[#self.pending + 1] = { "select", db }
    end
    function sock:set(key, value)
        if self.pending then
            self.pending[#self.pending + 1] = { "set", key, value }
        else
            state.writes = state.writes + 1
            return "OK"
        end
    end
    function sock:commit_pipeline()
        local pending = self.pending
        self.pending = nil
        state.batches = state.batches + 1
        if pending[1][1] == "auth" then
            assert(#pending == 2, "application command sent before setup checked")
            assert(pending[1][2] == "credential" and pending[2][1] == "select" and pending[2][2] == 3)
            return state.replies, state.err
        end
        state.writes = state.writes + #pending
        return { "OK", "OK" }
    end
    function sock:close() state.closed = state.closed + 1 end
    function sock:set_keepalive() state.pooled = state.pooled + 1; return true end
    return sock
end }
local client = require("redis_iresty"):new({ redis_pd = "credential", redis_index = 3 })
local cases = {
    { "success", { "OK", "OK" } },
    { "auth", { { false, "WRONGPASS bad credentials" }, "OK" }, nil, "WRONGPASS" },
    { "db", { "OK", { false, "ERR DB index is out of range" } }, nil, "DB index" },
    { "both", { { false, "WRONGPASS bad credentials" }, { false, "NOAUTH" } }, nil, "WRONGPASS" },
    { "timeout", nil, "timeout", "timeout" },
    { "closed", nil, "closed", "closed" },
    { "empty", {}, nil, "unexpected" },
    { "partial", { "OK" }, nil, "unexpected" },
    { "null", { "OK", ngx.null }, nil, "unexpected" },
    { "false", { "OK", false }, nil, "unexpected" },
    { "malformed", { "OK", "QUEUED" }, nil, "unexpected" },
}
for _, pipeline in ipairs({ false, true }) do
    for _, case in ipairs(cases) do
        state = { replies = case[2], err = case[3], writes = 0, batches = 0, closed = 0, pooled = 0 }
        local result, err
        if pipeline then
            client:init_pipeline()
            client:set("a", "1"); client:set("b", "2")
            result, err = client:commit_pipeline()
        else
            result, err = client:set("a", "1")
        end
        if case[4] then
            assert(err and err:find(case[4], 1, true), case[1] .. ": " .. tostring(err))
            assert(state.writes == 0 and state.batches == 1, "setup failure sent business commands")
            assert(state.closed == 1 and state.pooled == 0, "failed socket must be closed")
        else
            assert(err == nil and result)
            assert(state.writes == (pipeline and 2 or 1))
            assert(state.batches == (pipeline and 2 or 1))
            assert(state.closed == 0 and state.pooled == 1)
        end
    end
end
print("redis_iresty session tests OK (22 cases)")
