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
	if ! grep -Fxq -- "$expected" "$report"; then
		printf 'FAIL: report missing line: %s\nreport:\n' "$expected" >&2
		cat "$report" >&2
		return 1
	fi
}

tmp_root="$(mktemp -d)"
trap 'rm -rf "$tmp_root"' EXIT

# Template backend reporting prefers storage_backend, falls back across empty
# storage_backend to backend, normalizes omitted legacy fields to xfs, and
# degrades invalid/empty/failing responses to unknown.
(
	cubemaster() { printf '%s\n' '{"storage_backend":"cubestor","backend":"xfs"}'; }
	[ "$(template_backend tpl-1)" = "cubestor" ] || exit 1
)
(
	cubemaster() { printf '%s\n' '{"storage_backend":"  cubestor  "}'; }
	[ "$(template_backend tpl-1)" = "cubestor" ] || exit 1
)
(
	cubemaster() { printf '%s\n' '{"backend":"jfs"}'; }
	[ "$(template_backend tpl-1)" = "jfs" ] || exit 1
)
(
	cubemaster() { printf '%s\n' '{"storage_backend":"","backend":"jfs"}'; }
	[ "$(template_backend tpl-1)" = "jfs" ] || exit 1
)
(
	cubemaster() { printf '%s\n' '{}'; }
	[ "$(template_backend tpl-1)" = "xfs" ] || exit 1
)
(
	cubemaster() { printf '%s\n' '{"storage_backend":null,"backend":""}'; }
	[ "$(template_backend tpl-1)" = "xfs" ] || exit 1
)
(
	cubemaster() { printf ''; }
	[ "$(template_backend tpl-1)" = "unknown" ] || exit 1
) 2>/dev/null
(
	cubemaster() { printf '%s\n' 'null'; }
	[ "$(template_backend tpl-1)" = "unknown" ] || exit 1
) 2>/dev/null
(
	cubemaster() { printf '%s\n' 'not-json'; }
	[ "$(template_backend tpl-1)" = "unknown" ] || exit 1
) 2>/dev/null
(
	cubemaster() { printf '%s\n' '{"storage_backend":123}'; }
	[ "$(template_backend tpl-1)" = "unknown" ] || exit 1
) 2>/dev/null
(
	cubemaster() { printf '%s\n' '{"storage_backend":"bad|name"}'; }
	[ "$(template_backend tpl-1)" = "unknown" ] || exit 1
) 2>/dev/null
(
	cubemaster() { return 1; }
	[ "$(template_backend tpl-1)" = "unknown" ] || exit 1
) 2>/dev/null
printf 'PASS: template backend reporting\n'

# Cubestor must be selected only through the explicit workload opt-in; default
# 3.2-4.6 runs retain the normal template backend while 4.7-4.9 require it.
# shellcheck disable=SC2030,SC2031,SC2034,SC2317 # Subshell stubs sourced globals/helpers.
(
	set +e +u +o pipefail
	tpl_args="${tmp_root}/create_tpl_args.txt"
	cubemaster() {
		printf '%s\n' "$@" >"$tpl_args"
		printf '{"job":{"template_id":"tpl-123"}}\n'
	}
	CUBE_BENCH_USE_CUBESTOR=0
	tpl_id="$(create_tpl "img:default")"
	[ "$tpl_id" = "tpl-123" ] || exit 1
	if grep -Fxq -- '--backend' "$tpl_args"; then
		printf 'FAIL: create_tpl should not pass --backend by default\n' >&2
		exit 1
	fi
	CUBE_BENCH_USE_CUBESTOR=1
	tpl_id="$(create_tpl "img:cubestor")"
	[ "$tpl_id" = "tpl-123" ] || exit 1
	grep -Fxq -- '--backend' "$tpl_args" || exit 1
	grep -Fxq -- 'cubestor' "$tpl_args" || exit 1
)
printf 'PASS: opt-in Cubestor template backend\n'

