#!/usr/bin/env bash
# Long-running clone-chain data correctness torture with --verify.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
CLI="${CLI:-$ROOT/target/release/cubestorcli}"
DAEMON="${DAEMON:-$ROOT/target/release/cubestord}"
NBD_IO="${NBD_IO:-$ROOT/tests/scripts/nbd_io.py}"
WORKDIR="${WORKDIR:-/tmp/cubestor-verify-torture}"
DURATION_SEC="${DURATION_SEC:-3600}"
LISTEN="${LISTEN:-127.0.0.1:19092}"
VOL_SIZE="${VOL_SIZE:-64M}"
PAGES="${PAGES:-256}"
REPORT="$WORKDIR/report.txt"

rm -rf "$WORKDIR"
mkdir -p "$WORKDIR"/{shared,local,bin}
SHARED="$WORKDIR/shared"
LOCAL="$WORKDIR/local"
cp -f "$CLI" "$DAEMON" "$WORKDIR/bin/"
cp -f "$NBD_IO" "$WORKDIR/nbd_io.py"
CLI="$WORKDIR/bin/cubestorcli"
DAEMON="$WORKDIR/bin/cubestord"
chmod +x "$WORKDIR/nbd_io.py"

cleanup() {
  if [[ -n "${DAEMON_PID:-}" ]]; then
    kill "$DAEMON_PID" 2>/dev/null || true
    wait "$DAEMON_PID" 2>/dev/null || true
  fi
}
trap cleanup EXIT

echo "start $(date -Is)" | tee "$REPORT"
echo "duration ${DURATION_SEC}s workdir $WORKDIR" | tee -a "$REPORT"

"$CLI" create --size "$VOL_SIZE" --name gen0 --dir "$SHARED" --local-dir "$LOCAL" --verify
"$CLI" info --name gen0 --dir "$LOCAL" | tee -a "$REPORT" | grep -q data-verify

"$DAEMON" --multi-instance --frontend nbd --listen "$LISTEN" --backend overlay \
  --local-dir "$LOCAL" --shared-dir "$SHARED" \
  --verify-policy error --follow=true --threads 8 --metrics >"$WORKDIR/daemon.log" 2>&1 &
DAEMON_PID=$!
PORT="${LISTEN##*:}"
HOST="${LISTEN%:*}"
READY=0
for i in $(seq 1 100); do
  if python3 -c "import socket; socket.create_connection(('$HOST',$PORT),0.2).close()" 2>/dev/null; then
    READY=1
    break
  fi
  sleep 0.05
done
if [[ "$READY" != 1 ]]; then
  echo "DAEMON_FAIL" | tee -a "$REPORT"
  cat "$WORKDIR/daemon.log" | tee -a "$REPORT"
  exit 1
fi

CURRENT=gen0
GEN=1
SALT=1
CLONE_N=0
WRITE_N=0
CHECK_N=0
ERR=0
START=$(date +%s)

free_mb() { df -Pm "$WORKDIR" | awk 'NR==2{print $4}'; }

while true; do
  NOW=$(date +%s)
  ELAPSED=$((NOW - START))
  if (( ELAPSED >= DURATION_SEC )); then break; fi

  if ! python3 "$WORKDIR/nbd_io.py" --host "$HOST" --port "$PORT" --name "$CURRENT" \
      --op write --pages "$PAGES" --gen "$GEN" --salt "$SALT"; then
    echo "WRITE_FAIL name=$CURRENT gen=$GEN salt=$SALT at ${ELAPSED}s" | tee -a "$REPORT"
    ERR=1
    break
  fi
  WRITE_N=$((WRITE_N + 1))

  if ! python3 "$WORKDIR/nbd_io.py" --host "$HOST" --port "$PORT" --name "$CURRENT" \
      --op check --pages "$PAGES" --gen "$GEN" --salt "$SALT"; then
    echo "CHECK_FAIL name=$CURRENT gen=$GEN salt=$SALT at ${ELAPSED}s" | tee -a "$REPORT"
    ERR=1
    break
  fi
  CHECK_N=$((CHECK_N + 1))

  NEXT="gen$((CLONE_N + 1))"
  if ! "$CLI" clone "$CURRENT" "$NEXT" --local-dir "$LOCAL" --shared-dir "$SHARED" --follow true >/dev/null; then
    echo "CLONE_FAIL $CURRENT -> $NEXT at ${ELAPSED}s" | tee -a "$REPORT"
    ERR=1
    break
  fi
  CLONE_N=$((CLONE_N + 1))

  if ! python3 "$WORKDIR/nbd_io.py" --host "$HOST" --port "$PORT" --name "$NEXT" \
      --op check --pages "$PAGES" --gen "$GEN" --salt "$SALT"; then
    echo "FOLLOW_CHECK_FAIL name=$NEXT gen=$GEN salt=$SALT at ${ELAPSED}s" | tee -a "$REPORT"
    ERR=1
    break
  fi
  CHECK_N=$((CHECK_N + 1))

  FM=$(free_mb)
  if (( FM < 5120 || CLONE_N > 30 )); then
    KEEP_FROM=$((CLONE_N - 2))
    if (( KEEP_FROM < 0 )); then KEEP_FROM=0; fi
    for old in "$LOCAL"/gen* "$SHARED"/gen*; do
      [[ -e "$old" ]] || continue
      base=$(basename "$old")
      num=${base#gen}
      if [[ "$num" =~ ^[0-9]+$ ]] && (( num < KEEP_FROM )); then
        rm -f "$LOCAL/$base" "$SHARED/$base" 2>/dev/null || true
      fi
    done
    echo "reclaimed ancestors before gen$KEEP_FROM free_mb=$FM at ${ELAPSED}s" | tee -a "$REPORT"
  fi

  CURRENT=$NEXT
  GEN=$((GEN + 1))
  SALT=$((SALT + 1))

  if (( WRITE_N % 10 == 0 )); then
    echo "progress t=${ELAPSED}s writes=$WRITE_N checks=$CHECK_N clones=$CLONE_N current=$CURRENT free_mb=$(free_mb)" | tee -a "$REPORT"
  fi
done

END=$(date +%s)
echo "done elapsed=$((END-START))s writes=$WRITE_N checks=$CHECK_N clones=$CLONE_N err=$ERR" | tee -a "$REPORT"
if (( ERR == 0 )); then
  echo "TORTURE_OK" | tee -a "$REPORT"
else
  echo "TORTURE_FAIL" | tee -a "$REPORT"
  tail -50 "$WORKDIR/daemon.log" | tee -a "$REPORT" || true
  exit 1
fi
