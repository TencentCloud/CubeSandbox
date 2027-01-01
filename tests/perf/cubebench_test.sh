#!/bin/bash

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=cubebench.sh
source "${CUBEBENCH_SCRIPT:-${SCRIPT_DIR}/cubebench.sh}"

assert_cpu_config() {
	local name="$1" expected="$2" input="$3" actual
	actual="$(parse_cpu_config <<<"$input")"
	if [ "$actual" != "$expected" ]; then
		printf 'FAIL: %s\nexpected: %s\nactual:   %s\n' "$name" "$expected" "$actual" >&2
		return 1
	fi
	printf 'PASS: %s\n' "$name"
}

assert_report_line() {
	local expected="$1" report="$2"
	if ! grep -Fxq "$expected" "$report"; then
		printf 'FAIL: report missing line: %s\nreport:\n' "$expected" >&2
		cat "$report" >&2
		return 1
	fi
}

tmp_root="$(mktemp -d)"
trap 'rm -rf "$tmp_root"' EXIT

# Args: dir online present then one "cpu:package:core_cpus_list" per on-line CPU.
make_cpu_sysfs() {
	local dir="$1" online="$2" present="$3" spec cpu pkg core
	shift 3
	mkdir -p "$dir"
	printf '%s\n' "$online" >"${dir}/online"
	[ -z "$present" ] || printf '%s\n' "$present" >"${dir}/present"
	for spec in "$@"; do
		IFS=: read -r cpu pkg core <<<"$spec"
		mkdir -p "${dir}/cpu${cpu}/topology"
		printf '%s\n' "$pkg" >"${dir}/cpu${cpu}/topology/physical_package_id"
		printf '%s\n' "$core" >"${dir}/cpu${cpu}/topology/core_cpus_list"
	done
}

assert_sysfs_cpu_config() {
	local name="$1" expected="$2" dir="$3" actual
	actual="$(sysfs_cpu_config "$dir")" || actual="<failed>"
	if [ "$actual" != "$expected" ]; then
		printf 'FAIL: %s\nexpected: %s\nactual:   %s\n' "$name" "$expected" "$actual" >&2
		return 1
	fi
	printf 'PASS: %s\n' "$name"
}

assert_cpu_config "complete topology" \
	"192 logical CPUs (2 sockets, 48 cores/socket, 2 threads/core); On-line CPU(s) list: 0-191" \
	$'CPU(s):                 192\n  On-line CPU(s) list:  0-191\n    Thread(s) per core: 2\n    Core(s) per socket: 48\n    Socket(s):          2'

assert_cpu_config "singular topology" \
	"1 logical CPU (1 socket, 1 core/socket, 1 thread/core); On-line CPU(s) list: 0" \
	$'CPU(s): 1\nOn-line CPU(s) list: 0\nSocket(s): 1\nCore(s) per socket: 1\nThread(s) per core: 1'

assert_cpu_config "partially on-line" \
	"8 logical CPUs, 6 on-line (1 socket, 4 cores/socket, 2 threads/core); On-line CPU(s) list: 0-3,6,7" \
	$'CPU(s): 8\nOn-line CPU(s) list: 0-3,6,7\nSocket(s): 1\nCore(s) per socket: 4\nThread(s) per core: 2'

assert_cpu_config "missing field" "unknown" \
	$'CPU(s): 8\nOn-line CPU(s) list: 0-7\nSocket(s): 1\nCore(s) per socket: 4'

assert_cpu_config "legacy output without on-line list" \
	"8 logical CPUs (1 socket, 4 cores/socket, 2 threads/core)" \
	$'CPU(s): 8\nSocket(s): 1\nCore(s) per socket: 4\nThread(s) per core: 2'

assert_cpu_config "malformed on-line list" \
	"8 logical CPUs (1 socket, 4 cores/socket, 2 threads/core)" \
	$'CPU(s): 8\nOn-line CPU(s) list: broken\nSocket(s): 1\nCore(s) per socket: 4\nThread(s) per core: 2'

assert_cpu_config "malformed field" "unknown" \
	$'CPU(s): 8\nOn-line CPU(s) list: 0-7\nSocket(s): two\nCore(s) per socket: 4\nThread(s) per core: 2'

assert_cpu_config "zero field" "unknown" \
	$'CPU(s): 8\nOn-line CPU(s) list: 0-7\nSocket(s): 1\nCore(s) per socket: 4\nThread(s) per core: 0'