# Workload opt-in selects the workload-ready image by default, while callers can
# still override CUBE_TEMPLATE_IMAGE at run time. Empty/unset falls back to the
# mode default, whitespace-only fails fast, and cmd_run wires flags to create_tpl
# and the report without honoring leaked CUBE_BENCH_WORKLOAD_ENABLED env vars.
# shellcheck disable=SC2030,SC2031,SC2034,SC2317 # Subshell stubs sourced globals/helpers.
(
	set +e +u +o pipefail
	unset CUBE_BENCH_WORKLOAD_ENABLED CUBE_TEMPLATE_IMAGE
	[ "$(default_template_image)" = "cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest" ] || exit 1
	[ "$(resolve_template_image)" = "cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest" ] || exit 1

	CUBE_BENCH_WORKLOAD_ENABLED=0
	[ "$(default_template_image)" = "cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest" ] || exit 1
	CUBE_TEMPLATE_IMAGE=""
	[ "$(resolve_template_image)" = "cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest" ] || exit 1
	CUBE_TEMPLATE_IMAGE="custom.example.test/code:v1"
	[ "$(resolve_template_image)" = "custom.example.test/code:v1" ] || exit 1

	CUBE_BENCH_WORKLOAD_ENABLED=1
	unset CUBE_TEMPLATE_IMAGE
	[ "$(default_template_image)" = "cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-workload:latest" ] || exit 1
	[ "$(resolve_template_image)" = "cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-workload:latest" ] || exit 1
	CUBE_TEMPLATE_IMAGE=""
	[ "$(resolve_template_image)" = "cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-workload:latest" ] || exit 1
	CUBE_TEMPLATE_IMAGE="cube-sandbox-int.tencentcloudcr.com/cube-sandbox/sandbox-workload:latest"
	[ "$(resolve_template_image)" = "cube-sandbox-int.tencentcloudcr.com/cube-sandbox/sandbox-workload:latest" ] || exit 1

	CUBE_TEMPLATE_IMAGE="   "
	if resolve_template_image >/dev/null 2>&1; then
		printf 'FAIL: whitespace-only CUBE_TEMPLATE_IMAGE should be rejected\n' >&2
		exit 1
	fi
)
# shellcheck disable=SC2030,SC2031,SC2034,SC2317 # Subshell stubs sourced globals/helpers.
(
	set +e +u +o pipefail
	run_cmd_case() {
		local name="$1" img_state="$2" img_val="$3" leaked_workload="$4" expected_img="$5" expect_cubestor="$6"
		shift 6
		local case_dir="${tmp_root}/cmd-run-${name}"
		mkdir -p "$case_dir"
		local args_file="${case_dir}/cubemaster_args.txt"
		local report_file="${case_dir}/report.md"
		(
			OUTPUT_MD="$report_file"
			CUBE_BENCH_WORKLOAD_ENABLED="$leaked_workload"
			case "$img_state" in
			unset) unset CUBE_TEMPLATE_IMAGE ;;
			set) CUBE_TEMPLATE_IMAGE="$img_val" ;;
			esac
			require_cmds() { return 0; }
			get_node_count() { printf '1\n'; }
			get_total_node_count() { printf '1\n'; }
			check_host_quota() { return 0; }
			env_reset() { return 0; }
			cubemaster() {
				printf '%s\n' "$@" >"$args_file"
				printf '{"job":{"template_id":"tpl-cmd-run"}}\n'
			}
			wait_status_to_ready() { return 0; }
			template_backend() {
				if [ "${CUBE_BENCH_USE_CUBESTOR:-0}" = "1" ]; then
					printf 'cubestor\n'
				else
					printf 'xfs\n'
				fi
			}
			prepare_snapshot_bench() { return 0; }
			print_test_env() { return 0; }
			run_section() { return 0; }
			cmd_run -y "$@" >/dev/null 2>&1
		) || return 1
		grep -Fxq -- "$expected_img" "$args_file" || {
			printf 'FAIL: %s expected image %s in create_tpl args\n' "$name" "$expected_img" >&2
			cat "$args_file" >&2
			return 1
		}
		if [ "$expect_cubestor" = "1" ]; then
			grep -Fxq -- '--backend' "$args_file" || return 1
			grep -Fxq -- 'cubestor' "$args_file" || return 1
		else
			if grep -Fxq -- '--backend' "$args_file"; then
				printf 'FAIL: %s should not pass --backend\n' "$name" >&2
				return 1
			fi
		fi
		assert_report_line "| Test Image | ${expected_img} |" "$report_file" || return 1
	}

	run_cmd_case normal-default unset "" 1 \
		"cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest" 0 4.1 || exit 1
	run_cmd_case normal-override set "custom.example.test/code:v1" 0 \
		"custom.example.test/code:v1" 0 4.1 || exit 1
	run_cmd_case workload-default unset "" 0 \
		"cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-workload:latest" 1 \
		--has-workload --use-cubestor 4.7 || exit 1
	run_cmd_case workload-empty set "" 0 \
		"cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-workload:latest" 1 \
		--has-workload --use-cubestor 4.7 || exit 1
	run_cmd_case workload-override set "cube-sandbox-int.tencentcloudcr.com/cube-sandbox/sandbox-workload:latest" 0 \
		"cube-sandbox-int.tencentcloudcr.com/cube-sandbox/sandbox-workload:latest" 1 \
		--has-workload --use-cubestor 4.7 || exit 1

	# Whitespace-only CUBE_TEMPLATE_IMAGE must fail fast before any cluster reset.
	reset_marker="${tmp_root}/cmd-run-ws-reset"
	if (
		CUBE_TEMPLATE_IMAGE="   "
		require_cmds() { return 0; }
		get_node_count() { printf '1\n'; }
		env_reset() { : >"$reset_marker"; return 0; }
		cmd_run -y 4.1 >/dev/null 2>&1
	); then
		printf 'FAIL: cmd_run should reject whitespace-only CUBE_TEMPLATE_IMAGE\n' >&2
		exit 1
	fi
	if [ -e "$reset_marker" ]; then
		printf 'FAIL: cmd_run ran env_reset before rejecting whitespace-only CUBE_TEMPLATE_IMAGE\n' >&2
		exit 1
	fi
)
printf 'PASS: workload template image default and override precedence\n'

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

# ---- Section 4.7 stateful concurrent save integration checks ----

for wsec in 4.7 4.8 4.9; do
	err_msg="$(parse_sections "$wsec" 2>&1)" && {
		printf 'FAIL: workload section %s should be disabled by default\n' "$wsec" >&2
		exit 1
	}
	case "$err_msg" in
	*"requires both --has-workload and --use-cubestor"*) ;;
	*)
		printf 'FAIL: unexpected error for disabled workload section %s: %s\n' "$wsec" "$err_msg" >&2
		exit 1
		;;
	esac
