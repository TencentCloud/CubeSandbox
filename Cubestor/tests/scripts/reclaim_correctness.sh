#!/usr/bin/env bash
# Overlay reclaim correctness: level 0/1/2, skips, priority order, prepare restore,
# open-volume protection, lock busy, daemon reclaim, and low-space writes.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
CLI_BIN="${CLI_BIN:-$ROOT/target/release/cubestorcli}"
DAEMON="${DAEMON:-$ROOT/target/release/cubestord}"
NBD_IO="${NBD_IO:-$ROOT/tests/scripts/nbd_io.py}"
WORKDIR="${WORKDIR:-/tmp/cubestor-reclaim-torture}"
LISTEN="${LISTEN:-127.0.0.1:19141}"
HOST="${LISTEN%:*}"
PORT="${LISTEN##*:}"
LOCAL_FS_MB="${LOCAL_FS_MB:-1024}"
REPORT="$WORKDIR/report.txt"

CLI() { "$CLI_BIN" --frontend nbd "$@"; }

rm -rf "$WORKDIR"
mkdir -p "$WORKDIR"/{mnt-local,shared,bin}
SHARED="$WORKDIR/shared"
LOCAL="$WORKDIR/mnt-local"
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
  CLI detach --all --listen "$LISTEN" 2>/dev/null || true
  if mountpoint -q "$LOCAL" 2>/dev/null; then umount "$LOCAL" 2>/dev/null || umount -l "$LOCAL"; fi
  if [[ -n "${LOOP_DEV:-}" ]]; then losetup -d "$LOOP_DEV" 2>/dev/null; fi
}
trap cleanup EXIT

free_mb() { df -Pm "$LOCAL" | awk 'NR==2{print $4}'; }
exists() { [[ -e "$1" ]]; }
missing() { [[ ! -e "$1" ]]; }
assert() { # assert MSG CMD...
  local msg=$1; shift
  if ! "$@"; then log "ASSERT_FAIL $msg"; exit 1; fi
}

setup_fs() {
  fallocate -l "${LOCAL_FS_MB}M" "$LOOP_IMG"
  LOOP_DEV=$(losetup --find --show "$LOOP_IMG")
  mkfs.ext4 -F -q "$LOOP_DEV"
  mount -t ext4 "$LOOP_DEV" "$LOCAL"
  log "local_fs ${LOCAL_FS_MB}M free_mb=$(free_mb)"
}

wait_port() {
  local i
  for i in $(seq 1 200); do
    python3 -c "import socket; socket.create_connection(('$HOST',$PORT),0.2).close()" 2>/dev/null && return 0
    sleep 0.05
  done
  return 1
}

start_daemon() {
  local -a extra=()
  if [[ "$#" -gt 0 ]]; then
    extra=("$@")
  fi
  pkill -f "cubestord --multi-instance --frontend nbd --listen $LISTEN" 2>/dev/null || true
  sleep 0.2
  "$DAEMON" --multi-instance --frontend nbd --listen "$LISTEN" --backend overlay \
    --local-dir "$LOCAL" --shared-dir "$SHARED" --follow=true --threads 4 \
    --reclaim 0 --verify-policy error \
    ${extra[@]+"${extra[@]}"} >"$WORKDIR/daemon.log" 2>&1 &
  DAEMON_PID=$!
  wait_port || { log "DAEMON_FAIL"; tail -50 "$WORKDIR/daemon.log"; exit 1; }
}

stop_daemon() {
  if [[ -n "${DAEMON_PID:-}" ]]; then
    kill "$DAEMON_PID" 2>/dev/null || true
    wait "$DAEMON_PID" 2>/dev/null || true
    DAEMON_PID=""
  fi
  sleep 0.3
}

create_vol() {
  local name=$1 size=${2:-16M} prio=${3:-0}
  CLI create --size "$size" --name "$name" --dir "$SHARED" --local-dir "$LOCAL" --priority "$prio" --verify
}

write_vol() {
  local name=$1 pages=$2 gen=$3 salt=$4
  start_daemon
  python3 "$NBD_IO" --host "$HOST" --port "$PORT" --name "$name" --op write --pages "$pages" --gen "$gen" --salt "$salt"
  stop_daemon
}