assert_cpu_config "no lscpu output" "unknown" ""

make_cpu_sysfs "${tmp_root}/smt" "0-7" "0-7" \
	0:0:0,4 1:0:1,5 2:0:2,6 3:0:3,7 4:0:0,4 5:0:1,5 6:0:2,6 7:0:3,7
assert_sysfs_cpu_config "sysfs uniform SMT" \
	"8 logical CPUs; on-line topology (1 socket, 4 cores/socket, 2 threads/core); On-line CPU(s) list: 0-7" \
	"${tmp_root}/smt"

make_cpu_sysfs "${tmp_root}/multi" "0-3" "0-3" \
	0:0:0 1:0:1 2:1:2 3:1:3
assert_sysfs_cpu_config "sysfs two sockets" \
	"4 logical CPUs; on-line topology (2 sockets, 2 cores/socket, 1 thread/core); On-line CPU(s) list: 0-3" \
	"${tmp_root}/multi"

make_cpu_sysfs "${tmp_root}/offline" "0-2,4-6" "0-7" \
	0:0:0,4 1:0:1,5 2:0:2,6 4:0:0,4 5:0:1,5 6:0:2,6
assert_sysfs_cpu_config "sysfs with off-line CPUs" \
	"8 logical CPUs, 6 on-line; on-line topology (1 socket, 3 cores/socket, 2 threads/core); On-line CPU(s) list: 0-2,4-6" \
	"${tmp_root}/offline"

make_cpu_sysfs "${tmp_root}/partial-smt" "0,2" "0-3" 0:0:0-1 2:0:2-3
assert_sysfs_cpu_config "sysfs with off-line SMT siblings" \
	"4 logical CPUs, 2 on-line; on-line topology (1 socket, 2 cores/socket, 1 thread/core); On-line CPU(s) list: 0,2" \
	"${tmp_root}/partial-smt"

make_cpu_sysfs "${tmp_root}/hybrid" "0-5" "0-5" \
	0:0:0-1 1:0:0-1 2:0:2-3 3:0:2-3 4:0:4 5:0:5
assert_sysfs_cpu_config "sysfs hybrid cores" \
	"6 logical CPUs; on-line topology (1 socket, 4 cores/socket, 1-2 threads/core); On-line CPU(s) list: 0-5" \
	"${tmp_root}/hybrid"

make_cpu_sysfs "${tmp_root}/no-present" "0-1" "" 0:0:0 1:0:1
assert_sysfs_cpu_config "sysfs without present file" \
	"2 logical CPUs; on-line topology (1 socket, 2 cores/socket, 1 thread/core); On-line CPU(s) list: 0-1" \
	"${tmp_root}/no-present"

make_cpu_sysfs "${tmp_root}/thread-siblings" "0-1" "0-1" 0:0:0-1 1:0:0-1
for cpu in 0 1; do
	mv "${tmp_root}/thread-siblings/cpu${cpu}/topology/core_cpus_list" \
		"${tmp_root}/thread-siblings/cpu${cpu}/topology/thread_siblings_list"
done
assert_sysfs_cpu_config "sysfs thread siblings fallback" \
	"2 logical CPUs; on-line topology (1 socket, 1 core/socket, 2 threads/core); On-line CPU(s) list: 0-1" \
	"${tmp_root}/thread-siblings"

make_cpu_sysfs "${tmp_root}/invalid-package" "0" "0" 0:-1:0
assert_sysfs_cpu_config "sysfs invalid package id" "<failed>" "${tmp_root}/invalid-package"

make_cpu_sysfs "${tmp_root}/invalid-core-list" "0" "0" 0:0:broken
assert_sysfs_cpu_config "sysfs invalid core list" "<failed>" "${tmp_root}/invalid-core-list"

make_cpu_sysfs "${tmp_root}/wrong-core-list" "0" "0" 0:0:1
assert_sysfs_cpu_config "sysfs core list excludes CPU" "<failed>" "${tmp_root}/wrong-core-list"

make_cpu_sysfs "${tmp_root}/no-topology" "0-1" "0-1" 0:0:0
assert_sysfs_cpu_config "sysfs missing topology" "<failed>" "${tmp_root}/no-topology"

assert_sysfs_cpu_config "sysfs missing tree" "<failed>" "${tmp_root}/does-not-exist"