done
case " $(parse_sections 4) " in
*" 4.7 "* | *" 4.8 "* | *" 4.9 "*)
	printf 'FAIL: chapter 4 should omit workload sections by default\n' >&2
	exit 1
	;;
esac
# Mismatched --has-workload / --use-cubestor flags must exit non-zero before running.
if bash "${SCRIPT_DIR}/cubebench.sh" run --has-workload 4.7 >/dev/null 2>&1; then
	printf 'FAIL: --has-workload without --use-cubestor must fail\n' >&2
	exit 1
fi
if bash "${SCRIPT_DIR}/cubebench.sh" run --use-cubestor 4.7 >/dev/null 2>&1; then
	printf 'FAIL: --use-cubestor without --has-workload must fail\n' >&2
	exit 1
fi
# performance_reset must fail immediately if a sandbox appears during the quiet wait.
# shellcheck disable=SC2030,SC2031,SC2034,SC2317 # Subshell stubs sourced globals/helpers.
(
	set +e +u +o pipefail
	env_reset() { return 0; }
	get_sandbox_count() { printf '1\n'; }
	wait_sandboxes_gone() {
		printf 'FAIL: performance_reset must not wait_sandboxes_gone on post-quiet contamination\n' >&2
		return 0
	}
	CUBE_BENCH_QUIET_SECONDS=0.01
	CUBE_BENCH_QUIET_TIMEOUT=1
	CUBE_BENCH_QUIET_POLL_INTERVAL=0.01
	SECTION_FAIL_REASON=""
	if performance_reset "" >/dev/null 2>&1; then
		printf 'FAIL: performance_reset should fail when SANDBOX_COUNT != 0 after quiet window\n' >&2
		exit 1
	fi
	case "$SECTION_FAIL_REASON" in
	*"cluster changed while establishing the performance-idle window"*) ;;
	*)
		printf 'FAIL: unexpected SECTION_FAIL_REASON: %s\n' "$SECTION_FAIL_REASON" >&2
		exit 1
		;;
	esac
	get_sandbox_count() { printf '0\n'; }
	if ! performance_reset "" >/dev/null 2>&1; then
		printf 'FAIL: performance_reset should succeed when cluster stays empty\n' >&2
		exit 1
	fi
)
printf 'PASS: workload opt-in gating and performance_reset post-check\n'
CUBE_BENCH_WORKLOAD_ENABLED=1
if [ "$(parse_sections 4.7)" != "4.7" ]; then
	printf 'FAIL: parse_sections 4.7\n' >&2
	exit 1
fi
case " $(parse_sections 4) " in
*" 4.7 "*) ;;
*)
	printf 'FAIL: parse_sections 4 did not include 4.7\n' >&2
	exit 1
	;;
esac
printf 'PASS: section 4.7 registration\n'

# Precondition checks must fail fast before creating venv or resetting cluster.
# shellcheck disable=SC2030,SC2031,SC2034,SC2317 # Subshell stubs sourced globals/helpers.
(
	set +e +u +o pipefail
	prep_called=0
	reset_called=0
	prepare_snapshot_bench() { prep_called=1; return 0; }
	env_reset() { reset_called=1; return 0; }
	unset CUBE_BENCH_STATEFUL_NODE_IP
	SECTION_FAIL_REASON=""
	if section_4_7; then
		printf 'FAIL: section_4_7 should fail without CUBE_BENCH_STATEFUL_NODE_IP\n' >&2
		exit 1
	fi
	if [ "$prep_called" -ne 0 ] || [ "$reset_called" -ne 0 ]; then
		printf 'FAIL: section_4_7 called prepare/reset before checking CUBE_BENCH_STATEFUL_NODE_IP\n' >&2
		exit 1
	fi
	case "$SECTION_FAIL_REASON" in
	*CUBE_BENCH_STATEFUL_NODE_IP*) ;;
	*)
		printf 'FAIL: unexpected SECTION_FAIL_REASON: %s\n' "$SECTION_FAIL_REASON" >&2
		exit 1
		;;
	esac
)
printf 'PASS: section 4.7 fails fast without node IP\n'

