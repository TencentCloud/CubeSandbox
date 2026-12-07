#!/usr/bin/env bash
# End-to-end shared-fallback correctness on a loop-backed local filesystem.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
CLI_BIN="${CLI_BIN:-$ROOT/target/release/cubestorcli}"
DAEMON="${DAEMON:-$ROOT/target/release/cubestord}"
NBD_IO="${NBD_IO:-$ROOT/tests/scripts/nbd_io.py}"
WORKDIR="${WORKDIR:-/tmp/cubestor-fallback-torture}"
LISTEN="${LISTEN:-127.0.0.1:19131}"
HOST="${LISTEN%:*}"
PORT="${LISTEN##*:}"
LOCAL_FS_MB="${LOCAL_FS_MB:-512}"
FB_LOW_MB="${FB_LOW_MB:-180}"
FB_HIGH_MB="${FB_HIGH_MB:-320}"
VOL_SIZE="${VOL_SIZE:-64M}"
VERIFY="${VERIFY:-1}"
REPORT="$WORKDIR/report.txt"

CLI() { "$CLI_BIN" --frontend nbd "$@"; }

rm -rf "$WORKDIR"
mkdir -p "$WORKDIR"/{mnt-local,shared,bin,state}
SHARED="$WORKDIR/shared"
LOCAL_MNT="$WORKDIR/mnt-local"
LOOP_IMG="$WORKDIR/local.img"
cp -f "$CLI_BIN" "$DAEMON" "$WORKDIR/bin/"
CLI_BIN="$WORKDIR/bin/cubestorcli"
DAEMON="$WORKDIR/bin/cubestord"
: >"$REPORT"
log() { echo "$*" | tee -a "$REPORT"; }

LOOP_DEV=""
DAEMON_PID=""
cleanup() {
  set +e
  if [[ -n "${DAEMON_PID:-}" ]]; then kill "$DAEMON_PID" 2>/dev/null; wait "$DAEMON_PID" 2>/dev/null; fi
  if mountpoint -q "$LOCAL_MNT" 2>/dev/null; then umount "$LOCAL_MNT" 2>/dev/null || umount -l "$LOCAL_MNT"; fi
  if [[ -n "${LOOP_DEV:-}" ]]; then losetup -d "$LOOP_DEV" 2>/dev/null; fi
}
trap cleanup EXIT

wait_port() {
  local i
  for i in $(seq 1 200); do
    python3 -c "import socket; socket.create_connection(('$HOST',$PORT),0.2).close()" 2>/dev/null && return 0
    sleep 0.05
  done
  return 1
}

free_mb() { df -Pm "$LOCAL_MNT" | awk 'NR==2{print $4}'; }

setup_local_fs() {
  fallocate -l "${LOCAL_FS_MB}M" "$LOOP_IMG"
  LOOP_DEV=$(losetup --find --show "$LOOP_IMG")
  mkfs.ext4 -F -q "$LOOP_DEV"
  mount -t ext4 "$LOOP_DEV" "$LOCAL_MNT"
  log "local_fs ${LOCAL_FS_MB}M on $LOOP_DEV free_mb=$(free_mb)"
}

start_daemon() {
  pkill -f "cubestord --multi-instance --frontend nbd --listen $LISTEN" 2>/dev/null || true
  sleep 0.2
  local extra=(--shared-fallback-low "$FB_LOW_MB" --shared-fallback-high "$FB_HIGH_MB" --reclaim 0 --shared-cache off)
  if [[ "$VERIFY" == "1" ]]; then
    extra+=(--verify-policy error)
  fi
  "$DAEMON" --multi-instance --frontend nbd --listen "$LISTEN" --backend overlay \
    --local-dir "$LOCAL_MNT" --shared-dir "$SHARED" --follow=true --threads 4 \
    "${extra[@]}" >"$WORKDIR/daemon.log" 2>&1 &
  DAEMON_PID=$!
  if ! wait_port; then
    log "DAEMON_FAIL"
    tail -80 "$WORKDIR/daemon.log" | tee -a "$REPORT"
    exit 1
  fi
}

stop_daemon() {
  if [[ -n "${DAEMON_PID:-}" ]]; then
    kill "$DAEMON_PID" 2>/dev/null || true
    wait "$DAEMON_PID" 2>/dev/null || true
    DAEMON_PID=""
  fi
  sleep 0.4
}