lscpu() {
	[ "${LC_ALL:-}" = C ] || return 1
	printf '%s\n' \
		'CPU(s): 8' \
		'  On-line CPU(s) list: 0-7' \
		'    Socket(s): 1' \
		'    Core(s) per socket: 4' \
		'    Thread(s) per core: 2' \
		'CPU:' \
		'  Model name: Test CPU' \
		'NUMA:' \
		'  NUMA node(s): 1'
}

get_node_count() {
	printf '1\n'
}

run_print_test_env() {
	(
		set +e +u +o pipefail
		print_test_env
	) >/dev/null
}

report="${tmp_root}/report.md"
# shellcheck disable=SC2034 # Read by print_test_env from the sourced script.
CUBELET_CONF="${report}.missing"
# shellcheck disable=SC2034 # Read by print_test_env from the sourced script.
OUTPUT_MD="$report"

# shellcheck disable=SC2034 # Read by print_test_env from the sourced script.
CPU_SYSFS_DIR="${tmp_root}/multi"
run_print_test_env
assert_report_line '| CPU Model | Test CPU |' "$report"
assert_report_line '| CPU Config | 4 logical CPUs; on-line topology (2 sockets, 2 cores/socket, 1 thread/core); On-line CPU(s) list: 0-3 |' "$report"
assert_report_line '| NUMA Nodes | 1 |' "$report"
printf 'PASS: sysfs environment report\n'

: >"$report"
# shellcheck disable=SC2034 # Read by print_test_env from the sourced script.
CPU_SYSFS_DIR="${tmp_root}/invalid-package"
run_print_test_env
assert_report_line '| CPU Config | 8 logical CPUs (1 socket, 4 cores/socket, 2 threads/core); On-line CPU(s) list: 0-7 |' "$report"
printf 'PASS: invalid sysfs lscpu fallback report\n'

: >"$report"
# shellcheck disable=SC2034 # Read by print_test_env from the sourced script.
CPU_SYSFS_DIR="${tmp_root}/does-not-exist"
run_print_test_env
assert_report_line '| CPU Config | 8 logical CPUs (1 socket, 4 cores/socket, 2 threads/core); On-line CPU(s) list: 0-7 |' "$report"
printf 'PASS: missing sysfs lscpu fallback report\n'

assert_eq() {
	local name="$1" expected="$2" actual="$3"
	if [ "$actual" != "$expected" ]; then
		printf 'FAIL: %s\nexpected:\n%s\nactual:\n%s\n' "$name" "$expected" "$actual" >&2
		return 1
	fi
	printf 'PASS: %s\n' "$name"
}

assert_tiers() {
	local name="$1" expected="$2" max_conc="$3"
	shift 3
	local actual
	actual="$(build_concurrency_tiers "$max_conc" "$@" | paste -sd' ' -)"
	assert_eq "$name" "$expected" "$actual"
}

# ---- online CPU count detection ----
mkdir -p "${tmp_root}/online-96" "${tmp_root}/online-bad"
printf '0-95\n' >"${tmp_root}/online-96/online"
printf 'broken\n' >"${tmp_root}/online-bad/online"

assert_eq "online cpu count from sysfs contiguous" "96" "$(get_online_cpu_count "${tmp_root}/online-96")"
assert_eq "online cpu count from sysfs non-contiguous" "6" "$(get_online_cpu_count "${tmp_root}/offline")"
assert_eq "online cpu count fallback to lscpu on missing sysfs" "8" "$(get_online_cpu_count "${tmp_root}/does-not-exist")"
assert_eq "online cpu count fallback to lscpu on malformed sysfs" "8" "$(get_online_cpu_count "${tmp_root}/online-bad")"

assert_eq "online cpu count lscpu CPU(s) fallback when online list absent" "24" "$(
	# shellcheck disable=SC2317 # Invoked indirectly by get_online_cpu_count.
	lscpu() {
		printf '%s\n' 'CPU(s): 24'
	}
	get_online_cpu_count "${tmp_root}/does-not-exist"
)"

assert_eq "online cpu count falls through malformed getconf to nproc" "12" "$(
	# shellcheck disable=SC2317 # Invoked indirectly by get_online_cpu_count.
	lscpu() { return 1; }
	getconf() { printf '%s\n' unknown; }
	nproc() { printf '%s\n' 12; }
	get_online_cpu_count "${tmp_root}/does-not-exist"
)"