# Partial batch failure must emit table + Partial note and return 0 (not skipped),
# invoke venv python (not host PYTHON_BIN), keep dotted parent dir intact for JSON,
# and omit --metrics-url when CUBE_BENCH_CUBESTOR_METRICS_URL is unset.
# shellcheck disable=SC2030,SC2031,SC2034,SC2317 # Subshell stubs sourced globals/helpers.
(
	set +e +u +o pipefail
	s47_dir="${tmp_root}/v1.0.dir"
	mkdir -p "$s47_dir"
	OUTPUT_MD="${s47_dir}/report"
	: >"$OUTPUT_MD"
	DATA_TXT="${s47_dir}/data.txt"
	TO_MD="${s47_dir}/to_md.py"
	write_to_md_py "$TO_MD"
	CUBE_TEMPLATE_ID="tpl-test"
	CUBE_BENCH_STATEFUL_NODE_IP="10.0.0.2"
	unset CUBE_BENCH_CUBESTOR_METRICS_URL CUBE_BENCH_LOCAL_CAPTURE_TIMING_DIR
	PYTHON_BIN="/usr/bin/python3"
	args_log="${s47_dir}/python_args.txt"

	prepare_snapshot_bench() { return 0; }
	env_reset() { return 0; }
	performance_reset() { env_reset; }
	require_cmds() { return 0; }
	docker() { return 0; }
	python() {
		printf '%s\n' "$@" >"$args_log"
		printf '1 Snapshot 1 0 0 10.0ms 10.0ms 20.0ms 20.0ms 10.0ms 10.0ms 20.0ms 100.0/s 50.0/s 128 -\n'
		printf '2 Snapshot 1 1 0 10.0ms 10.0ms 20.0ms 20.0ms 10.0ms - - - - - -\n'
		return 1
	}

	if ! section_4_7 >/dev/null 2>&1; then
		printf 'FAIL: section_4_7 partial batch must return 0 so report is not marked skipped\n' >&2
		exit 1
	fi
	if grep -Fxq -- '--metrics-url' "$args_log"; then
		printf 'FAIL: section_4_7 should omit --metrics-url when CUBE_BENCH_CUBESTOR_METRICS_URL is unset\n' >&2
		exit 1
	fi
	if grep -Fxq -- '--local-capture-timing-dir' "$args_log"; then
		printf 'FAIL: section_4_7 should omit --local-capture-timing-dir when CUBE_BENCH_LOCAL_CAPTURE_TIMING_DIR is unset\n' >&2
		exit 1
	fi
	assert_report_line "${s47_dir}/report-stateful-save.json" "$args_log" || exit 1
	assert_report_line '| 1 | Snapshot | 1 | 0 | 0 | 10.0ms | 10.0ms | 20.0ms | 20.0ms | 10.0ms | 10.0ms | 20.0ms | 100.0/s | 50.0/s | 128 | - |' "$OUTPUT_MD" || exit 1
	assert_report_line '> Partial: at least one batch failed or timed out. Incomplete batches report success/failure/timeout counts but intentionally leave whole-batch timings and throughput blank.' "$OUTPUT_MD" || exit 1
)
printf 'PASS: section 4.7 partial report and dotted output path\n'

# Explicit empty CUBE_BENCH_CUBESTOR_METRICS_URL must be forwarded as --metrics-url "".
# Crash before any parsable row must return 1 with SECTION_FAIL_REASON set.
# shellcheck disable=SC2030,SC2031,SC2034,SC2317 # Subshell stubs sourced globals/helpers.
(
	set +e +u +o pipefail
	s47_dir="${tmp_root}/s47-crash"
	mkdir -p "$s47_dir"
	OUTPUT_MD="${s47_dir}/report.md"
	: >"$OUTPUT_MD"
	DATA_TXT="${s47_dir}/data.txt"
	TO_MD="${s47_dir}/to_md.py"
	write_to_md_py "$TO_MD"
	CUBE_TEMPLATE_ID="tpl-test"
	CUBE_BENCH_STATEFUL_NODE_IP="10.0.0.2"
	CUBE_BENCH_CUBESTOR_METRICS_URL=""
	CUBE_BENCH_LOCAL_CAPTURE_TIMING_DIR="/run/cube-local-capture-timings"
	args_log="${s47_dir}/python_args.txt"

	prepare_snapshot_bench() { return 0; }
	env_reset() { return 0; }
	performance_reset() { env_reset; }
	require_cmds() { return 0; }
	docker() { return 0; }
	python() {
		printf '%s\n' "$@" >"$args_log"
		return 2
	}

	SECTION_FAIL_REASON=""
	if section_4_7 >/dev/null 2>&1; then
		printf 'FAIL: section_4_7 crash with zero rows should return non-zero\n' >&2
		exit 1
	fi
	if ! grep -Fxq -- '--metrics-url' "$args_log"; then
		printf 'FAIL: section_4_7 did not forward explicit empty --metrics-url\n' >&2
		exit 1
	fi
	assert_report_line '--local-capture-timing-dir' "$args_log" || exit 1
	assert_report_line '/run/cube-local-capture-timings' "$args_log" || exit 1
	if [ -z "$SECTION_FAIL_REASON" ]; then
		printf 'FAIL: section_4_7 crash with zero rows did not set SECTION_FAIL_REASON\n' >&2
		exit 1
	fi
)
printf 'PASS: section 4.7 explicit empty metrics URL and crash handling\n'

# ---- Sections 4.8 & 4.9 cross-node resume read integration checks ----

for sec in 4.8 4.9; do
	if [ "$(parse_sections "$sec")" != "$sec" ]; then
		printf 'FAIL: parse_sections %s\n' "$sec" >&2
		exit 1
	fi
	case " $(parse_sections 4) " in
	*" $sec "*) ;;
	*)
		printf 'FAIL: parse_sections 4 did not include %s\n' "$sec" >&2
		exit 1
		;;
	esac
done
printf 'PASS: sections 4.8 and 4.9 registration\n'