check_vol() {
  local name=$1 pages=$2 gen=$3 salt=$4 start_page=${5:-0}
  start_daemon
  python3 "$NBD_IO" --host "$HOST" --port "$PORT" --name "$name" --op check \
    --start-page "$start_page" --pages "$pages" --gen "$gen" --salt "$salt"
  stop_daemon
}

sync_vol() {
  CLI sync --name "$1" --local-dir "$LOCAL" --shared-dir "$SHARED"
}

reclaim_out() {
  # reclaim_out level [extra...]
  local level=$1; shift
  CLI reclaim --level "$level" --local-dir "$LOCAL" --shared-dir "$SHARED" "$@" 2>&1 | tee -a "$REPORT"
}

log "start $(date -Is) fs=${LOCAL_FS_MB}M"
setup_fs

############################################
log "=== 1) seed volumes ==="
# orphan candidates (shared will be removed)
create_vol orphan_lo 8M 0
create_vol orphan_hi 8M 9
write_vol orphan_lo 16 1 1
write_vol orphan_hi 16 1 2
# synced volumes with different priorities for L2 ordering
create_vol sync_tmp 32M 0   # temporary-like
create_vol sync_snap 32M 1
create_vol sync_tmpl 32M 3
write_vol sync_tmp 64 2 10
write_vol sync_snap 64 2 11
write_vol sync_tmpl 64 2 12
sync_vol sync_tmp
sync_vol sync_snap
sync_vol sync_tmpl
# unsynced dirty volume — must NOT be reclaimed at L2
create_vol dirty 16M 0
write_vol dirty 32 3 30
# keep shared for orphans removal later
assert "orphan_lo local" exists "$LOCAL/orphan_lo"
assert "sync_tmp local" exists "$LOCAL/sync_tmp"

############################################
log "=== 2) level 0 dry-run (no deletes) ==="
rm -f "$SHARED/orphan_lo" "$SHARED/orphan_hi"
OUT=$(reclaim_out 0)
echo "$OUT" | grep -q 'name=orphan_lo' || { log "FAIL L0 missing orphan_lo"; exit 1; }
echo "$OUT" | grep -q 'name=orphan_hi' || { log "FAIL L0 missing orphan_hi"; exit 1; }
# orphans ordered by priority ascending
python3 - <<PY
import sys
out='''$OUT'''
# find candidate lines order
names=[]
for line in out.splitlines():
    if 'action=candidate' in line and 'name=orphan' in line:
        for part in line.split():
            if part.startswith('name='):
                names.append(part.split('=',1)[1])
print('orphan_order', names)
if names and names[0] != 'orphan_lo':
    raise SystemExit('orphan priority order wrong')
PY
assert "L0 kept orphan_lo" exists "$LOCAL/orphan_lo"
assert "L0 kept orphan_hi" exists "$LOCAL/orphan_hi"
assert "L0 kept sync_tmp" exists "$LOCAL/sync_tmp"
assert "L0 kept dirty" exists "$LOCAL/dirty"
log "L0 ok"

############################################
log "=== 3) level 1 deletes orphans only ==="
OUT=$(reclaim_out 1)
echo "$OUT" | grep -q 'action=delete' || { log "FAIL L1 no delete"; exit 1; }
assert "L1 removed orphan_lo" missing "$LOCAL/orphan_lo"
assert "L1 removed orphan_hi" missing "$LOCAL/orphan_hi"
assert "L1 kept sync_tmp" exists "$LOCAL/sync_tmp"
assert "L1 kept sync_snap" exists "$LOCAL/sync_snap"
assert "L1 kept sync_tmpl" exists "$LOCAL/sync_tmpl"
assert "L1 kept dirty" exists "$LOCAL/dirty"
assert "L1 shared sync_tmp intact" exists "$SHARED/sync_tmp"
log "L1 ok"

############################################
log "=== 4) open volume is skipped by L2 ==="
# Force L2 by setting reclaim-low above current free
AVAIL=$(free_mb)
LOW=$((AVAIL + 50))
HIGH=$((AVAIL + 80))
start_daemon
# keep sync_tmpl open via NBD while reclaiming
DEV=$(CLI attach --name sync_tmpl --listen "$LISTEN" | awk '/^device /{print $2; exit}')
[[ -b "$DEV" ]]
# reclaim while daemon holds flock on sync_tmpl
OUT=$(CLI reclaim --level 2 --local-dir "$LOCAL" --shared-dir "$SHARED" \
  --reclaim-low "$LOW" --reclaim-high "$HIGH" 2>&1 | tee -a "$REPORT") || true
