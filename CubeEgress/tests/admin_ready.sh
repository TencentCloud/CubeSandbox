#!/usr/bin/env bash
# Called by websocket_test.sh after generating the disposable CA.
set -euo pipefail
[[ -f /.dockerenv ]] || { echo "Run make test-websocket instead" >&2; exit 1; }

conf=/usr/local/openresty/nginx/conf/nginx.conf
sync_dir=/var/run/openresty/stream-sync
export CUBE_SANDBOX_NETWORK_CIDR=127.0.0.0/8
unset CUBE_EGRESS_BOOTSTRAP_URL CUBE_EGRESS_STREAM_SYNC_PORT
trap 'if (( $? )); then cat /tmp/admin-test.log >&2; fi' EXIT

start() {
    admin="http://127.0.0.1:${CUBE_EGRESS_ADMIN_PORT:-9091}/admin/v1"
    bash start.sh >/tmp/admin-test.log 2>&1 &
    master=$!
    curl -fs --max-time 3 --retry 3 --retry-all-errors "$admin/health" >/dev/null
}
stop() {
    kill -QUIT "$master"
    wait "$master"
}
expect_status() {
    local code
    code=$(curl -sS --max-time 4 -o /tmp/admin-response -w '%{http_code}' "$admin/$1")
    if [[ "$code" != "$2" ]]; then
        echo "$1: expected $2, got $code" >&2
        cat /tmp/admin-response >&2
        exit 1
    fi
}

# Start with a stale path as after an unclean Pod container restart. A
# legacy admin override on 9092 must not collide with a second listener.
mkdir -p "$sync_dir"
touch "$sync_dir/policy.sock"
cp nginx.conf "$conf"
export CUBE_EGRESS_ADMIN_PORT=9092
start
[[ -S "$sync_dir/policy.sock" && "$(stat -c '%a:%U:%G' "$sync_dir")" == 710:root:cube-proxy ]]
expect_status ready 200
rm "$sync_dir/policy.sock"
expect_status ready 503
expect_status health 200
stop

# Exercise the explicit legacy TCP option against a previously rendered file.
unset CUBE_EGRESS_ADMIN_PORT
export CUBE_EGRESS_STREAM_SYNC_PORT=19092
start
[[ ! -e "$sync_dir/policy.sock" ]]
expect_status ready 200
stop
unset CUBE_EGRESS_STREAM_SYNC_PORT

# Hold one subsystem at a time short of readiness, leaving the other skipped.
for subsystem in http stream; do
    if [[ "$subsystem" == http ]]; then
        sed '1,/^stream {/s/require("init_worker_phase")/ngx.shared.meta_store:set("bootstrap_status", "pending")/' nginx.conf > "$conf"
    else
        sed '/^stream {/,$s/require("init_worker_phase")/ngx.shared.stream_meta_store:set("bootstrap_status", "failed")/' nginx.conf > "$conf"
    fi
    start
    expect_status ready 503
    grep -iq "$subsystem" /tmp/admin-response
    expect_status health 200
    stop
done
cp nginx.conf "$conf"
echo "admin: Unix sync, TCP override, independent readiness and liveness passed"