# Precondition checks must fail fast BEFORE preparing venv or resetting cluster.
# shellcheck disable=SC2030,SC2031,SC2034,SC2317 # Subshell stubs sourced globals/helpers.
(
	set +e +u +o pipefail
	prep_called=0
	reset_called=0
	prepare_snapshot_bench() { prep_called=1; return 0; }
	env_reset() { reset_called=1; return 0; }
	require_cmds() { return 0; }
	unset CUBE_BENCH_SOURCE_NODE CUBE_BENCH_TARGET_NODE CUBE_NODES
	unset CUBE_BENCH_TARGET_METRICS_URL CUBE_BENCH_STORAGE_URL CUBE_BENCH_TARGET_SSH
	unset CUBE_BENCH_ALLOW_NODE_ISOLATION CUBE_BENCH_ALLOW_SAME_NODE

	SECTION_FAIL_REASON=""
	if section_4_8; then
		printf 'FAIL: section_4_8 should fail without required env vars\n' >&2
		exit 1
	fi
	if section_4_9; then
		printf 'FAIL: section_4_9 should fail without required env vars\n' >&2
		exit 1
	fi
	if [ "$prep_called" -ne 0 ] || [ "$reset_called" -ne 0 ]; then
		printf 'FAIL: section 4.8/4.9 called prepare/reset before validating preconditions\n' >&2
		exit 1
	fi

	# Same source and target (including aliases resolving to the same IP) must
	# fail fast before prepare/reset unless CUBE_BENCH_ALLOW_SAME_NODE=1.
	CUBE_BENCH_SOURCE_NODE="c1"
	CUBE_BENCH_TARGET_NODE="local-alias"
	CUBE_NODES="c1=10.0.0.1,local-alias=10.0.0.1,c2=10.0.0.2"
	CUBE_BENCH_TARGET_METRICS_URL="http://10.0.0.1:19092/metrics"
	CUBE_BENCH_STORAGE_URL="https://storage.example.test/obj"
	CUBE_BENCH_TARGET_SSH="root@10.0.0.1"
	CUBE_BENCH_ALLOW_NODE_ISOLATION="1"
	SECTION_FAIL_REASON=""
	if section_4_8; then
		printf 'FAIL: section_4_8 should fail when source and target resolve to the same IP\n' >&2
		exit 1
	fi
	if [ "$prep_called" -ne 0 ] || [ "$reset_called" -ne 0 ]; then
		printf 'FAIL: section_4_8 called prepare/reset when source == target\n' >&2
		exit 1
	fi

	# CUBE_BENCH_ALLOW_SAME_NODE=1 with different nodes must also fail fast.
	CUBE_BENCH_ALLOW_SAME_NODE="1"
	CUBE_BENCH_TARGET_NODE="c2"
	SECTION_FAIL_REASON=""
	if section_4_8; then
		printf 'FAIL: section_4_8 should fail when ALLOW_SAME_NODE=1 with different nodes\n' >&2
		exit 1
	fi
	if [ "$prep_called" -ne 0 ] || [ "$reset_called" -ne 0 ]; then
		printf 'FAIL: section_4_8 called prepare/reset when ALLOW_SAME_NODE=1 mismatched nodes\n' >&2
		exit 1
	fi

	# Unknown source/target absent from CUBE_NODES must fail fast.
	CUBE_BENCH_ALLOW_SAME_NODE="0"
	CUBE_BENCH_TARGET_NODE="unlisted-node"
	SECTION_FAIL_REASON=""
	if section_4_8; then
		printf 'FAIL: section_4_8 should reject node absent from CUBE_NODES\n' >&2
		exit 1
	fi
	case "$SECTION_FAIL_REASON" in
	*"resolve through CUBE_NODES"*) ;;
	*)
		printf 'FAIL: unexpected SECTION_FAIL_REASON for unlisted node: %s\n' "$SECTION_FAIL_REASON" >&2
		exit 1
		;;
	esac

	# Explicit same-node mode (including aliases) passes validation and proceeds.
	CUBE_BENCH_ALLOW_SAME_NODE="1"
	CUBE_BENCH_TARGET_NODE="local-alias"
	prepare_snapshot_bench() { prep_called=$((prep_called + 1)); return 1; }
	SECTION_FAIL_REASON=""
	section_4_8 >/dev/null 2>&1
	if [ "$prep_called" -ne 1 ]; then
		printf 'FAIL: section_4_8 did not accept explicit same-node mode\n' >&2
		exit 1
	fi
)
printf 'PASS: sections 4.8 and 4.9 same-node precondition handling\n'