fill_until_free_le() {
  local target=$1 n=0
  mkdir -p "$LOCAL_MNT/.fillers"
  while (( $(free_mb) > target )); do
    n=$((n + 1))
    dd if=/dev/zero of="$LOCAL_MNT/.fillers/f$n" bs=1M count=8 status=none 2>/dev/null || break
    (( n > 200 )) && break
  done
  sync
  log "filled free_mb=$(free_mb) target_le=$target files=$n"
}

free_space_above() {
  local target=$1 f
  while (( $(free_mb) < target )); do
    f=$(find "$LOCAL_MNT/.fillers" -type f 2>/dev/null | head -1 || true)
    [[ -n "$f" ]] || break
    rm -f "$f"
  done
  sync
  sleep 0.2
  log "freed free_mb=$(free_mb) target_ge=$target"
}

wait_maintain() { sleep "${1:-6}"; }

info_has_fallback() {
  CLI info --name vol --dir "$LOCAL_MNT" 2>/dev/null | grep -Eq '(^| )fallback( |$)'
}

nbd_write() {
  python3 "$NBD_IO" --host "$HOST" --port "$PORT" --name vol --op write \
    --start-page "$1" --pages "$2" --gen "$3" --salt "$4"
}

nbd_check() {
  python3 "$NBD_IO" --host "$HOST" --port "$PORT" --name vol --op check \
    --start-page "$1" --pages "$2" --gen "$3" --salt "$4"
}

inspect_page() {
  python3 - "$LOCAL_MNT/vol" "$SHARED/vol" "$1" <<'PY'
import struct, sys
local_path, shared_path, page = sys.argv[1], sys.argv[2], int(sys.argv[3])
ABSENT, ZERO, FROM_SHARED = 0, 0xFFFFFFFF, 0x80000000
OFF_CHUNK_BLOCKS, OFF_CHUNK_COUNT = 32, 36
OFF_CHUNK_META_OFFSET, OFF_CHUNK_META_BYTES = 100, 108

def u32(b, o): return struct.unpack_from("<I", b, o)[0]
def u64(b, o): return struct.unpack_from("<Q", b, o)[0]
def read_at(path, off, n):
    with open(path, "rb") as f:
        f.seek(off); return f.read(n)

def kind(e):
    if e == ABSENT: return "ABSENT"
    if e == ZERO: return "ZERO"
    if e & FROM_SHARED: return "FROM_SHARED:%d" % (e & 0x7fffffff)
    return "BLOCK:%d" % (e & 0x7fffffff)

def entry(path, page):
    hdr = read_at(path, 0, 4096)
    chunk_blocks = u32(hdr, OFF_CHUNK_BLOCKS)
    meta_off = u64(hdr, OFF_CHUNK_META_OFFSET)
    meta_bytes = u64(hdr, OFF_CHUNK_META_BYTES)
    chunk = page // chunk_blocks
    local_page = page % chunk_blocks
    meta = meta_off + chunk * meta_bytes
    return u32(read_at(path, meta + local_page * 4, 4), 0)

le, se = entry(local_path, page), entry(shared_path, page)
print("page=%d local=%s shared=%s" % (page, kind(le), kind(se)))
PY
}

expect_inspect() {
  # expect_inspect PAGE local_re shared_re
  local out
  out=$(inspect_page "$1")
  log "$out"
  echo "$out" | grep -Eq "local=$2" || { log "MAP_FAIL want local~$2 got $out"; exit 1; }
  echo "$out" | grep -Eq "shared=$3" || { log "MAP_FAIL want shared~$3 got $out"; exit 1; }
}

log "start $(date -Is) verify=$VERIFY fs=${LOCAL_FS_MB}M low=${FB_LOW_MB} high=${FB_HIGH_MB}"
setup_local_fs
CREATE_EXTRA=()
[[ "$VERIFY" == "1" ]] && CREATE_EXTRA+=(--verify)
CLI create --size "$VOL_SIZE" --name vol --dir "$SHARED" --local-dir "$LOCAL_MNT" "${CREATE_EXTRA[@]}"
start_daemon

