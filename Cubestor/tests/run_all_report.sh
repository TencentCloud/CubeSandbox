#!/usr/bin/env bash
# Run Cubestor related correctness suites and emit a timestamped HTML report.
#
# Usage:
#   ./tests/run_all_report.sh [options]
#
# Options:
#   --quick                 Quick profile (default): shorter resize/clone
#   --full                  Full profile: longer resize + clone tortures
#   --outdir DIR            Report root directory (default: /tmp/cubestor-test-report)
#   --stamp STAMP           Override run stamp (default: YYYYMMDD-HHMMSS)
#   --only ID[,ID...]       Only run these case ids
#   --skip ID[,ID...]       Skip these case ids
#   --list                  List case ids and exit
#   --dry-run               Print selected cases / commands, do not execute
#   --fail-fast             Stop after the first failed case
#   --clone-duration SEC    Override clone torture duration
#   --resize-spec SPEC      Override quick resize SIZES_SPEC (quoted)
#   --no-perf               Skip verify_perf_compare even if baseline exists
#   --no-cargo              Skip all cargo unit/integration suites
#   --no-e2e                Skip shell e2e tortures (resize/fallback/reclaim/…)
#   --related-only          Narrow cargo filters (verify/reclaim/fallback only)
#   --keep-workdir          Keep per-case workdirs under the run directory
#   --no-latest             Do not update outdir/latest symlink
#   --retain N              Keep only the newest N run dirs under outdir/runs (0=all)
#   -h, --help              Show help
#
# Output (each run is isolated, never overwrites previous reports):
#   <outdir>/runs/<YYYYMMDD-HHMMSS>/
#     cubestor-report-<stamp>.html
#     cubestor-results-<stamp>.json
#     results.jsonl
#     logs/<case-id>.log
#     runner.log
#   <outdir>/latest -> runs/<stamp>/
#   Also copies HTML to: <outdir>/cubestor-report-<stamp>.html
#
# Prefer: ./tests/run_all_report.sh   or   bash tests/run_all_report.sh
# `sh script` runs bash in POSIX mode and breaks bashisms — bounce to bash.
if set -o 2>/dev/null | grep -q '^posix[[:space:]]*on'; then
  exec /usr/bin/env bash "$0" "$@"
fi
set -euo pipefail

# Prefer a UTF-8 locale so Chinese case metadata survives env→Python.
if locale -a 2>/dev/null | grep -qiE '^(C\.UTF-8|C\.utf8|en_US\.utf8|en_US\.UTF-8)$'; then
  export LANG=$(locale -a 2>/dev/null | grep -iE '^(C\.UTF-8|C\.utf8|en_US\.utf8|en_US\.UTF-8)$' | head -1)
  export LC_ALL="$LANG"
else
  export LANG=en_US.utf8
  export LC_ALL=en_US.utf8
fi
export PYTHONIOENCODING=utf-8
export PYTHONUTF8=1

ROOT="$(cd "$(dirname "$0")/.." && pwd)"

PROFILE="${PROFILE:-quick}"
OUTDIR="${REPORT_DIR:-/tmp/cubestor-test-report}"
ONLY=""
SKIP=""
CLONE_DURATION_SEC="${CLONE_DURATION_SEC:-}"
RESIZE_SPEC="${RESIZE_SPEC:-}"
NO_PERF=0
KEEP_WORKDIR=0
UPDATE_LATEST=1
LIST_ONLY=0
DRY_RUN=0
FAIL_FAST=0
RETAIN_N=0
STAMP_OVERRIDE=""

NO_CARGO=0
NO_E2E=0
RELATED_ONLY=0

