#!/usr/bin/env bash
# Offline grow torture: ext4 on Cubestor NBD, repeated disk+fs resize with
# content verification across several starting sizes.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
CLI_BIN="${CLI_BIN:-$ROOT/target/release/cubestorcli}"
DAEMON="${DAEMON:-$ROOT/target/release/cubestord}"
WORKDIR="${WORKDIR:-/tmp/cubestor-resize-torture}"
LISTEN="${LISTEN:-127.0.0.1:19121}"
HOST="${LISTEN%:*}"
PORT="${LISTEN##*:}"
VERIFY="${VERIFY:-1}"
ROUNDS_PER_SIZE="${ROUNDS_PER_SIZE:-8}"
REPORT="$WORKDIR/report.txt"
# Global --frontend must precede the subcommand; default CLI frontend is nvme.
CLI() { "$CLI_BIN" --frontend nbd "$@"; }

# start_size:grow_step:rounds  (sizes are cubestorcli SIZE strings)
# Override with e.g. SIZES_SPEC="64M:32M:2 128M:64M:3"
if [[ -n "${SIZES_SPEC:-}" ]]; then
  # shellcheck disable=SC2206
  SIZES=($SIZES_SPEC)
else
  SIZES=(
    "64M:32M:${ROUNDS_PER_SIZE}"
    "96M:48M:${ROUNDS_PER_SIZE}"
    "128M:64M:${ROUNDS_PER_SIZE}"
    "200M:100M:6"
    "512M:256M:4"
  )
fi

rm -rf "$WORKDIR"
mkdir -p "$WORKDIR"/{shared,local,mnt,state,bin}
SHARED="$WORKDIR/shared"
LOCAL="$WORKDIR/local"
MNT="$WORKDIR/mnt"
cp -f "$CLI_BIN" "$DAEMON" "$WORKDIR/bin/"
CLI_BIN="$WORKDIR/bin/cubestorcli"
DAEMON="$WORKDIR/bin/cubestord"

: >"$REPORT"
log() { echo "$*" | tee -a "$REPORT"; }

cleanup() {
  set +e
  if mountpoint -q "$MNT" 2>/dev/null; then umount "$MNT" 2>/dev/null || umount -l "$MNT" 2>/dev/null; fi
  if [[ -n "${DEV:-}" ]]; then CLI detach --device "$DEV" --listen "$LISTEN" 2>/dev/null; fi
  CLI detach --all --listen "$LISTEN" 2>/dev/null || true
  if [[ -n "${DAEMON_PID:-}" ]]; then kill "$DAEMON_PID" 2>/dev/null; wait "$DAEMON_PID" 2>/dev/null; fi
}
trap cleanup EXIT

wait_port() {
  local i
  for i in $(seq 1 200); do
    if python3 -c "import socket; socket.create_connection(('$HOST',$PORT),0.2).close()" 2>/dev/null; then
      return 0
    fi
    sleep 0.05
  done
  return 1
}

size_to_bytes() {
  python3 - "$1" <<'PY'
import sys
s=sys.argv[1].strip().upper()
units={'K':1024,'M':1024**2,'G':1024**3,'T':1024**4}
if s[-1] in units:
    print(int(float(s[:-1])*units[s[-1]]))
else:
    print(int(s))
PY
}

bytes_human() {
  python3 -c "b=int('$1');
print(f'{b/(1024*1024):.0f}M' if b<1024**3 else f'{b/(1024**3):.2f}G')"
}

start_daemon() {
  pkill -f "cubestord --multi-instance --frontend nbd --listen $LISTEN" 2>/dev/null || true
  sleep 0.2
  local extra=()
  if [[ "$VERIFY" == "1" ]]; then
    extra+=(--verify-policy error)
  fi
  "$DAEMON" --multi-instance --frontend nbd --listen "$LISTEN" --backend overlay \
    --local-dir "$LOCAL" --shared-dir "$SHARED" --follow=true --threads 8 \
    "${extra[@]}" >"$WORKDIR/daemon.log" 2>&1 &
  DAEMON_PID=$!
  if ! wait_port; then
    log "DAEMON_FAIL"
    tail -50 "$WORKDIR/daemon.log" | tee -a "$REPORT"
    exit 1
  fi
}