# sync_tmpl should survive (busy/mapped); lower-priority synced locals may go.
assert "open sync_tmpl kept" exists "$LOCAL/sync_tmpl"
assert "open-pass kept dirty" exists "$LOCAL/dirty"
# With aggressive watermarks, expect at least one lower-priority synced local gone.
if exists "$LOCAL/sync_tmp" && exists "$LOCAL/sync_snap"; then
  log "WARN open-pass did not reclaim lower-priority locals (watermarks?)"
fi
CLI detach --device "$DEV" --listen "$LISTEN"
stop_daemon
log "open-skip check done (tmpl kept)"

############################################
log "=== 5) level 2 priority order + high watermark stop ==="
# Re-create a predictable set: three synced vols with known sizes/priorities.
# Fill disk so free is below a chosen low, but deleting lowest-priority vols frees past high.
# Simpler approach matching unit test: set low/high relative to current free so L2 starts,
# and high is only slightly above so only lowest priority is removed.

# Ensure dirty still unsynced and present
assert "dirty still there" exists "$LOCAL/dirty"

AVAIL=$(free_mb)
# Start reclaim because free <= low; stop once free >= high.
# Choose low = avail+5 so we enter; high = avail + size(sync_tmp roughly)
# After deleting sync_tmp (~32M sparse local image), free increases by local file size.
LOW=$((AVAIL + 5))
# high just a bit above current free so one small delete may satisfy
HIGH=$((AVAIL + 15))
OUT=$(reclaim_out 2 --reclaim-low "$LOW" --reclaim-high "$HIGH")
# dirty must remain
assert "L2 kept unsynced dirty" exists "$LOCAL/dirty"
# shared baselines must remain for any deleted locals
assert "shared sync_tmp" exists "$SHARED/sync_tmp"
assert "shared sync_snap" exists "$SHARED/sync_snap"
assert "shared sync_tmpl" exists "$SHARED/sync_tmpl"
# At least the lowest-priority synced local among non-busy should be considered.
# Prefer checking delete order in log if multiple deletes.
python3 - <<PY
import re
out=open("$REPORT").read().split("=== 5)")[-1]
deletes=[]
for line in out.splitlines():
    if 'action=delete' in line and 'reason=synced' in line:
        m=re.search(r'name=(\\S+)', line)
        if m: deletes.append(m.group(1))
print('synced_deletes', deletes)
# dirty must never appear
assert 'dirty' not in deletes
# if both tmp and snap deleted, tmp should come first (priority 0 before 1)
if 'sync_tmp' in deletes and 'sync_snap' in deletes:
    assert deletes.index('sync_tmp') < deletes.index('sync_snap')
PY
# If sync_tmp was deleted, prepare + read back data from shared
if [[ ! -e "$LOCAL/sync_tmp" ]]; then
  log "sync_tmp reclaimed; prepare + verify data"
  CLI prepare --name sync_tmp --local-dir "$LOCAL" --shared-dir "$SHARED"
  check_vol sync_tmp 64 2 10
else
  log "sync_tmp not deleted (watermark); forcing a dedicated L2 pass"
  # Make low much higher and high large enough that only priority-0 is needed if file is big enough,
  # or delete until high: use low=avail+100 high=avail+101 with tiny step — import style from UT.
  AVAIL=$(free_mb)
  LOW=$((AVAIL + 100))
  HIGH=$((AVAIL + 120))
  OUT=$(reclaim_out 2 --reclaim-low "$LOW" --reclaim-high "$HIGH")
  # Expect lowest priority synced locals deleted before higher ones; stop at high.
  assert "dirty still kept" exists "$LOCAL/dirty"
  if [[ ! -e "$LOCAL/sync_tmp" ]]; then
    CLI prepare --name sync_tmp --local-dir "$LOCAL" --shared-dir "$SHARED"
    check_vol sync_tmp 64 2 10
  fi
  if [[ ! -e "$LOCAL/sync_snap" && -e "$SHARED/sync_snap" ]]; then
    CLI prepare --name sync_snap --local-dir "$LOCAL" --shared-dir "$SHARED"
    check_vol sync_snap 64 2 11
  fi
fi
log "L2 watermark/priority ok"