# ---- concurrency tier scaling (1, then increments of 8 up to online CPUs) ----
assert_tiers "tiers on 96 CPUs" "1 8 16 24 32 40 48 56 64 72 80 88 96" 96
assert_tiers "tiers on 192 CPUs" "1 8 16 24 32 40 48 56 64 72 80 88 96 104 112 120 128 136 144 152 160 168 176 184 192" 192
assert_tiers "tiers on 72 CPUs" "1 8 16 24 32 40 48 56 64 72" 72
assert_tiers "tiers on 56 CPUs" "1 8 16 24 32 40 48 56" 56
assert_tiers "tiers on 16 CPUs" "1 8 16" 16
assert_tiers "tiers on 8 CPUs" "1 8" 8
assert_tiers "tiers on 7 CPUs" "1 7" 7
assert_tiers "tiers on 4 CPUs" "1 4" 4
assert_tiers "tiers on 2 CPUs" "1 2" 2
assert_tiers "tiers on 1 CPU" "1" 1
assert_tiers "tiers when online CPUs unknown" "1" ""
assert_tiers "tiers for zero CPU value" "1" 0
assert_tiers "tiers for negative CPU value" "1" -1
assert_tiers "tiers for malformed CPU value" "1" 8x

CPU_SYSFS_DIR="${tmp_root}/online-96"
assert_eq "all sections use online CPU tiers" "1 8 16 24 32 40 48 56 64 72 80 88 96" "$(concurrency_tiers | paste -sd' ' -)"
CPU_SYSFS_DIR="${tmp_root}/online-128"
mkdir -p "$CPU_SYSFS_DIR"
printf '0-127\n' >"${CPU_SYSFS_DIR}/online"
assert_eq "all sections reach 128 online CPUs" "1 8 16 24 32 40 48 56 64 72 80 88 96 104 112 120 128" "$(concurrency_tiers | paste -sd' ' -)"
CPU_SYSFS_DIR="${tmp_root}/does-not-exist"
assert_eq "tiers use lscpu fallback" "1 8" "$(concurrency_tiers | paste -sd' ' -)"
CUBE_BENCH_MAX_CONCURRENCY=72
assert_eq "explicit concurrency ceiling overrides runner CPUs" "1 8 16 24 32 40 48 56 64 72" "$(concurrency_tiers | paste -sd' ' -)"
unset CUBE_BENCH_MAX_CONCURRENCY

# ---- clone count and high-tier round scaling ----
assert_eq "section 4.5 clones c=1" "1" "$(section_4_5_clones 1)"
assert_eq "section 4.5 clones c=96" "100" "$(section_4_5_clones 96)"
assert_eq "section 4.5 clones c=100" "100" "$(section_4_5_clones 100)"
assert_eq "section 4.5 clones c=101" "101" "$(section_4_5_clones 101)"
assert_eq "section 4.5 clones c=128" "128" "$(section_4_5_clones 128)"
assert_eq "section 4 rounds preserve low tiers" "5" "$(section_4_rounds 16 5)"
assert_eq "section 4 rounds reduce middle tiers" "3" "$(section_4_rounds 24 5)"
assert_eq "section 4 rounds bound high tiers" "1" "$(section_4_rounds 72 5)"

# ---- mocked section invocations (3.2, 4.1, 4.3, 4.4, 4.5, 4.6) ----
mkdir -p "${tmp_root}/online-128"
printf '0-127\n' >"${tmp_root}/online-128/online"

s32_calls="${tmp_root}/s32.calls"
s32_work="${tmp_root}/s32_work"
s32_report="${tmp_root}/s32.md"
mkdir -p "$s32_work"
# shellcheck disable=SC2034,SC2317 # Mock overrides invoked indirectly by sourced section_3_2.
(
	set +e +u +o pipefail
	CPU_SYSFS_DIR="${tmp_root}/online-96"
	WORK_DIR="$s32_work"
	OUTPUT_MD="$s32_report"
	BENCH_TABLE="${s32_work}/bench_table.py"
	write_bench_table_py "$BENCH_TABLE"
	env_reset() { return 0; }
	print_sandbox_count() { return 0; }
	run_cube_bench() {
		printf '%s\n' "$*" >>"$s32_calls"
		local c="" n="" out=""
		while [ "$#" -gt 0 ]; do
			case "$1" in
			-c) c="$2"; shift 2 ;;
			-n) n="$2"; shift 2 ;;
			-o) out="$2"; shift 2 ;;
			*) shift ;;
			esac
		done
		printf '{"config":{"concurrency":%s,"total":%s},"summary":{"successful":%s,"total_time_s":1.0,"throughput_qps":%s},"create":{"count":%s,"avg":10.0,"min":5.0,"p95":15.0,"max":20.0}}\n' \
			"$c" "$n" "$n" "$n" "$n" >"$out"
	}
	section_3_2
) >/dev/null

