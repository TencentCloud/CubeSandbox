# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

# Only the route resolver may issue this subrequest. Never proxy arbitrary
# client headers, request bodies, destinations or URI arguments to Master.
location = /_master_wake {
    internal;
    set_by_lua_block $idle_wake_size { return #(ngx.req.get_body_data() or "") }
    set_by_lua_block $idle_master_addr { return os.getenv("CUBE_IDLE_MASTER_ADDR") or "" }
    set_by_lua_block $idle_master_auth {
        local raw = os.getenv("CUBE_CONTROL_PLANE_TOKEN") or ""
        for part in raw:gmatch("[^,]+") do
            local tok = part:match("^%s*(.-)%s*$")
            if tok ~= "" then
                return "Bearer " .. tok
            end
        end
        return ""
    }
    proxy_http_version 1.1;
    proxy_pass_request_headers off;
    proxy_set_header Connection "";
    proxy_set_header Authorization $idle_master_auth;
    proxy_set_header Content-Type application/json;
    proxy_set_header Content-Length $idle_wake_size;
    proxy_set_header E2b-Traffic-Access-Token $http_e2b_traffic_access_token;
    proxy_set_header Cube-Traffic-Access-Token $http_cube_traffic_access_token;
    proxy_connect_timeout 2s;
    proxy_read_timeout 115s; # bounded Master resume budget is 110s
    proxy_next_upstream off;
    proxy_pass http://$idle_master_addr/internal/v1/idle/wake;
}