# Section 4.8 cross-node partial failure must invoke venv python without
# --allow-same-node, store details JSON alongside OUTPUT_MD, emit table +
# Partial note + cross-resume JSON note (no same-node placement note), and return 0.
# shellcheck disable=SC2030,SC2031,SC2034,SC2317 # Subshell stubs sourced globals/helpers.
(
	set +e +u +o pipefail
	s48_dir="${tmp_root}/v2.0.dir"
	mkdir -p "$s48_dir"
	OUTPUT_MD="${s48_dir}/report"
	: >"$OUTPUT_MD"
	DATA_TXT="${s48_dir}/data.txt"
	TO_MD="${s48_dir}/to_md.py"
	write_to_md_py "$TO_MD"
	CUBE_TEMPLATE_ID="tpl-48"
	CUBE_BENCH_SOURCE_NODE="c1"
	CUBE_BENCH_TARGET_NODE="c2"
	CUBE_NODES="c1=10.0.0.1,c2=10.0.0.2"
	CUBE_BENCH_TARGET_METRICS_URL="http://10.0.0.2:19092/metrics"
	CUBE_BENCH_STORAGE_URL="https://storage.example.test/obj"
	CUBE_BENCH_TARGET_SSH="root@10.0.0.2"
	CUBE_BENCH_ALLOW_NODE_ISOLATION="1"
	unset CUBE_BENCH_ALLOW_SAME_NODE
	PYTHON_BIN="/usr/bin/python3"
	args_log="${s48_dir}/python_args.txt"
	: >"$args_log"

	prepare_snapshot_bench() { return 0; }
	env_reset() { return 0; }
	performance_reset() { env_reset; }
	require_cmds() { return 0; }
	python() {
		printf '%s\n' "$@" >>"$args_log"
		local mode="" res="" conc=""
		while [ $# -gt 0 ]; do
			case "$1" in
			--mode) mode="$2"; shift ;;
			--resource) res="$2"; shift ;;
			--concurrency) conc="$2"; shift ;;
			esac
			shift
		done
		if [ "$res" = "memory" ] && [ "$conc" = "8" ]; then
			return 1
		fi
		printf '%s %s %s 25 512 128 100.000 10.000 20.000 100.000 134217728 200.000 1.500\n' "$conc" "$mode" "$res"
		return 0
	}

	if ! section_4_8 >/dev/null 2>&1; then
		printf 'FAIL: section_4_8 partial tier failure should return 0\n' >&2
		exit 1
	fi
	assert_report_line "${s48_dir}/report-cross-resume-multi-disk-c1.json" "$args_log" || exit 1
	if grep -Fxq -- '--allow-same-node' "$args_log"; then
		printf 'FAIL: cross-node section_4_8 should not pass --allow-same-node\n' >&2
		exit 1
	fi
	if grep -Fq -- 'Placement: same-node baseline' "$OUTPUT_MD"; then
		printf 'FAIL: cross-node section_4_8 should not emit same-node placement note\n' >&2
		exit 1
	fi
	assert_report_line '| 1 | multi | disk | 25 | 512 | 128 | 100.000 | 10.000 | 20.000 | 100.000 | 134217728 | 200.000 | 1.500 |' "$OUTPUT_MD" || exit 1
	assert_report_line '> Partial: 1 of 8 tier(s) failed; the rows above are incomplete, see the terminal output.' "$OUTPUT_MD" || exit 1
	if grep -Eq -- '-multi-(disk|memory)-c16\.json' "$args_log"; then
		printf 'FAIL: section 4.8 must not run concurrency 16\n' >&2
		exit 1
	fi
	assert_report_line "${s48_dir}/report-cross-resume-multi-memory-c8.json" "$args_log" || exit 1
	# Verify all 8 tiers use strictly disjoint per-sandbox seed ranges (seed .. seed + concurrency - 1).
	"${PYTHON_BIN}" - "$args_log" <<'PYEOF' || exit 1
import sys
lines = [line.strip() for line in open(sys.argv[1], encoding="utf-8") if line.strip()]
used = set()
tiers = 0
i = 0
while i < len(lines):
    if lines[i].endswith("bench_cross_node_resume.py"):
        conc = seed = None
        j = i + 1
        while j < len(lines) and not lines[j].endswith("bench_cross_node_resume.py"):
            if lines[j] == "--concurrency":
                conc = int(lines[j + 1])
            elif lines[j] == "--seed":
                seed = int(lines[j + 1])
            j += 1
        assert conc is not None and seed is not None, (conc, seed)
        tier_seeds = set(range(seed, seed + conc))
        overlap = used & tier_seeds
        assert not overlap, f"overlapping seeds across 4.8 tiers: {overlap}"
        used |= tier_seeds
        tiers += 1
        i = j
    else:
        i += 1
assert tiers == 8, f"expected 8 tiers, got {tiers}"
PYEOF
	assert_report_line "> Per-tier monotonic timestamps, scrape overheads, storage/TCP-connect probes, and checksums are stored in \`${s48_dir}/report-cross-resume-multi-*.json\`. The backend-byte value is a target-node-wide Cubestor counter delta and requires an otherwise idle target node." "$OUTPUT_MD" || exit 1
)
printf 'PASS: section 4.8 cross-node partial report and persistent JSON path\n'