usage() {
  sed -n '2,38p' "$0" | sed 's/^# \?//'
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --quick) PROFILE=quick; shift ;;
    --full) PROFILE=full; shift ;;
    --outdir) OUTDIR=$2; shift 2 ;;
    --outdir=*) OUTDIR=${1#*=}; shift ;;
    --stamp) STAMP_OVERRIDE=$2; shift 2 ;;
    --stamp=*) STAMP_OVERRIDE=${1#*=}; shift ;;
    --only) ONLY=$2; shift 2 ;;
    --only=*) ONLY=${1#*=}; shift ;;
    --skip) SKIP=$2; shift 2 ;;
    --skip=*) SKIP=${1#*=}; shift ;;
    --list) LIST_ONLY=1; shift ;;
    --dry-run) DRY_RUN=1; shift ;;
    --fail-fast) FAIL_FAST=1; shift ;;
    --clone-duration) CLONE_DURATION_SEC=$2; shift 2 ;;
    --clone-duration=*) CLONE_DURATION_SEC=${1#*=}; shift ;;
    --resize-spec) RESIZE_SPEC=$2; shift 2 ;;
    --resize-spec=*) RESIZE_SPEC=${1#*=}; shift ;;
    --no-perf) NO_PERF=1; shift ;;
    --no-cargo) NO_CARGO=1; shift ;;
    --no-e2e) NO_E2E=1; shift ;;
    --related-only) RELATED_ONLY=1; shift ;;
    --keep-workdir) KEEP_WORKDIR=1; shift ;;
    --no-latest) UPDATE_LATEST=0; shift ;;
    --retain) RETAIN_N=$2; shift 2 ;;
    --retain=*) RETAIN_N=${1#*=}; shift ;;
    -h|--help) usage; exit 0 ;;
    *)
      echo "unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

# Env FULL=1 still honored
if [[ "${FULL:-0}" == "1" ]]; then
  PROFILE=full
fi

CLI="${CLI:-$ROOT/target/release/cubestorcli}"
DAEMON="${DAEMON:-$ROOT/target/release/cubestord}"
export CLI DAEMON CLI_BIN="$CLI"
export PATH="$ROOT/target/release:${PATH:-}"

# Suite-level catalog for --list / --only / --skip
declare -a CASE_IDS=(
  cargo_lib
  cargo_integration
  cargo_backend_conformance
  cargo_cli_backend
  cargo_device_cli
  cargo_ratelimit_defer
  cargo_ratelimit_limit
  cargo_lib_related
  cargo_integration_related
  verify_selftest
  journal_verify_combo
  fallback_correctness
  reclaim_correctness
  resize_ext4_smoke
  resize_ext4
  resize_large_1g_10g
  verify_clone_torture_smoke
  verify_clone_torture
  verify_perf_compare
)

# should_run id -> 0/1
should_run() {
  local id=$1
  if [[ -n "$ONLY" ]]; then
    # Explicit --only bypasses profile / related gating
    [[ ",$ONLY," == *",$id,"* ]] || return 1
    [[ -n "$SKIP" && ",$SKIP," == *",$id,"* ]] && return 1
    return 0
  fi
  if [[ -n "$SKIP" ]]; then
    [[ ",$SKIP," == *",$id,"* ]] && return 1
  fi
  case "$id" in
    cargo_*)
      [[ "$NO_CARGO" == 1 ]] && return 1
      if [[ "$RELATED_ONLY" == 1 ]]; then
        [[ "$id" == cargo_lib_related || "$id" == cargo_integration_related ]] || return 1
      else
        [[ "$id" == cargo_lib_related || "$id" == cargo_integration_related ]] && return 1
      fi
      ;;
    verify_selftest|journal_verify_combo|fallback_correctness|reclaim_correctness|\
    resize_ext4_smoke|resize_ext4|resize_large_1g_10g|\
    verify_clone_torture_smoke|verify_clone_torture|verify_perf_compare)
      [[ "$NO_E2E" == 1 ]] && return 1
      ;;
  esac
  # Profile-gated ids (when not using --only)
  case "$id" in
    resize_ext4|resize_large_1g_10g|verify_clone_torture)
      [[ "$PROFILE" == full ]] || return 1
      ;;
    resize_ext4_smoke|verify_clone_torture_smoke)
      [[ "$PROFILE" == quick ]] || return 1
      ;;
  esac
  return 0
}

if [[ "$LIST_ONLY" == 1 ]]; then
  for id in "${CASE_IDS[@]}"; do
    if should_run "$id"; then
      printf '%s\n' "$id"
    else
      printf '%s  (filtered)\n' "$id"
    fi
  done
  exit 0
fi

