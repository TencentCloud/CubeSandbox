# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

# Only the route resolver may issue this subrequest. Never proxy arbitrary
# client headers, request bodies, destinations or URI arguments to Master.
location = /_master_wake {
    internal;
    set_by_lua_block $idle_wake_size { return #(ngx.req.get_body_data() or "") }
    set_by_lua_block $idle_master_addr { return os.getenv("CUBE_IDLE_MASTER_ADDR") or "" }
    proxy_http_version 1.1;
    proxy_pass_request_headers off;
    set_by_lua_block $idle_wake_traceparent { return ngx.ctx.wake_traceparent or "" }
    proxy_set_header traceparent $idle_wake_traceparent;
    proxy_set_header Connection "";
    proxy_set_header Content-Type application/json;
    proxy_set_header Content-Length $idle_wake_size;
    proxy_set_header E2b-Traffic-Access-Token $http_e2b_traffic_access_token;
    proxy_set_header Cube-Traffic-Access-Token $http_cube_traffic_access_token;
    proxy_connect_timeout 2s;
    proxy_read_timeout 115s; # bounded Master resume budget is 110s
    proxy_next_upstream off;
    proxy_pass http://$idle_master_addr/internal/v1/idle/wake;
}