expected_s32_calls() {
	local ceiling="$1" expected="" c requests
	while IFS= read -r c; do
		requests=$((2 * c))
		[ "$requests" -lt 20 ] && requests=20
		expected+="${expected:+$'\n'}-c ${c} -n ${requests} -m create-only -o report_c${c}.json"
	done < <(build_concurrency_tiers "$ceiling")
	printf '%s' "$expected"
}

assert_eq "section 3.2 scales requests per tier" "$(expected_s32_calls 96)" "$(cat "$s32_calls")"

s32_remote_calls="${tmp_root}/s32_remote.calls"
# shellcheck disable=SC2034,SC2317 # Mock overrides invoked indirectly by sourced section_3_2.
(
	set +e +u +o pipefail
	CPU_SYSFS_DIR="${tmp_root}/online-96"
	CUBE_BENCH_MAX_CONCURRENCY=128
	WORK_DIR="${tmp_root}/s32_remote_work"
	OUTPUT_MD="${tmp_root}/s32_remote.md"
	BENCH_TABLE="${WORK_DIR}/bench_table.py"
	mkdir -p "$WORK_DIR"
	write_bench_table_py "$BENCH_TABLE"
	env_reset() { return 0; }
	print_sandbox_count() { return 0; }
	run_cube_bench() {
		printf '%s\n' "$*" >>"$s32_remote_calls"
		local c="" n="" out=""
		while [ "$#" -gt 0 ]; do
			case "$1" in
			-c) c="$2"; shift 2 ;;
			-n) n="$2"; shift 2 ;;
			-o) out="$2"; shift 2 ;;
			*) shift ;;
			esac
		done
		printf '{"config":{"concurrency":%s,"total":%s},"summary":{"successful":%s}}\n' "$c" "$n" "$n" >"$out"
	}
	section_3_2
) >/dev/null
assert_eq "section 3.2 scales requests to larger remote ceiling" "$(expected_s32_calls 128)" "$(cat "$s32_remote_calls")"

s32_remote_small_calls="${tmp_root}/s32_remote_small.calls"
# shellcheck disable=SC2034,SC2317 # Mock overrides invoked indirectly by sourced section_3_2.
(
	set +e +u +o pipefail
	CPU_SYSFS_DIR="${tmp_root}/online-96"
	CUBE_BENCH_MAX_CONCURRENCY=16
	WORK_DIR="${tmp_root}/s32_remote_small_work"
	OUTPUT_MD="${tmp_root}/s32_remote_small.md"
	BENCH_TABLE="${WORK_DIR}/bench_table.py"
	mkdir -p "$WORK_DIR"
	write_bench_table_py "$BENCH_TABLE"
	env_reset() { return 0; }
	print_sandbox_count() { return 0; }
	run_cube_bench() {
		printf '%s\n' "$*" >>"$s32_remote_small_calls"
		local c="" n="" out=""
		while [ "$#" -gt 0 ]; do
			case "$1" in
			-c) c="$2"; shift 2 ;;
			-n) n="$2"; shift 2 ;;
			-o) out="$2"; shift 2 ;;
			*) shift ;;
			esac
		done
		printf '{"config":{"concurrency":%s,"total":%s},"summary":{"successful":%s}}\n' "$c" "$n" "$n" >"$out"
	}
	section_3_2
) >/dev/null
assert_eq "section 3.2 request count honors smaller remote ceiling" "$(expected_s32_calls 16)" "$(cat "$s32_remote_small_calls")"

# shellcheck disable=SC2034,SC2317 # Mock overrides invoked indirectly by sourced section_4_* functions.
run_mock_4x_section() {
	local fn="$1" sysfs="$2" log="$3"
	: >"$log"
	(
		set +e +u +o pipefail
		unset CUBE_BENCH_MAX_CONCURRENCY
		CPU_SYSFS_DIR="$sysfs"
		DATA_TXT="${tmp_root}/mock_data.txt"
		prepare_snapshot_bench() { return 0; }
		env_reset() { return 0; }
		run_bench_tier() {
			printf '%s\n' "$*" >>"$log"
		}
		emit_section_table() {
			printf 'TOTAL=%s\n' "$2" >>"$log"
		}
		"$fn"
	) >/dev/null
}