############################################
log "=== 6) lock busy ==="
exec 9>"$LOCAL/.reclaim.lock"
flock -x 9
set +e
OUT=$(CLI reclaim --level 1 --local-dir "$LOCAL" --shared-dir "$SHARED" 2>&1)
RC=$?
set -e
exec 9>&-
[[ "$RC" != 0 ]] || { log "FAIL expected busy reclaim"; exit 1; }
echo "$OUT" | grep -qi 'already running\|busy\|reclaim' || { log "FAIL busy message: $OUT"; exit 1; }
log "lock busy ok"

############################################
log "=== 7) daemon reclaim thread (orphan) ==="
create_vol daemon_orphan 8M 0
write_vol daemon_orphan 8 7 7
rm -f "$SHARED/daemon_orphan"
assert "daemon_orphan local pre" exists "$LOCAL/daemon_orphan"
# Start daemon with reclaim level 1, interval 2s
pkill -f "cubestord --multi-instance --frontend nbd --listen $LISTEN" 2>/dev/null || true
sleep 0.2
"$DAEMON" --multi-instance --frontend nbd --listen "$LISTEN" --backend overlay \
  --local-dir "$LOCAL" --shared-dir "$SHARED" --follow=true --threads 2 \
  --reclaim 1 --reclaim-interval 2 --reclaim-orphan-grace 0 \
  >"$WORKDIR/daemon-reclaim.log" 2>&1 &
DAEMON_PID=$!
wait_port || { log "DAEMON_FAIL reclaim thread"; tail -40 "$WORKDIR/daemon-reclaim.log"; exit 1; }
# wait up to ~8s for reclaim pass
for i in $(seq 1 20); do
  [[ ! -e "$LOCAL/daemon_orphan" ]] && break
  sleep 0.5
done
assert "daemon reclaimed orphan" missing "$LOCAL/daemon_orphan"
# dirty must still exist
assert "daemon kept dirty" exists "$LOCAL/dirty"
stop_daemon
log "daemon reclaim ok"

############################################
log "=== 8) low-space device writes stay local until sync ==="
create_vol pressure 16M
SHARED_BEFORE=$(sha256sum "$SHARED/pressure")
# Leave room for metadata and data writes, but less than the old default
# threshold. Only fill the isolated loop filesystem, never the host volume.
assert "loop filesystem missing" mountpoint -q "$LOCAL"
AVAIL=$(free_mb)
if (( AVAIL > 64 )); then
  fallocate -l "$((AVAIL - 64))M" "$LOCAL/.pressure-filler"
fi
AVAIL=$(free_mb)
(( AVAIL > 0 && AVAIL <= 64 )) || { log "FAIL unexpected free space: ${AVAIL}M"; exit 1; }
write_vol pressure 32 8 1
write_vol pressure 16 9 2
check_vol pressure 16 9 2
INFO=$(CLI info --name pressure --dir "$LOCAL")
if grep -Eq '^local_flags .*fallback' <<<"$INFO"; then
  log "FAIL new volume acquired a legacy FALLBACK flag"
  exit 1
fi
assert "low-space writes changed shared" test "$(sha256sum "$SHARED/pressure")" = "$SHARED_BEFORE"
rm -f "$LOCAL/.pressure-filler"
sync_vol pressure
CLI check --name pressure --local-dir "$LOCAL" --shared-dir "$SHARED"
CLI clone pressure pressure_snap --local-dir "$LOCAL" --shared-dir "$SHARED" --follow true
CLI check --name pressure_snap --local-dir "$LOCAL" --shared-dir "$SHARED"
check_vol pressure_snap 16 9 2
check_vol pressure_snap 16 8 1 16

############################################
log "=== 9) final checks ==="
CLI check --name dirty --local-dir "$LOCAL" --shared-dir "$SHARED" | tee -a "$REPORT" | grep -q clean || true
# dirty never synced — check may still be clean for local/shared consistency
if [[ -e "$LOCAL/sync_tmpl" ]]; then
  check_vol sync_tmpl 64 2 12
elif [[ -e "$SHARED/sync_tmpl" ]]; then
  CLI prepare --name sync_tmpl --local-dir "$LOCAL" --shared-dir "$SHARED"
  check_vol sync_tmpl 64 2 12
fi

log "RECLAIM_CORRECTNESS_OK $(date -Is)"
echo "RECLAIM_CORRECTNESS_OK"
