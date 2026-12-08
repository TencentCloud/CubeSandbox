#!/usr/bin/env bash
# Smoke: neither / journal-only / verify-only / journal+verify NBD I/O.
set -euo pipefail
WORKDIR=${1:?workdir}
CLI=${2:?cli}
DAEMON=${3:?daemon}
NBD=${4:?nbd_io.py}
LISTEN=${LISTEN:-127.0.0.1:19151}
HOST=${LISTEN%:*}
PORT=${LISTEN##*:}

rm -rf "$WORKDIR"
mkdir -p "$WORKDIR"/{s,l}
"$CLI" create --size 16M --name neither --dir "$WORKDIR/s" --local-dir "$WORKDIR/l"
"$CLI" create --size 16M --name jonly --dir "$WORKDIR/s" --local-dir "$WORKDIR/l" --journal-size 4096
"$CLI" create --size 16M --name vonly --dir "$WORKDIR/s" --local-dir "$WORKDIR/l" --verify
"$CLI" create --size 16M --name both --dir "$WORKDIR/s" --local-dir "$WORKDIR/l" --journal-size 8192 --verify

pkill -f "cubestord --multi-instance --frontend nbd --listen $LISTEN" 2>/dev/null || true
"$DAEMON" --multi-instance --frontend nbd --listen "$LISTEN" --backend overlay \
  --local-dir "$WORKDIR/l" --shared-dir "$WORKDIR/s" --verify-policy error --threads 4 \
  >"$WORKDIR/daemon.log" 2>&1 &
DPID=$!
cleanup() { kill "$DPID" 2>/dev/null || true; wait "$DPID" 2>/dev/null || true; }
trap cleanup EXIT
for _ in $(seq 1 100); do
  python3 -c "import socket; socket.create_connection(('$HOST',$PORT),0.2).close()" 2>/dev/null && break
  sleep 0.05
done
for n in neither jonly vonly both; do
  python3 "$NBD" --host "$HOST" --port "$PORT" --name "$n" --op write --pages 8 --gen 3 --salt 5
  python3 "$NBD" --host "$HOST" --port "$PORT" --name "$n" --op check --pages 8 --gen 3 --salt 5
done
echo JOURNAL_VERIFY_COMBO_OK