attach_dev() {
  local name=$1 out
  out=$(CLI attach --name "$name" --listen "$LISTEN")
  DEV=$(printf '%s\n' "$out" | awk '/^device /{print $2; exit}')
  [[ -b "$DEV" ]] || { log "ATTACH_FAIL name=$name out=[$out]"; exit 1; }
  echo "$DEV"
}

detach_dev() {
  if [[ -n "${DEV:-}" ]]; then
    CLI detach --device "$DEV" --listen "$LISTEN"
    DEV=""
  fi
}

manifest_write_batch() {
  # Write many small/medium files under $MNT/batch-$tag; total ~target_mb MiB.
  local tag=$1 target_mb=$2
  local dest="$MNT/batch-$tag"
  mkdir -p "$dest"
  python3 - "$dest" "$tag" "$target_mb" "$WORKDIR/state/manifest-$tag.txt" <<'PY'
import hashlib, os, sys, random
dest, tag, target_mb, man_path = sys.argv[1], sys.argv[2], int(sys.argv[3]), sys.argv[4]
rng = random.Random(hash(tag) & 0xffffffff)
target = target_mb * 1024 * 1024
written = 0
n = 0
os.makedirs(dest, exist_ok=True)
with open(man_path, "w") as man:
    while written < target:
        n += 1
        # Mix sizes: 4KiB..512KiB
        sz = rng.choice([4096, 8192, 16384, 65536, 131072, 262144, 524288])
        if written + sz > target and target - written >= 4096:
            sz = ((target - written) // 4096) * 4096
        if sz < 4096:
            break
        # Pseudo-random but reproducible content
        seed = f"{tag}:{n}:{sz}".encode()
        block = hashlib.sha256(seed).digest()
        data = (block * ((sz + 31) // 32))[:sz]
        path = os.path.join(dest, f"f{n:05d}.dat")
        with open(path, "wb") as f:
            f.write(data)
        digest = hashlib.sha256(data).hexdigest()
        rel = os.path.relpath(path, dest)
        man.write(f"{rel} {sz} {digest}\n")
        written += sz
print(f"wrote_files={n} bytes={written}")
PY
  sync -f "$MNT" 2>/dev/null || sync
}

manifest_verify_all() {
  local batch
  for man in "$WORKDIR"/state/manifest-*.txt; do
    [[ -f "$man" ]] || continue
    batch=$(basename "$man" .txt)
    batch=${batch#manifest-}
    python3 - "$MNT/batch-$batch" "$man" <<'PY'
import hashlib, os, sys
root, man = sys.argv[1], sys.argv[2]
bad = 0
total = 0
with open(man) as f:
    for line in f:
        rel, sz, expect = line.split()
        path = os.path.join(root, rel)
        total += 1
        if not os.path.exists(path):
            print(f"MISSING {path}")
            bad += 1
            continue
        with open(path, "rb") as fh:
            data = fh.read()
        if len(data) != int(sz):
            print(f"SIZE {path} got={len(data)} want={sz}")
            bad += 1
            continue
        got = hashlib.sha256(data).hexdigest()
        if got != expect:
            print(f"HASH {path}")
            bad += 1
if bad:
    raise SystemExit(f"VERIFY_FAIL batch bad={bad}/{total}")
print(f"VERIFY_OK files={total}")
PY
  done
}

vol_info_size() {
  local name=$1
  CLI info --name "$name" --dir "$LOCAL" --size
}

create_volume() {
  local name=$1 size=$2
  local extra=()
  if [[ "$VERIFY" == "1" ]]; then
    extra+=(--verify)
  fi
  CLI create --size "$size" --name "$name" --dir "$SHARED" --local-dir "$LOCAL" "${extra[@]}"
}

resize_volume() {
  local name=$1 new_size=$2
  CLI resize --name "$name" --size "$new_size" --local-dir "$LOCAL" --shared-dir "$SHARED"
}

fs_grow() {
  local dev=$1
  e2fsck -f -y "$dev" >/tmp/e2fsck.out 2>&1 || {
    log "E2FSCK_FAIL"
    cat /tmp/e2fsck.out | tee -a "$REPORT"
    exit 1
  }
  resize2fs "$dev" >/tmp/resize2fs.out 2>&1 || {
    log "RESIZE2FS_FAIL"
    cat /tmp/resize2fs.out | tee -a "$REPORT"
    exit 1
  }
}

run_one_size() {
  local start=$1 step=$2 rounds=$3
  local name="rz$(echo "$start" | tr -d '[:upper:]')"
  # unique-ish name
  name="rz_${start}_${step}"
  name=$(echo "$name" | tr -c 'A-Za-z0-9._-' '_' | cut -c1-40)

  rm -f "$WORKDIR"/state/manifest-*.txt
  local cur_bytes new_bytes write_mb
  cur_bytes=$(size_to_bytes "$start")
  log "=== size-case start=$start step=$step rounds=$rounds verify=$VERIFY name=$name ==="

  create_volume "$name" "$start"
  attach_dev "$name" >/dev/null
  mkfs.ext4 -F -q "$DEV"
  mount -t ext4 "$DEV" "$MNT"

  # Initial payload ~40MiB or 1/2 of volume, whichever smaller (leave headroom)
  write_mb=40
  if (( cur_bytes / 1024 / 1024 / 2 < write_mb )); then
    write_mb=$(( cur_bytes / 1024 / 1024 / 2 ))
    (( write_mb < 8 )) && write_mb=8
  fi
  log "initial write ~${write_mb}MiB on $(bytes_human "$cur_bytes")"
  manifest_write_batch "r0" "$write_mb" | tee -a "$REPORT"
  manifest_verify_all | tee -a "$REPORT"
  umount "$MNT"
  detach_dev

  local r
  for r in $(seq 1 "$rounds"); do
    new_bytes=$((cur_bytes + $(size_to_bytes "$step")))
    log "round $r: resize disk $(bytes_human "$cur_bytes") -> $(bytes_human "$new_bytes")"
    resize_volume "$name" "$new_bytes"
    local got
    got=$(vol_info_size "$name")
    if [[ "$got" != "$new_bytes" ]]; then
      log "SIZE_MISMATCH info=$got want=$new_bytes"
      exit 1
    fi

    attach_dev "$name" >/dev/null
    local ksize
    ksize=$(( $(cat "/sys/block/$(basename "$DEV")/size") * 512 ))
    if [[ "$ksize" != "$new_bytes" ]]; then
      log "KERNEL_SIZE_MISMATCH sysfs=$ksize want=$new_bytes"
      exit 1
    fi
    fs_grow "$DEV"
    mount -t ext4 "$DEV" "$MNT"
    manifest_verify_all | tee -a "$REPORT"

    # After each grow, write another ~20-40MiB batch (or less if tiny free)
    local free_mb
    free_mb=$(df -Pm "$MNT" | awk 'NR==2{print $4}')
    write_mb=30
    if (( free_mb < write_mb + 20 )); then
      write_mb=$(( free_mb / 3 ))
    fi
    if (( write_mb >= 4 )); then
      log "round $r: write ~${write_mb}MiB free_mb=$free_mb"
      manifest_write_batch "r$r" "$write_mb" | tee -a "$REPORT"
      manifest_verify_all | tee -a "$REPORT"
    else
      log "round $r: skip extra write free_mb=$free_mb"
    fi

    umount "$MNT"
    detach_dev
    cur_bytes=$new_bytes
  done

  # Final attach + full verify + e2fsck
  attach_dev "$name" >/dev/null
  e2fsck -f -n "$DEV" >/tmp/e2fsck-final.out 2>&1 || {
    log "FINAL_E2FSCK_FAIL"
    cat /tmp/e2fsck-final.out | tee -a "$REPORT"
    exit 1
  }
  mount -t ext4 "$DEV" "$MNT"
  manifest_verify_all | tee -a "$REPORT"
  umount "$MNT"
  detach_dev
  log "CASE_OK name=$name final_size=$(bytes_human "$cur_bytes")"
}

log "start $(date -Is) verify=$VERIFY workdir=$WORKDIR"
start_daemon

for spec in "${SIZES[@]}"; do
  IFS=':' read -r start step rounds <<<"$spec"
  run_one_size "$start" "$step" "$rounds"
done

log "RESIZE_EXT4_TORTURE_OK $(date -Is)"
echo "RESIZE_EXT4_TORTURE_OK"
