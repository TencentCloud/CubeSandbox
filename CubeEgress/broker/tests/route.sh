#!/bin/sh
# Run in an isolated OpenResty container, with CubeEgress mounted at /src.
set -eu
mkdir -p /run/cube-broker /tmp/nginx/logs
cd /tmp/nginx
sed -n '/^        set \$cube_session /,/^        }/p' /src/nginx.conf > route.conf
printf '%s\n' 'events {}' 'http {' 'lua_package_path "/src/lua/?.lua;;";' \
 'lua_shared_dict meta_store 1m;' 'init_worker_by_lua_block {ngx.shared.meta_store:set("bootstrap_status","ready")}' \
 'init_by_lua_block {package.loaded.policy={get=function() return {policy_id="vm",rules={{id="broker-00000000000000000000000000000001-1",match={host="api.test"},action={allow=true}}}} end}}' \
 'server {listen 443 ssl; ssl_certificate /fixture/cert; ssl_certificate_key /fixture/key;' \
 'include route.conf; location / {access_by_lua_block {require("access_phase").decide()} content_by_lua_block {ngx.exit(500)} } }' \
 'server {listen unix:/run/cube-broker/egress.sock; location / {return 200 "$host $http_x_cube_sandbox $http_x_cube_generation $http_x_cube_destination $request_uri";} } }' > nginx.conf
openresty -p /tmp/nginx -c nginx.conf
trap 'openresty -p /tmp/nginx -c nginx.conf -s stop' EXIT
request() {
    curl -sS --cacert /fixture/cert --resolve api.test:443:127.0.0.1 -H 'X-Cube-Sandbox: guest' \
      -H 'X-Cube-Generation: guest' -H 'X-Cube-Destination: guest' "$@" 'https://api.test/x?q=1'
}
actual=$(request)
test "$actual" = 'api.test vm 00000000000000000000000000000001 127.0.0.1 /x?q=1'
test "$(request -H 'Host: blocked.test' -o /dev/null -w '%{http_code}')" = 403
echo 'broker route passed'