expected_4x_calls() {
	local script="$1" max_conc="$2" low_tier_rounds="$3" expected="" c n
	while IFS= read -r c; do
		n="$(section_4_rounds "$c" "$low_tier_rounds")"
		expected+="${expected:+$'\n'}python ${script} -c ${c} -n ${n} --no-header"
	done < <(build_concurrency_tiers "$max_conc")
	printf '%s\nTOTAL=%s' "$expected" "$(build_concurrency_tiers "$max_conc" | wc -l | tr -d ' ')"
}

s41_calls="${tmp_root}/s41.calls"
run_mock_4x_section section_4_1 "${tmp_root}/online-96" "$s41_calls"
expected_s41="$(expected_4x_calls bench_snapshot_concurrency.py 96 5)"
assert_eq "section 4.1 concurrency tiers on 96 CPUs" "$expected_s41" "$(cat "$s41_calls")"

s43_calls="${tmp_root}/s43.calls"
run_mock_4x_section section_4_3 "${tmp_root}/online-96" "$s43_calls"
expected_s43="$(expected_4x_calls bench_create_concurrency.py 96 3)"
assert_eq "section 4.3 concurrency tiers on 96 CPUs" "$expected_s43" "$(cat "$s43_calls")"

s44_calls="${tmp_root}/s44.calls"
run_mock_4x_section section_4_4 "${tmp_root}/online-96" "$s44_calls"
expected_s44="$(expected_4x_calls bench_rollback_concurrency.py 96 5)"
assert_eq "section 4.4 concurrency tiers on 96 CPUs" "$expected_s44" "$(cat "$s44_calls")"

s45_calls="${tmp_root}/s45.calls"
run_mock_4x_section section_4_5 "${tmp_root}/online-128" "$s45_calls"
expected_s45=""
while IFS= read -r c; do
	n="$(section_4_5_clones "$c")"
	if [ "$c" -eq 1 ]; then rounds=5; elif [ "$c" -le 64 ]; then rounds=2; else rounds=1; fi
	expected_s45+="${expected_s45:+$'\n'}python bench_clone_concurrency.py -n ${n} -c ${c} --rounds ${rounds} --no-header"
done < <(build_concurrency_tiers 128)
expected_s45+=$'\nTOTAL=17'
assert_eq "section 4.5 concurrency tiers on 128 CPUs" "$expected_s45" "$(cat "$s45_calls")"

s47_calls="${tmp_root}/s47.calls"
run_mock_4x_section section_4_6 "${tmp_root}/online-96" "$s47_calls"
expected_s47="$(expected_4x_calls bench_pause_resume_concurrency.py 96 5)"
assert_eq "section 4.6 concurrency tiers on 96 CPUs" "$expected_s47" "$(cat "$s47_calls")"

# ---- section 3.3 grows by 100 sandboxes until CUBE_BENCH_MVM_TARGET ----
assert_eq "QUOTA_MIN_MVM remains 2000" "2000" "$QUOTA_MIN_MVM"

s33_report="${tmp_root}/s33_default.md"
s33_calls="${tmp_root}/s33_default.calls"
# shellcheck disable=SC2034,SC2317 # Mock overrides invoked indirectly by sourced run_mvm_bench.
(
	set +e +u +o pipefail
	unset CUBE_BENCH_MVM_TARGET CUBE_BENCH_MVM_MAX
	OUTPUT_MD="$s33_report"
	live=0
	sleep() { return 0; }
	get_used_mem() { printf '%s\n' $((10000 + live * 20)); }
	get_sandbox_count() { printf '%s\n' "$live"; }
	run_cube_bench() {
		printf '%s\n' "$*" >>"$s33_calls"
		local n=0
		while [ "$#" -gt 0 ]; do
			case "$1" in
			-n) n="$2"; shift 2 ;;
			*) shift ;;
			esac
		done
		live=$((live + n))
	}
	run_mvm_bench
) >/dev/null 2>&1

assert_eq "section 3.3 default target batch count stops at quota recommendation" "20" "$(wc -l <"$s33_calls" | tr -d ' ')"
assert_report_line '| 2000           | 50000          MiB | ~ 20.00 MiB |' "$s33_report"
if grep -q '| 2100' "$s33_report"; then
	printf 'FAIL: section 3.3 exceeded the default target\n' >&2
	exit 1