# Section 4.8 explicit same-node mode passes --allow-same-node, uses the
# -same-resume-multi- details prefix, and labels the report as a same-node baseline.
# shellcheck disable=SC2030,SC2031,SC2034,SC2317 # Subshell stubs sourced globals/helpers.
(
	set +e +u +o pipefail
	s48_same_dir="${tmp_root}/v2.0.same"
	mkdir -p "$s48_same_dir"
	OUTPUT_MD="${s48_same_dir}/report"
	: >"$OUTPUT_MD"
	DATA_TXT="${s48_same_dir}/data.txt"
	TO_MD="${s48_same_dir}/to_md.py"
	write_to_md_py "$TO_MD"
	CUBE_TEMPLATE_ID="tpl-48"
	CUBE_BENCH_SOURCE_NODE="c1"
	CUBE_BENCH_TARGET_NODE="c1"
	CUBE_NODES="c1=10.0.0.1,c2=10.0.0.2"
	CUBE_BENCH_TARGET_METRICS_URL="http://10.0.0.1:19092/metrics"
	CUBE_BENCH_STORAGE_URL="https://storage.example.test/obj"
	CUBE_BENCH_TARGET_SSH="root@10.0.0.1"
	CUBE_BENCH_ALLOW_NODE_ISOLATION="1"
	CUBE_BENCH_ALLOW_SAME_NODE="1"
	PYTHON_BIN="/usr/bin/python3"
	args_log="${s48_same_dir}/python_args.txt"
	: >"$args_log"

	prepare_snapshot_bench() { return 0; }
	env_reset() { return 0; }
	performance_reset() { env_reset; }
	require_cmds() { return 0; }
	python() {
		printf '%s\n' "$@" >>"$args_log"
		local mode="" res="" conc=""
		while [ $# -gt 0 ]; do
			case "$1" in
			--mode) mode="$2"; shift ;;
			--resource) res="$2"; shift ;;
			--concurrency) conc="$2"; shift ;;
			esac
			shift
		done
		printf '%s %s %s 25 512 128 100.000 10.000 20.000 100.000 134217728 200.000 1.500\n' "$conc" "$mode" "$res"
		return 0
	}

	if ! section_4_8 >/dev/null 2>&1; then
		printf 'FAIL: section_4_8 same-node baseline should return 0\n' >&2
		exit 1
	fi
	assert_report_line "${s48_same_dir}/report-same-resume-multi-disk-c1.json" "$args_log" || exit 1
	assert_report_line '--allow-same-node' "$args_log" || exit 1
	assert_report_line '> Placement: same-node baseline. The preparation, pause, remote-ready wait, target-only scheduling, resume, and verified first-read workflow is identical to cross-node mode, but these results do not measure migration between hosts and may benefit from node-local caches.' "$OUTPUT_MD" || exit 1
	assert_report_line "> Per-tier monotonic timestamps, scrape overheads, storage/TCP-connect probes, and checksums are stored in \`${s48_same_dir}/report-same-resume-multi-*.json\`. The backend-byte value is a target-node-wide Cubestor counter delta and requires an otherwise idle target node." "$OUTPUT_MD" || exit 1
)
printf 'PASS: section 4.8 same-node baseline report and JSON path\n'

# Section 4.9 all-tier failure must return non-zero with SECTION_FAIL_REASON set.
# shellcheck disable=SC2030,SC2031,SC2034,SC2317 # Subshell stubs sourced globals/helpers.
(
	set +e +u +o pipefail
	s49_dir="${tmp_root}/s49-fail"
	mkdir -p "$s49_dir"
	OUTPUT_MD="${s49_dir}/report.md"
	: >"$OUTPUT_MD"
	DATA_TXT="${s49_dir}/data.txt"
	TO_MD="${s49_dir}/to_md.py"
	write_to_md_py "$TO_MD"
	CUBE_TEMPLATE_ID="tpl-49"
	CUBE_BENCH_SOURCE_NODE="c1"
	CUBE_BENCH_TARGET_NODE="c1"
	CUBE_NODES="c1=10.0.0.1,c2=10.0.0.2"
	CUBE_BENCH_TARGET_METRICS_URL="http://10.0.0.1:19092/metrics"
	CUBE_BENCH_STORAGE_URL="https://storage.example.test/obj"
	CUBE_BENCH_TARGET_SSH="root@10.0.0.1"
	CUBE_BENCH_ALLOW_NODE_ISOLATION="1"
	CUBE_BENCH_ALLOW_SAME_NODE="1"
	args_log="${s49_dir}/python_args.txt"
	: >"$args_log"

	prepare_snapshot_bench() { return 0; }
	env_reset() { return 0; }
	performance_reset() { env_reset; }
	require_cmds() { return 0; }
	python() { printf '%s\n' "$@" >>"$args_log"; return 1; }

	SECTION_FAIL_REASON=""
	if section_4_9 >/dev/null 2>&1; then
		printf 'FAIL: section_4_9 all-tier failure should return non-zero\n' >&2
		exit 1
	fi
	if [ -z "$SECTION_FAIL_REASON" ]; then
		printf 'FAIL: section_4_9 all-tier failure did not set SECTION_FAIL_REASON\n' >&2
		exit 1
	fi
	assert_report_line "${s49_dir}/report-same-resume-range-disk-p5.json" "$args_log" || exit 1
	assert_report_line '--allow-same-node' "$args_log" || exit 1
)
printf 'PASS: section 4.9 all-tier failure handling\n'

