#!/usr/bin/env bash
# Compare NBD I/O: baseline HEAD vs current WITHOUT --verify, plus current WITH --verify.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
NEW_CLI="$ROOT/target/release/cubestorcli"
NEW_DAEMON="$ROOT/target/release/cubestord"
NBD_IO="$ROOT/tests/scripts/nbd_io.py"
BASE_DIR="${BASE_DIR:-/tmp/cubestor-base}"
OLD_CLI="$BASE_DIR/target/release/cubestorcli"
OLD_DAEMON="$BASE_DIR/target/release/cubestord"
WORKDIR="${WORKDIR:-/tmp/cubestor-verify-perf}"
REPORT="$WORKDIR/perf_report.txt"
SIZE=256M
PAGES=$((64 * 1024 * 1024 / 4096))

rm -rf "$WORKDIR"
mkdir -p "$WORKDIR"
: >"$REPORT"

if [[ ! -x "$OLD_DAEMON" || ! -x "$NEW_DAEMON" ]]; then
  echo "missing binaries: OLD=$OLD_DAEMON NEW=$NEW_DAEMON" | tee -a "$REPORT"
  exit 1
fi

wait_port() {
  local port=$1 i
  for i in $(seq 1 100); do
    if python3 -c "import socket; socket.create_connection(('127.0.0.1',$port),0.2).close()" 2>/dev/null; then
      return 0
    fi
    sleep 0.05
  done
  return 1
}

bench_one() {
  local tag=$1 cli=$2 daemon=$3 create_extra=$4
  shift 4
  local dir="$WORKDIR/$tag"
  rm -rf "$dir"
  mkdir -p "$dir"/{shared,local,log}
  local port=$((19200 + RANDOM % 800))
  local listen="127.0.0.1:$port"

  # shellcheck disable=SC2086
  "$cli" create --size "$SIZE" --name vol --dir "$dir/shared" --local-dir "$dir/local" $create_extra

  if [[ "$#" -gt 0 ]]; then
    "$daemon" --multi-instance --frontend nbd --listen "$listen" --backend overlay \
      --local-dir "$dir/local" --shared-dir "$dir/shared" \
      --threads 8 "$@" >"$dir/log/daemon.log" 2>&1 &
  else
    "$daemon" --multi-instance --frontend nbd --listen "$listen" --backend overlay \
      --local-dir "$dir/local" --shared-dir "$dir/shared" \
      --threads 8 >"$dir/log/daemon.log" 2>&1 &
  fi
  local pid=$!
  if ! wait_port "$port"; then
    echo "$tag DAEMON_FAIL" | tee -a "$REPORT"
    cat "$dir/log/daemon.log" | tee -a "$REPORT" || true
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
    return 1
  fi

  local result
  result=$(python3 "$NBD_IO" --host 127.0.0.1 --port "$port" --name vol --op bench --pages "$PAGES" | head -1)
  echo "$tag $result" | tee -a "$REPORT"

  kill "$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
}

echo "=== perf compare $(date -Is) ===" | tee -a "$REPORT"
bench_one "baseline_no_verify" "$OLD_CLI" "$OLD_DAEMON" ""
bench_one "current_no_verify" "$NEW_CLI" "$NEW_DAEMON" ""
bench_one "current_verify_policy_off" "$NEW_CLI" "$NEW_DAEMON" "--verify" --verify-policy off
bench_one "current_verify_policy_error" "$NEW_CLI" "$NEW_DAEMON" "--verify" --verify-policy error

REPORT="$REPORT" python3 - <<'PY' | tee -a "$REPORT"
import os
import re
from pathlib import Path
text = Path(os.environ["REPORT"]).read_text()
rows = {}
for line in text.splitlines():
    m = re.match(r"(\S+) write_mibs=([0-9.]+) read_mibs=([0-9.]+)", line)
    if m:
        rows[m.group(1)] = (float(m.group(2)), float(m.group(3)))
base = rows.get("baseline_no_verify")
cur = rows.get("current_no_verify")
if base and cur:
    bw, br = base
    cw, cr = cur
    def pct(new, old):
        return 0.0 if old == 0 else (new - old) * 100.0 / old
    print("=== delta current_no_verify vs baseline_no_verify ===")
    print("write %+.2f%%  (%.2f -> %.2f MiB/s)" % (pct(cw,bw), bw, cw))
    print("read  %+.2f%%  (%.2f -> %.2f MiB/s)" % (pct(cr,br), br, cr))
    if pct(cw,bw) < -10 or pct(cr,br) < -10:
        print("REGRESSION_GT_10PCT")
    else:
        print("NO_VERIFY_PATH_OK")
else:
    print("MISSING_ROWS", sorted(rows))
PY

echo "=== done ===" | tee -a "$REPORT"