STAMP=${STAMP_OVERRIDE:-$(date +%Y%m%d-%H%M%S)}
# Sanitize stamp for filenames
STAMP=${STAMP//\//-}
RUN_DIR="$OUTDIR/runs/$STAMP"
LOG_DIR="$RUN_DIR/logs"
WORKDIR_ROOT="$RUN_DIR/workdir"
RESULTS_JSONL="$RUN_DIR/results.jsonl"
HTML_PATH="$RUN_DIR/cubestor-report-${STAMP}.html"
JSON_PATH="$RUN_DIR/cubestor-results-${STAMP}.json"
HTML_COPY="$OUTDIR/cubestor-report-${STAMP}.html"
RUNNER_LOG="$RUN_DIR/runner.log"

mkdir -p "$LOG_DIR" "$WORKDIR_ROOT"
: >"$RESULTS_JSONL"
# Tee all stdout/stderr into runner.log without bash process substitution
# (so `sh script` → re-exec path above, and fifo works under plain bash too).
RUNNER_FIFO="$RUN_DIR/.runner.fifo"
rm -f "$RUNNER_FIFO"
mkfifo "$RUNNER_FIFO"
tee -a "$RUNNER_LOG" <"$RUNNER_FIFO" &
TEE_PID=$!
exec >"$RUNNER_FIFO" 2>&1
cleanup_runner_tee() {
  exec >/dev/null 2>&1 || true
  wait "$TEE_PID" 2>/dev/null || true
  rm -f "$RUNNER_FIFO"
}
trap cleanup_runner_tee EXIT

START_TS=$(date -Is)
START_EPOCH=$(date +%s)
HAD_FAIL=0

log() { printf '[%s] %s\n' "$(date +%H:%M:%S)" "$*"; }

need_bins() {
  if [[ ! -x "$CLI" || ! -x "$DAEMON" ]]; then
    log "building release binaries..."
    (cd "$ROOT" && cargo build --release -q -p cubestor)
  fi
}

record() {
  # record id title purpose description status duration log detail [kind] [suite]
  # Pass Chinese text via env; requires UTF-8 locale (set above).
  local id=$1 title=$2 purpose=$3 description=$4 status=$5 duration=$6 logf=$7 detail=$8
  local kind=${9:-e2e}
  local suite=${10:-$id}
  CASE_ID="$id" CASE_TITLE="$title" CASE_PURPOSE="$purpose" CASE_DESC="$description" \
  CASE_STATUS="$status" CASE_DUR="$duration" CASE_LOG="$logf" CASE_DETAIL="$detail" \
  CASE_KIND="$kind" CASE_SUITE="$suite" \
  RESULTS_JSONL="$RESULTS_JSONL" python3 <<'PY'
import json, os
obj = {
    "id": os.environ["CASE_ID"],
    "title": os.environ["CASE_TITLE"],
    "purpose": os.environ["CASE_PURPOSE"],
    "description": os.environ["CASE_DESC"],
    "status": os.environ["CASE_STATUS"],
    "duration_sec": float(os.environ["CASE_DUR"]),
    "log_path": os.environ.get("CASE_LOG", ""),
    "detail": os.environ.get("CASE_DETAIL", ""),
    "kind": os.environ.get("CASE_KIND", "e2e"),
    "suite": os.environ.get("CASE_SUITE", os.environ["CASE_ID"]),
}
with open(os.environ["RESULTS_JSONL"], "a", encoding="utf-8") as f:
    f.write(json.dumps(obj, ensure_ascii=False) + "\n")
PY
}

run_case() {
  local id=$1 title=$2 purpose=$3 description=$4 cmd=$5
  local ok_regex=${6:-}
  if ! should_run "$id"; then
    log "skip $id (filter)"
    return 0
  fi
  if [[ "$DRY_RUN" == 1 ]]; then
    log "dry-run $id :: $cmd"
    record "$id" "$title" "$purpose" "$description" "skip" "0" "" "dry-run"
    return 0
  fi
  local logf="$LOG_DIR/${id}.log"
  local t0 t1 rc=0 detail status dur
  log "RUN $id"
  t0=$(date +%s.%N)
  set +e
  bash -lc "$cmd" >"$logf" 2>&1
  rc=$?
  set -e
  t1=$(date +%s.%N)
  dur=$(python3 -c "print(round(float('$t1')-float('$t0'), 3))")
  if [[ $rc -eq 0 ]]; then
    if [[ -n "$ok_regex" ]] && ! grep -Eq "$ok_regex" "$logf"; then
      status=fail
      detail="exit=0 but missing success marker /$ok_regex/"
    else
      status=pass
      detail="exit=0"
      if [[ -n "$ok_regex" ]]; then
        detail="exit=0 marker=$(grep -E "$ok_regex" "$logf" | tail -1 | tr -d '\r')"
      fi
    fi
  else
    status=fail
    detail="exit=$rc"
  fi
  if [[ "$status" == fail ]]; then
    detail="$detail | tail: $(tail -8 "$logf" | tr '\n' ' ' | cut -c1-400)"
    HAD_FAIL=1
  fi
  record "$id" "$title" "$purpose" "$description" "$status" "$dur" "$logf" "$detail" "e2e" "$id"
  log "$status $id (${dur}s)"
  if [[ "$status" == fail && "$FAIL_FAST" == 1 ]]; then
    STOP_RUN=1
    log "fail-fast: stopping after $id"
  fi
  return 0
}

skip_case() {
  local id=$1 title=$2 purpose=$3 description=$4 reason=$5
  if ! should_run "$id"; then
    return 0
  fi
  record "$id" "$title" "$purpose" "$description" "skip" "0" "" "$reason" "e2e" "$id"
  log "skip $id ($reason)"
}

# Run a cargo test binary/filter and expand each rust test into its own report row.
# Args: suite_id title purpose cargo_args_string
# Example cargo_args: "-p cubestor --lib" or "--test integration reclaim"
run_cargo_suite() {
  local id=$1 title=$2 purpose=$3 cargo_args=$4
  if ! should_run "$id"; then
    log "skip $id (filter)"
    return 0
  fi
  local desc="cargo test --release ${cargo_args}"
  if [[ "$DRY_RUN" == 1 ]]; then
    log "dry-run $id :: $desc"
    record "$id" "$title" "$purpose" "$desc" "skip" "0" "" "dry-run" "cargo" "$id"
    return 0
  fi
  local logf="$LOG_DIR/${id}.log"
  local t0 t1 rc=0 dur
  log "RUN $id ($desc)"
  t0=$(date +%s.%N)
  set +e
  # shellcheck disable=SC2086
  (cd "$ROOT" && cargo test --release ${cargo_args} -- --nocapture) >"$logf" 2>&1
  rc=$?
  set -e
  t1=$(date +%s.%N)
  dur=$(python3 -c "print(round(float('$t1')-float('$t0'), 3))")

  set +e
  python3 "$ROOT/tests/scripts/expand_cargo_log.py" \
    --suite "$id" \
    --title "$title" \
    --purpose "$purpose" \
    --description "$desc" \
    --log "$logf" \
    --duration "$dur" \
    --rc "$rc" \
    --jsonl "$RESULTS_JSONL" \
    --root "$ROOT"
  local expand_rc=$?
  set -e
  if [[ $expand_rc -ne 0 ]]; then
    HAD_FAIL=1
    log "fail $id (${dur}s)"
    if [[ "$FAIL_FAST" == 1 ]]; then
      STOP_RUN=1
      log "fail-fast: stopping after $id"
    fi
  else
    log "pass $id (${dur}s)"
  fi
  return 0
}

prune_old_runs() {
  local n=$1
  [[ "$n" =~ ^[0-9]+$ ]] || return 0
  [[ "$n" -gt 0 ]] || return 0
  local runs_dir="$OUTDIR/runs"
  [[ -d "$runs_dir" ]] || return 0
  # Keep newest N directories by name (stamps sort chronologically)
  mapfile -t all_runs < <(ls -1 "$runs_dir" | sort -r)
  local i=0
  for d in "${all_runs[@]}"; do
    i=$((i + 1))
    if [[ $i -gt $n ]]; then
      log "prune old run: $runs_dir/$d"
      rm -rf "$runs_dir/$d"
      rm -f "$OUTDIR/cubestor-report-${d}.html"
    fi
  done
}

# Old git may lack `git -C`; use explicit git-dir/work-tree.
GIT_DIR="$ROOT/.git"
GIT_BRANCH=$(git --git-dir="$GIT_DIR" --work-tree="$ROOT" rev-parse --abbrev-ref HEAD 2>/dev/null || echo unknown)
GIT_COMMIT=$(git --git-dir="$GIT_DIR" --work-tree="$ROOT" rev-parse HEAD 2>/dev/null || echo unknown)
GIT_COMMIT_SHORT=$(git --git-dir="$GIT_DIR" --work-tree="$ROOT" rev-parse --short=12 HEAD 2>/dev/null || echo unknown)
GIT_DIRTY=""
if ! git --git-dir="$GIT_DIR" --work-tree="$ROOT" diff --quiet 2>/dev/null \
   || ! git --git-dir="$GIT_DIR" --work-tree="$ROOT" diff --cached --quiet 2>/dev/null; then
  GIT_DIRTY="dirty"
fi
GIT_DESCRIBE=$(git --git-dir="$GIT_DIR" --work-tree="$ROOT" describe --always --tags --dirty 2>/dev/null || echo "$GIT_COMMIT_SHORT")

need_bins
STOP_RUN=0
log "run stamp=$STAMP profile=$PROFILE outdir=$OUTDIR dry_run=$DRY_RUN fail_fast=$FAIL_FAST"
log "git branch=$GIT_BRANCH commit=$GIT_COMMIT_SHORT${GIT_DIRTY:+ ($GIT_DIRTY)} describe=$GIT_DESCRIBE"
log "html will be: $HTML_PATH"
log "html copy:    $HTML_COPY"

############################################
# Suites — full cargo (~180 tests) + e2e
############################################

if [[ "$STOP_RUN" != 1 ]]; then
run_cargo_suite \
  "cargo_lib" \
  "库单测（全量 --lib）" \
  "展开 cargo test -p cubestor --lib 全部单元测试（format/store/reclaim/fallback/verify/ratelimit 等）。" \
  "-p cubestor --lib"
fi

if [[ "$STOP_RUN" != 1 ]]; then
run_cargo_suite \
  "cargo_integration" \
  "集成测（全量 integration）" \
  "展开 cargo test --test integration 全部集成用例。" \
  "--test integration"
fi

if [[ "$STOP_RUN" != 1 ]]; then
run_cargo_suite \
  "cargo_backend_conformance" \
  "后端一致性 backend_conformance" \
  "cargo test --test backend_conformance。" \
  "--test backend_conformance"
fi

if [[ "$STOP_RUN" != 1 ]]; then
run_cargo_suite \
  "cargo_cli_backend" \
  "CLI backend 测试" \
  "cargo test --test cli_backend。" \
  "--test cli_backend"
fi

if [[ "$STOP_RUN" != 1 ]]; then
run_cargo_suite \
  "cargo_device_cli" \
  "device CLI 测试" \
  "cargo test --test device_cli。" \
  "--test device_cli"
fi

if [[ "$STOP_RUN" != 1 ]]; then
run_cargo_suite \
  "cargo_ratelimit_defer" \
  "ratelimit defer 测试" \
  "cargo test --test ratelimit_defer。" \
  "--test ratelimit_defer"
fi

if [[ "$STOP_RUN" != 1 ]]; then
run_cargo_suite \
  "cargo_ratelimit_limit" \
  "ratelimit limit 测试" \
  "cargo test --test ratelimit_limit。" \
  "--test ratelimit_limit"
fi

# Narrow related filters (only when --related-only; expand via helper — no inline heredocs)
if [[ "$STOP_RUN" != 1 ]]; then
  if should_run "cargo_lib_related"; then
    if [[ "$DRY_RUN" == 1 ]]; then
      log "dry-run cargo_lib_related"
      record "cargo_lib_related" "库单测（related）" "data_verify/reclaim/fallback" \
        "cargo test --lib filters" "skip" "0" "" "dry-run" "cargo" "cargo_lib_related"
    else
      rel_logf="$LOG_DIR/cargo_lib_related.log"
      log "RUN cargo_lib_related"
      rel_t0=$(date +%s.%N)
      set +e
      (
        cd "$ROOT"
        cargo test --release -p cubestor --lib data_verify -- --nocapture
        cargo test --release -p cubestor --lib reclaim:: -- --nocapture
        cargo test --release -p cubestor --lib fallback -- --nocapture
      ) >"$rel_logf" 2>&1
      rel_rc=$?
      set -e
      rel_t1=$(date +%s.%N)
      rel_dur=$(python3 -c "print(round(float('$rel_t1')-float('$rel_t0'), 3))")
      set +e
      python3 "$ROOT/tests/scripts/expand_cargo_log.py" \
        --suite cargo_lib_related \
        --title "库单测（related：verify/reclaim/fallback）" \
        --purpose "仅跑 data_verify / reclaim:: / fallback 相关 lib 测试。" \
        --description "cargo test --lib data_verify|reclaim::|fallback" \
        --log "$rel_logf" --duration "$rel_dur" --rc "$rel_rc" \
        --jsonl "$RESULTS_JSONL" --root "$ROOT"
      rel_er=$?
      set -e
      if [[ $rel_er -ne 0 ]]; then
        HAD_FAIL=1
        [[ "$FAIL_FAST" == 1 ]] && STOP_RUN=1
        log "fail cargo_lib_related (${rel_dur}s)"
      else
        log "pass cargo_lib_related (${rel_dur}s)"
      fi
    fi
  else
    log "skip cargo_lib_related (filter)"
  fi
fi

if [[ "$STOP_RUN" != 1 ]]; then
  if should_run "cargo_integration_related"; then
    if [[ "$DRY_RUN" == 1 ]]; then
      log "dry-run cargo_integration_related"
      record "cargo_integration_related" "集成测（related）" "reclaim/fallback" \
        "cargo test --test integration filters" "skip" "0" "" "dry-run" "cargo" "cargo_integration_related"
    else
      rel_logf="$LOG_DIR/cargo_integration_related.log"
      log "RUN cargo_integration_related"
      rel_t0=$(date +%s.%N)
      set +e
      (
        cd "$ROOT"
        cargo test --release --test integration reclaim -- --nocapture
        cargo test --release --test integration fallback -- --nocapture
      ) >"$rel_logf" 2>&1
      rel_rc=$?
      set -e
      rel_t1=$(date +%s.%N)
      rel_dur=$(python3 -c "print(round(float('$rel_t1')-float('$rel_t0'), 3))")
      set +e
      python3 "$ROOT/tests/scripts/expand_cargo_log.py" \
        --suite cargo_integration_related \
        --title "集成测（related：reclaim/fallback）" \
        --purpose "仅跑 integration 中名含 reclaim 或 fallback 的用例。" \
        --description "cargo test --test integration reclaim|fallback" \
        --log "$rel_logf" --duration "$rel_dur" --rc "$rel_rc" \
        --jsonl "$RESULTS_JSONL" --root "$ROOT"
      rel_er=$?
      set -e
      if [[ $rel_er -ne 0 ]]; then
        HAD_FAIL=1
        [[ "$FAIL_FAST" == 1 ]] && STOP_RUN=1
        log "fail cargo_integration_related (${rel_dur}s)"
      else
        log "pass cargo_integration_related (${rel_dur}s)"
      fi
    fi
  else
    log "skip cargo_integration_related (filter)"
  fi
fi

if [[ "$STOP_RUN" != 1 ]]; then
run_case \
  "verify_selftest" \
  "data-verify 功能自测" \
  "确认 create --verify 置位、NBD 写读校验、clone+follow 后仍可读，cubestorcli check 清洁。" \
  "tests/scripts/verify_selftest.sh：overlay create --verify + verify-policy=error + nbd_io write/check + clone chain。" \
  "WORKDIR='$WORKDIR_ROOT/verify-selftest' bash '$ROOT/tests/scripts/verify_selftest.sh'" \
  "SELFTEST_OK"
fi

if [[ "$STOP_RUN" != 1 ]]; then
run_case \
  "journal_verify_combo" \
  "journal × verify 组合冒烟" \
  "确认 create 时可单独或同时打开 journal 预留与 data-verify，打开后 NBD 读写正常。" \
  "创建 neither / journal-only / verify-only / both 四卷，起 daemon verify-policy=error，对每卷 write+check。" \
  "bash '$ROOT/tests/scripts/journal_verify_combo.sh' '$WORKDIR_ROOT/jv-combo' '$CLI' '$DAEMON' '$ROOT/tests/scripts/nbd_io.py'" \
  "JOURNAL_VERIFY_COMBO_OK"
fi

if [[ "$STOP_RUN" != 1 ]]; then
run_case \
  "fallback_correctness" \
  "shared-fallback 正确性" \
  "用小 loop 本地盘控制水位，验证进入/滞后保持/退出 fallback、映射落点、反复进出、sync/clone/check。" \
  "tests/scripts/fallback_correctness.sh（verify-policy=error）。" \
  "WORKDIR='$WORKDIR_ROOT/fallback' bash '$ROOT/tests/scripts/fallback_correctness.sh'" \
  "FALLBACK_CORRECTNESS_OK"
fi

if [[ "$STOP_RUN" != 1 ]]; then
run_case \
  "reclaim_correctness" \
  "reclaim 正确性" \
  "验证 L0 dry-run、L1 只删 orphan、L2 水位与 priority、打开卷跳过、unsynced 不删、锁 busy、daemon reclaim、prepare 恢复可读。" \
  "tests/scripts/reclaim_correctness.sh。" \
  "WORKDIR='$WORKDIR_ROOT/reclaim' bash '$ROOT/tests/scripts/reclaim_correctness.sh'" \
  "RECLAIM_CORRECTNESS_OK"
fi

QUICK_RESIZE_SPEC=${RESIZE_SPEC:-'64M:32M:2 128M:64M:2'}
QUICK_CLONE_SEC=${CLONE_DURATION_SEC:-60}
FULL_CLONE_SEC=${CLONE_DURATION_SEC:-600}

# All variants registered; should_run() applies profile / --only / --skip filters.
if [[ "$STOP_RUN" != 1 ]]; then
run_case \
  "resize_ext4_smoke" \
  "resize + ext4 冒烟（quick）" \
  "用较短尺寸序列验证 resize/resize2fs/内容校验主路径，便于报表快速出具。" \
  "SIZES_SPEC='$QUICK_RESIZE_SPEC'。" \
  "WORKDIR='$WORKDIR_ROOT/resize-smoke' VERIFY=1 SIZES_SPEC='$QUICK_RESIZE_SPEC' bash '$ROOT/tests/scripts/resize_ext4_torture.sh'" \
  "RESIZE_EXT4_TORTURE_OK"
fi

if [[ "$STOP_RUN" != 1 ]]; then
run_case \
  "resize_ext4" \
  "resize + ext4 反复扩容" \
  "确认离线 resize 后内核大小、resize2fs、历史文件哈希仍正确；覆盖多起始容量并跨 1G。" \
  "tests/scripts/resize_ext4_torture.sh 默认多组尺寸。" \
  "WORKDIR='$WORKDIR_ROOT/resize' VERIFY=1 bash '$ROOT/tests/scripts/resize_ext4_torture.sh'" \
  "RESIZE_EXT4_TORTURE_OK"
fi

if [[ "$STOP_RUN" != 1 ]]; then
run_case \
  "resize_large_1g_10g" \
  "大容量 resize 1G→10G" \
  "确认从 1G 连续扩到 10G（及 2G 大步进到 10G）时数据与文件系统一致。" \
  "SIZES_SPEC='1G:1G:9 2G:4G:2' resize_ext4_torture.sh" \
  "WORKDIR='$WORKDIR_ROOT/resize-large' VERIFY=1 SIZES_SPEC='1G:1G:9 2G:4G:2' bash '$ROOT/tests/scripts/resize_ext4_torture.sh'" \
  "RESIZE_EXT4_TORTURE_OK"
fi

if [[ "$STOP_RUN" != 1 ]]; then
run_case \
  "verify_clone_torture_smoke" \
  "verify clone-chain 冒烟（quick）" \
  "短时 clone-chain 确认 verify 路径无立即失败。" \
  "DURATION_SEC=$QUICK_CLONE_SEC。" \
  "WORKDIR='$WORKDIR_ROOT/clone-smoke' DURATION_SEC=$QUICK_CLONE_SEC bash '$ROOT/tests/scripts/verify_clone_torture.sh'" \
  "TORTURE_OK"
fi

if [[ "$STOP_RUN" != 1 ]]; then
run_case \
  "verify_clone_torture" \
  "verify clone-chain 长时正确性" \
  "开启 verify 后反复 write→check→clone→follow-check，覆盖长时间数据正确性。" \
  "DURATION_SEC=$FULL_CLONE_SEC（可用 --clone-duration 覆盖）。" \
  "WORKDIR='$WORKDIR_ROOT/clone-torture' DURATION_SEC=$FULL_CLONE_SEC bash '$ROOT/tests/scripts/verify_clone_torture.sh'" \
  "TORTURE_OK"
fi

if [[ "$STOP_RUN" != 1 ]]; then
if [[ "$NO_PERF" == 1 ]]; then
  skip_case \
    "verify_perf_compare" \
    "无 --verify 路径性能对比" \
    "对比 baseline 与当前无 verify 热路径吞吐。" \
    "tests/scripts/verify_perf_compare.sh。" \
    "disabled by --no-perf"
elif [[ -x /tmp/cubestor-base/target/release/cubestord ]]; then
  run_case \
    "verify_perf_compare" \
    "无 --verify 路径性能对比" \
    "对比 baseline（无 verify 功能前）与当前 create 不带 --verify 的 NBD 吞吐，确认无劣化超阈。" \
    "tests/scripts/verify_perf_compare.sh（依赖 /tmp/cubestor-base）。" \
    "BASE_DIR=/tmp/cubestor-base WORKDIR='$WORKDIR_ROOT/perf' bash '$ROOT/tests/scripts/verify_perf_compare.sh'" \
    "NO_VERIFY_PATH_OK|=== done ==="
else
  skip_case \
    "verify_perf_compare" \
    "无 --verify 路径性能对比" \
    "对比 baseline 与当前无 verify 热路径吞吐。" \
    "需要预先构建的 /tmp/cubestor-base release 二进制。" \
    "baseline missing at /tmp/cubestor-base"
fi
fi

if [[ "$KEEP_WORKDIR" != 1 && "$DRY_RUN" != 1 ]]; then
  if [[ "$HAD_FAIL" == 1 ]]; then
    log "keeping workdir due to failures: $WORKDIR_ROOT"
  else
    log "removing workdir: $WORKDIR_ROOT"
    rm -rf "$WORKDIR_ROOT"
  fi
fi

############################################
# Render HTML
############################################
END_TS=$(date -Is)
END_EPOCH=$(date +%s)
ELAPSED=$((END_EPOCH - START_EPOCH))

set +e
python3 "$ROOT/tests/scripts/render_report.py" \
  --jsonl "$RESULTS_JSONL" \
  --html "$HTML_PATH" \
  --json-out "$JSON_PATH" \
  --root "$ROOT" \
  --stamp "$STAMP" \
  --start-ts "$START_TS" \
  --end-ts "$END_TS" \
  --elapsed "$ELAPSED" \
  --profile "$PROFILE" \
  --git-branch "$GIT_BRANCH" \
  --git-commit "$GIT_COMMIT" \
  --git-short "$GIT_COMMIT_SHORT" \
  --git-describe "$GIT_DESCRIBE" \
  --git-dirty "$GIT_DIRTY"
RC=$?
set -e

# Flat stamped copy at outdir root for easy discovery across runs
cp -f "$HTML_PATH" "$HTML_COPY"
cp -f "$JSON_PATH" "$OUTDIR/cubestor-results-${STAMP}.json"

if [[ "$UPDATE_LATEST" == 1 ]]; then
  ln -sfn "runs/$STAMP" "$OUTDIR/latest"
  ln -sfn "cubestor-report-${STAMP}.html" "$OUTDIR/cubestor-report-latest.html"
fi

if [[ "$RETAIN_N" != 0 ]]; then
  prune_old_runs "$RETAIN_N"
fi

log "report: $HTML_PATH"
log "copy:   $HTML_COPY"
log "json:   $JSON_PATH"
log "latest: $OUTDIR/latest"
# Always print paths even on FAIL; preserve overall exit status.
exit "$RC"
