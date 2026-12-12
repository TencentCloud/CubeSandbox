#!/usr/bin/env bash
# Quick functional self-test for --verify + --verify-policy=error
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
CLI="${CLI:-$ROOT/target/release/cubestorcli}"
DAEMON="${DAEMON:-$ROOT/target/release/cubestord}"
WORKDIR="${WORKDIR:-/tmp/cubestor-verify-selftest}"
rm -rf "$WORKDIR"
mkdir -p "$WORKDIR"/{shared,local}
SHARED="$WORKDIR/shared"
LOCAL="$WORKDIR/local"
SOCK="127.0.0.1:19091"

cleanup() {
  if [[ -n "${DAEMON_PID:-}" ]]; then kill "$DAEMON_PID" 2>/dev/null || true; wait "$DAEMON_PID" 2>/dev/null || true; fi
}
trap cleanup EXIT

echo "== create --verify =="
"$CLI" create --size 16M --name v0 --dir "$SHARED" --local-dir "$LOCAL" --verify
"$CLI" info --name v0 --dir "$LOCAL" | tee "$WORKDIR/info.txt"
grep -q 'data-verify' "$WORKDIR/info.txt"

NBD_IO="${NBD_IO:-$ROOT/tests/scripts/nbd_io.py}"
HOST="${SOCK%:*}"
PORT="${SOCK##*:}"

echo "== start cubestord verify-policy=error =="
"$DAEMON" --multi-instance --frontend nbd --listen "$SOCK" --backend overlay \
  --local-dir "$LOCAL" --shared-dir "$SHARED" --verify-policy error --follow=true --threads 4 \
  >"$WORKDIR/daemon.log" 2>&1 &
DAEMON_PID=$!
READY=0
for _ in $(seq 1 100); do
  if python3 -c "import socket; socket.create_connection(('$HOST',$PORT),0.2).close()" 2>/dev/null; then
    READY=1
    break
  fi
  sleep 0.05
done
[[ "$READY" == 1 ]] || { echo "DAEMON_FAIL"; cat "$WORKDIR/daemon.log"; exit 1; }

echo "== nbd write/check =="
python3 "$NBD_IO" --host "$HOST" --port "$PORT" --name v0 --op write --pages 32 --gen 1 --salt 7
python3 "$NBD_IO" --host "$HOST" --port "$PORT" --name v0 --op check --pages 32 --gen 1 --salt 7

echo "== clone chain + follow check =="
"$CLI" clone v0 c1 --local-dir "$LOCAL" --shared-dir "$SHARED" --follow true
"$CLI" clone c1 c2 --local-dir "$LOCAL" --shared-dir "$SHARED" --follow true
python3 "$NBD_IO" --host "$HOST" --port "$PORT" --name c2 --op check --pages 32 --gen 1 --salt 7
"$CLI" check --name c2 --local-dir "$LOCAL" --shared-dir "$SHARED"

echo "SELFTEST_OK"