# The density hard cap must constrain the final request batch before launch.
# shellcheck disable=SC2030,SC2031,SC2034,SC2317 # Subshell stubs sourced globals/helpers.
(
	set +e +u +o pipefail
	OUTPUT_MD="${tmp_root}/density-cap.md"
	: >"$OUTPUT_MD"
	CUBE_BENCH_MVM_MAX=150
	CUBE_BENCH_LOG="${tmp_root}/density-cap.log"
	requests=()
	count_file="${tmp_root}/density-count-index"
	printf '0\n' >"$count_file"
	get_used_mem() { printf '1100\n'; }
	get_sandbox_count() {
		local index
		index="$(<"$count_file")"
		case "$index" in
		0) printf '100\n' ;;
		*) printf '150\n' ;;
		esac
		printf '%s\n' "$((index + 1))" >"$count_file"
	}
	run_cube_bench() {
		while [ $# -gt 0 ]; do
			if [ "$1" = "-n" ]; then requests+=("$2"); return 0; fi
			shift
		done
		return 1
	}
	sleep() { :; }
	if ! run_mvm_bench >/dev/null 2>&1; then
		printf 'FAIL: density cap benchmark returned non-zero\n' >&2
		exit 1
	fi
	if [ "${requests[*]}" != "100 50" ]; then
		printf 'FAIL: density cap requests=%q, want 100 50\n' "${requests[*]}" >&2
		exit 1
	fi
	assert_report_line '> stopped early: hit the 150-sandbox cap (CUBE_BENCH_MVM_MAX) before growth stalled, so the last row is a floor, not the true density limit.' "$OUTPUT_MD" || exit 1
)
printf 'PASS: density hard cap constrains final batch\n'

# Invalid CUBE_BENCH_MVM_MAX values must fail fast before launching any batch.
# shellcheck disable=SC2030,SC2031,SC2034,SC2317 # Subshell stubs sourced globals/helpers.
(
	set +e +u +o pipefail
	for bad_max in 0 -5 abc; do
		OUTPUT_MD="${tmp_root}/density-bad-${bad_max}.md"
		: >"$OUTPUT_MD"
		CUBE_BENCH_MVM_MAX="$bad_max"
		SECTION_FAIL_REASON=""
		called=0
		run_cube_bench() { called=1; return 0; }
		if run_mvm_bench >/dev/null 2>&1; then
			printf 'FAIL: invalid CUBE_BENCH_MVM_MAX=%s should fail\n' "$bad_max" >&2
			exit 1
		fi
		if [ "$called" -ne 0 ] || [ -z "$SECTION_FAIL_REASON" ]; then
			printf 'FAIL: invalid CUBE_BENCH_MVM_MAX=%s did not fail fast\n' "$bad_max" >&2
			exit 1
		fi
	done
)
printf 'PASS: invalid CUBE_BENCH_MVM_MAX rejected\n'

# Density stall classification: two zero-growth batches confirm a limit; low-growth,
# mixed low+zero growth, shrinking counts, and small remainder caps are labeled accurately.
# shellcheck disable=SC2030,SC2031,SC2034,SC2317 # Subshell stubs sourced globals/helpers.
(
	set +e +u +o pipefail
	run_density_case() {
		local name="$1" max_val="$2"
		shift 2
		local -a counts=("$@")
		OUTPUT_MD="${tmp_root}/density-${name}.md"
		: >"$OUTPUT_MD"
		CUBE_BENCH_MVM_MAX="$max_val"
		CUBE_BENCH_LOG="${tmp_root}/density-${name}.log"
		local count_file="${tmp_root}/density-${name}-idx"
		printf '0\n' >"$count_file"
		get_used_mem() { printf '1100\n'; }
		get_sandbox_count() {
			local idx
			idx="$(<"$count_file")"
			printf '%s\n' "${counts[$idx]}"
			printf '%s\n' "$((idx + 1))" >"$count_file"
		}
		run_cube_bench() { return 0; }
		sleep() { :; }
		run_mvm_bench >/dev/null 2>&1
	}

	run_density_case zero 2000 100 100 100 || exit 1
	if grep -Fq '> stopped early' "${tmp_root}/density-zero.md"; then
		printf 'FAIL: confirmed zero-growth limit should not emit stopped early note\n' >&2
		exit 1
	fi

	run_density_case trickle 2000 100 102 103 || exit 1
	assert_report_line '> stopped early after 2 low-growth batches; the final batch still added 1 sandbox(es), so the last row is a floor, not a confirmed density limit.' "${tmp_root}/density-trickle.md" || exit 1

	run_density_case mixed 2000 100 103 103 || exit 1
	assert_report_line '> stopped early after 2 low-growth batches without 2 consecutive zero-growth batches, so the last row is a floor, not a confirmed density limit.' "${tmp_root}/density-mixed.md" || exit 1

	run_density_case shrink 2000 100 100 98 || exit 1
	assert_report_line '> stopped early after 2 stalled batches because live sandbox count shrank (-2), so the last row is not a confirmed density limit.' "${tmp_root}/density-shrink.md" || exit 1

	run_density_case smallcap 105 100 105 || exit 1
	assert_report_line '> stopped early: hit the 105-sandbox cap (CUBE_BENCH_MVM_MAX) before growth stalled, so the last row is a floor, not the true density limit.' "${tmp_root}/density-smallcap.md" || exit 1
)
printf 'PASS: density stall classification and small cap handling\n'

# shellcheck disable=SC2031 # PYTHON_BIN was only overridden inside a test subshell.
"${PYTHON_BIN:-python3}" -m unittest \
	"${SCRIPT_DIR}/test_cubebench_quiesce_bench.py" \
	"${SCRIPT_DIR}/test_stateful_save_bench.py" \
	"${SCRIPT_DIR}/test_cross_node_resume_bench.py" \
	"${SCRIPT_DIR}/../../examples/snapshot-rollback-clone/test_bench_concurrency.py"