fi
assert_report_line '> stopped at the default target (2000); the last row is a floor, not the observed capacity.' "$s33_report"
printf 'PASS: section 3.3 default target follows quota recommendation\n'

s33_partial_report="${tmp_root}/s33_partial.md"
s33_partial_calls="${tmp_root}/s33_partial.calls"
# shellcheck disable=SC2034,SC2317 # Mock overrides invoked indirectly by sourced run_mvm_bench.
(
	set +e +u +o pipefail
	unset CUBE_BENCH_MVM_MAX
	CUBE_BENCH_MVM_TARGET=250
	OUTPUT_MD="$s33_partial_report"
	live=0
	sleep() { return 0; }
	get_used_mem() { printf '%s\n' $((10000 + live * 20)); }
	get_sandbox_count() { printf '%s\n' "$live"; }
	run_cube_bench() {
		printf '%s\n' "$*" >>"$s33_partial_calls"
		local n=0
		while [ "$#" -gt 0 ]; do
			case "$1" in
			-n) n="$2"; shift 2 ;;
			*) shift ;;
			esac
		done
		live=$((live + n))
	}
	run_mvm_bench
) >/dev/null 2>&1

expected_s33_partial=$'-c 50 -n 100 -m create-only\n-c 50 -n 100 -m create-only\n-c 50 -n 50 -m create-only'
assert_eq "section 3.3 clamps final batch to target" "$expected_s33_partial" "$(cat "$s33_partial_calls")"
assert_report_line '| 250            | 15000          MiB | ~ 20.00 MiB |' "$s33_partial_report"
printf 'PASS: section 3.3 partial final batch reaches target\n'

s33_retry_calls="${tmp_root}/s33_retry.calls"
# shellcheck disable=SC2034,SC2317 # Mock overrides invoked indirectly by sourced run_mvm_bench.
(
	set +e +u +o pipefail
	unset CUBE_BENCH_MVM_MAX
	CUBE_BENCH_MVM_TARGET=1000
	OUTPUT_MD="${tmp_root}/s33_retry.md"
	live=0
	sleep() { return 0; }
	get_used_mem() { printf '%s\n' $((10000 + live * 20)); }
	get_sandbox_count() { printf '%s\n' "$live"; }
	run_cube_bench() {
		printf '%s\n' "$*" >>"$s33_retry_calls"
		local n=0
		while [ "$#" -gt 0 ]; do
			case "$1" in
			-n) n="$2"; shift 2 ;;
			*) shift ;;
			esac
		done
		if [ "$n" -gt 95 ]; then n=95; fi
		live=$((live + n))
	}
	run_mvm_bench
) >/dev/null 2>&1
assert_eq "section 3.3 retries partial batches until target" "11" "$(wc -l <"$s33_retry_calls" | tr -d ' ')"
assert_report_line '| 1000 (actual)  | 30000          MiB | ~ 20.00 MiB |' "${tmp_root}/s33_retry.md"

s33_slow_retry_calls="${tmp_root}/s33_slow_retry.calls"
# shellcheck disable=SC2034,SC2317 # Mock overrides invoked indirectly by sourced run_mvm_bench.
(
	set +e +u +o pipefail
	unset CUBE_BENCH_MVM_MAX
	CUBE_BENCH_MVM_TARGET=1000
	OUTPUT_MD="${tmp_root}/s33_slow_retry.md"
	live=0
	sleep() { return 0; }
	get_used_mem() { printf '%s\n' $((10000 + live * 20)); }
	get_sandbox_count() { printf '%s\n' "$live"; }
	run_cube_bench() {
		printf '%s\n' "$*" >>"$s33_slow_retry_calls"
		local n=0
		while [ "$#" -gt 0 ]; do
			case "$1" in
			-n) n="$2"; shift 2 ;;
			*) shift ;;
			esac
		done
		# Simulate a consistent 50% per-request success rate, including the
		# shrinking batches near the target.
		n=$(((n + 1) / 2))
		live=$((live + n))
	}
	run_mvm_bench
) >/dev/null 2>&1
assert_eq "section 3.3 scales retry headroom for 50-percent batches" "25" "$(wc -l <"$s33_slow_retry_calls" | tr -d ' ')"
assert_report_line '| 1000 (actual)  | 30000          MiB | ~ 20.00 MiB |' "${tmp_root}/s33_slow_retry.md"