log "=== A: normal local writes free=$(free_mb) ==="
nbd_write 0 32 1 11
nbd_check 0 32 1 11
stop_daemon
expect_inspect 0 'BLOCK:' 'ABSENT'
expect_inspect 31 'BLOCK:' 'ABSENT'
start_daemon

log "=== B: enter fallback ==="
fill_until_free_le "$FB_LOW_MB"
wait_maintain 6
nbd_write 100 32 2 22
nbd_check 100 32 2 22
nbd_check 0 32 1 11
# overwrite page 0 in fallback
nbd_write 0 1 9 99
nbd_check 0 1 9 99
stop_daemon
info_has_fallback || { log "FAIL expected FALLBACK flag"; exit 1; }
log "fallback_flag=1"
expect_inspect 100 'ABSENT' 'BLOCK:'
expect_inspect 0 'ABSENT' 'BLOCK:'
expect_inspect 1 'BLOCK:' 'ABSENT'
start_daemon

log "=== C: hysteresis (low < free < high keeps fallback) ==="
free_space_above $((FB_LOW_MB + 20))
while (( $(free_mb) >= FB_HIGH_MB )); do
  dd if=/dev/zero of="$LOCAL_MNT/.fillers/keep" bs=1M count=16 status=none 2>/dev/null || break
  sync
done
log "hysteresis free_mb=$(free_mb)"
wait_maintain 6
nbd_write 200 8 3 33
nbd_check 200 8 3 33
stop_daemon
info_has_fallback || { log "FAIL hysteresis cleared fallback"; exit 1; }
expect_inspect 200 'ABSENT' 'BLOCK:'
start_daemon

log "=== D: exit fallback free>=high ==="
free_space_above "$FB_HIGH_MB"
wait_maintain 6
nbd_write 300 16 4 44
nbd_check 300 16 4 44
nbd_check 0 1 9 99
nbd_check 1 31 1 11
nbd_check 100 32 2 22
nbd_check 200 8 3 33
stop_daemon
info_has_fallback && { log "FAIL fallback still set after exit"; exit 1; }
expect_inspect 300 'BLOCK:' 'ABSENT'
log "fallback_flag=0"
start_daemon

log "=== E: enter/exit cycles x3 ==="
for cyc in 1 2 3; do
  fill_until_free_le "$FB_LOW_MB"
  wait_maintain 6
  nbd_write $((400 + cyc * 10)) 4 $((10 + cyc)) $((50 + cyc))
  nbd_check $((400 + cyc * 10)) 4 $((10 + cyc)) $((50 + cyc))
  stop_daemon
  info_has_fallback || { log "FAIL cycle $cyc enter"; exit 1; }
  start_daemon
  free_space_above "$FB_HIGH_MB"
  wait_maintain 6
  nbd_write $((500 + cyc * 10)) 4 $((20 + cyc)) $((60 + cyc))
  nbd_check $((500 + cyc * 10)) 4 $((20 + cyc)) $((60 + cyc))
  stop_daemon
  info_has_fallback && { log "FAIL cycle $cyc exit"; exit 1; }
  start_daemon
done

log "=== F: sync/clone/check ==="
stop_daemon
CLI sync --name vol --local-dir "$LOCAL_MNT" --shared-dir "$SHARED"
CLI clone vol snap --local-dir "$LOCAL_MNT" --shared-dir "$SHARED" --follow true
CLI check --name vol --local-dir "$LOCAL_MNT" --shared-dir "$SHARED" | tee -a "$REPORT" | grep -q clean
CLI check --name snap --local-dir "$LOCAL_MNT" --shared-dir "$SHARED" | tee -a "$REPORT" | grep -q clean
start_daemon
nbd_check 0 1 9 99
python3 "$NBD_IO" --host "$HOST" --port "$PORT" --name snap --op check --start-page 0 --pages 1 --gen 9 --salt 99
python3 "$NBD_IO" --host "$HOST" --port "$PORT" --name snap --op check --start-page 100 --pages 1 --gen 2 --salt 22
python3 "$NBD_IO" --host "$HOST" --port "$PORT" --name snap --op check --start-page 300 --pages 1 --gen 4 --salt 44

log "FALLBACK_CORRECTNESS_OK $(date -Is)"
echo "FALLBACK_CORRECTNESS_OK"