s33_zero_calls="${tmp_root}/s33_zero.calls"
if (
	set +e +u +o pipefail
	unset CUBE_BENCH_MVM_MAX
	CUBE_BENCH_MVM_TARGET=100
	OUTPUT_MD="${tmp_root}/s33_zero.md"
	sleep() { return 0; }
	get_used_mem() { printf '%s\n' 10000; }
	get_sandbox_count() { printf '%s\n' 0; }
	run_cube_bench() { printf '%s\n' "$*" >>"$s33_zero_calls"; }
	run_mvm_bench
) >/dev/null 2>&1; then
	printf 'FAIL: section 3.3 accepted zero creations as a density reading\n' >&2
	exit 1
fi
assert_eq "section 3.3 gives small targets enough attempts to detect setup failure" "2" "$(wc -l <"$s33_zero_calls" | tr -d ' ')"

s33_invalid_calls="${tmp_root}/s33_invalid.calls"
if (
	set +e +u +o pipefail
	CUBE_BENCH_MVM_TARGET=0
	unset CUBE_BENCH_MVM_MAX
	OUTPUT_MD="${tmp_root}/s33_invalid.md"
	run_cube_bench() { printf '%s\n' "$*" >>"$s33_invalid_calls"; }
	run_mvm_bench
) >/dev/null 2>&1; then
	printf 'FAIL: section 3.3 accepted an invalid safety target\n' >&2
	exit 1
fi
if [ -e "$s33_invalid_calls" ]; then
	printf 'FAIL: section 3.3 launched work with an invalid safety target\n' >&2
	exit 1
fi
printf 'PASS: section 3.3 fails closed on invalid safety target\n'

s33_legacy_calls="${tmp_root}/s33_legacy.calls"
# shellcheck disable=SC2034,SC2317 # Mock overrides invoked indirectly by sourced run_mvm_bench.
(
	set +e +u +o pipefail
	unset CUBE_BENCH_MVM_TARGET
	CUBE_BENCH_MVM_MAX=250
	OUTPUT_MD="${tmp_root}/s33_legacy.md"
	live=0
	sleep() { return 0; }
	get_used_mem() { printf '%s\n' $((10000 + live * 20)); }
	get_sandbox_count() { printf '%s\n' "$live"; }
	run_cube_bench() {
		printf '%s\n' "$*" >>"$s33_legacy_calls"
		local n=0
		while [ "$#" -gt 0 ]; do
			case "$1" in
			-n) n="$2"; shift 2 ;;
			*) shift ;;
			esac
		done
		live=$((live + n))
	}
	run_mvm_bench
) >/dev/null 2>&1
assert_eq "section 3.3 honors deprecated MVM_MAX cap" "$expected_s33_partial" "$(cat "$s33_legacy_calls")"
assert_report_line '> stopped at the configured target (CUBE_BENCH_MVM_MAX); the last row is a floor, not the observed capacity.' "${tmp_root}/s33_legacy.md"

s33_legacy_large_calls="${tmp_root}/s33_legacy_large.calls"
# shellcheck disable=SC2034,SC2317 # Mock overrides invoked indirectly by sourced run_mvm_bench.
(
	set +e +u +o pipefail
	unset CUBE_BENCH_MVM_TARGET
	CUBE_BENCH_MVM_MAX=1200
	OUTPUT_MD="${tmp_root}/s33_legacy_large.md"
	live=0
	sleep() { return 0; }
	get_used_mem() { printf '%s\n' $((10000 + live * 20)); }
	get_sandbox_count() { printf '%s\n' "$live"; }
	run_cube_bench() {
		printf '%s\n' "$*" >>"$s33_legacy_large_calls"
		local n=0
		while [ "$#" -gt 0 ]; do
			case "$1" in
			-n) n="$2"; shift 2 ;;
			*) shift ;;
			esac
		done
		live=$((live + n))
	}
	run_mvm_bench
) >/dev/null 2>&1
assert_eq "section 3.3 uses deprecated MVM_MAX as alias when target is unset" "12" "$(wc -l <"$s33_legacy_large_calls" | tr -d ' ')"
assert_report_line '> stopped at the configured target (CUBE_BENCH_MVM_MAX); the last row is a floor, not the observed capacity.' "${tmp_root}/s33_legacy_large.md"
