#!/bin/sh
set -eu

REPO_ROOT="$(CDPATH= cd -- "$(dirname "$0")/../../../.." && pwd)"
SCRIPT="$REPO_ROOT/deploy/kubernetes/images/scripts/pvm-host-bootstrap.sh"
TEST_UDEV_HELPER="$(dirname "$SCRIPT")/cubestor-nvme-udev.sh"
export TEST_UDEV_HELPER
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

mkdir -p "$TMP_DIR/bin" "$TMP_DIR/host/boot" "$TMP_DIR/host/usr/sbin" \
  "$TMP_DIR/host/tmp" "$TMP_DIR/artifacts" "$TMP_DIR/state"
: > "$TMP_DIR/host/boot/vmlinuz-6.6.117-45.20.cubesandbox.oc9.x86_64"
: > "$TMP_DIR/host/boot/vmlinuz-6.6.117-opencloudos9.cubesandbox.pvm.host-gold"
: > "$TMP_DIR/host/usr/sbin/grubby"
chmod +x "$TMP_DIR/host/usr/sbin/grubby"

OC9_RELEASE='6.6.117-45.20.cubesandbox.oc9.x86_64'
LEGACY_RELEASE='6.6.117-opencloudos9.cubesandbox.pvm.host-gold'
STOCK_RELEASE='6.6.119-49.oc9.x86_64'

cat > "$TMP_DIR/bin/uname" <<EOF
#!/bin/sh
printf '%s\n' "\${TEST_UNAME:-$STOCK_RELEASE}"
EOF
cat > "$TMP_DIR/bin/kubectl" <<'EOF'
#!/bin/sh
printf 'kubectl %s\n' "$*" >> "$KUBECTL_LOG"
case "$*" in
  *"get lease"*jsonpath*) printf '%s' "$NODE_NAME" ;;
  *"get lease"*) exit 0 ;;
  *"patch lease"*) exit 0 ;;
  *"get node"*)
    if [ -f "$TAINT_STATE_FILE" ]; then
      cat "$TAINT_STATE_FILE"
    fi
    ;;
  *"taint node "*"-")
    : > "$TAINT_STATE_FILE"
    ;;
  *"taint node "*)
    printf 'NoSchedule=true ' > "$TAINT_STATE_FILE"
    ;;
  *"get pods"*)
    if [ "${TEST_KUBECTL_PODS_FAIL:-0}" = 1 ]; then
      echo "simulated kubectl get pods error" >&2
      exit 1
    fi
    if [ -n "${TEST_EXTRA_PODS:-}" ] && [ ! -f "${TAINT_STATE_FILE}.gone" ]; then
      printf '%b' "$TEST_EXTRA_PODS"
    fi
    if [ -n "${TEST_CUBE_NODE_POD:-}" ] && [ ! -f "${TAINT_STATE_FILE}.gone" ]; then
      printf '%s\tcube-node\n' "$TEST_CUBE_NODE_POD"
    fi
    ;;
  *"delete pod"*)
    : > "${TAINT_STATE_FILE}.gone"
    ;;
esac
EOF
cat > "$TMP_DIR/bin/dpkg-deb" <<'EOF'
#!/bin/sh
printf 'linux-image-%s\n' "${TEST_DEB_RELEASE:-unset}"
EOF
cat > "$TMP_DIR/bin/curl" <<'EOF'
#!/bin/sh
printf 'curl %s\n' "$*" >> "$CURL_LOG"
out=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    *) shift ;;
  esac
done
[ -n "$out" ] || exit 1
if [ "${CURL_FAIL:-0}" = 1 ]; then
  exit 1
fi
printf 'pkg\n' > "$out"
EOF
cat > "$TMP_DIR/bin/nsenter" <<'EOF'
#!/bin/sh
set -eu
while [ "$1" != "chroot" ]; do shift; done
shift
host_root="$1"
shift
if [ "${1:-}" = /bin/sh ] && [ "${2:-}" = -s ]; then
  cmp -s "$TEST_UDEV_HELPER" -
  echo cubestor-nvme-udev >> "$TEST_LOG"
  exit 0
fi
if [ "${1:-}" = /bin/sh ] && [ "${2:-}" = -c ]; then
  cmd="$3"
  case "$cmd" in
    "command -v dnf"*)
      if [ "${TEST_HAS_DNF:-0}" = 1 ]; then
        exit 0
      fi
      exit 1
      ;;
    "command -v rpm"*) exit 0 ;;
    *"rpm -ivh"*) printf '%s\n' "$cmd" >> "$TEST_LOG" ;;
    *"rpm -Uvh"*) printf '%s\n' "$cmd" >> "$TEST_LOG" ;;
    *"dnf install"*) printf '%s\n' "$cmd" >> "$TEST_LOG" ;;
    *"dpkg -i"*) printf '%s\n' "$cmd" >> "$TEST_LOG" ;;
    *"systemctl reboot"*|*"reboot"*) ;;
    *"grubby --set-default"*)
      printf '%s\n' "$cmd" >> "$TEST_LOG"
      case "$cmd" in
        *"PVM_TARGET_RELEASE='${TEST_EXPECT_RELEASE}'"*) ;;
        *) exit 1 ;;
      esac
      ;;
    *) printf 'unexpected host shell command: %s\n' "$cmd" >&2; exit 1 ;;
  esac
  exit 0
fi
if [ "${1:-}" = rpm ] && [ "${2:-}" = -qp ]; then
  if [ "${RPM_QUERY_FAIL:-0}" = 1 ]; then
    exit 1
  fi
  printf '%s\n' "${TEST_RPM_RELEASE}"
  exit 0
fi
if [ "${1:-}" = dpkg-deb ]; then
  printf 'linux-image-%s\n' "${TEST_DEB_RELEASE}"
  exit 0
fi
printf 'unexpected host argv: %s\n' "$*" >&2
exit 1
EOF
chmod +x "$TMP_DIR/bin/"*

write_rpms() {
  printf 'rpm\n' > "$TMP_DIR/artifacts/kernel-pvm-host.rpm"
  printf 'meta\n' > "$TMP_DIR/artifacts/kernel-pvm-host-meta.rpm"
  printf 'modules\n' > "$TMP_DIR/artifacts/kernel-pvm-host-modules.rpm"
  if [ "${TEST_SKIP_DEV_RPMS:-0}" != "1" ] && [ "${TEST_SKIP_DEVEL_RPM:-0}" != "1" ]; then
    printf 'devel\n' > "$TMP_DIR/artifacts/kernel-pvm-host-devel.rpm"
  fi
  if [ "${TEST_SKIP_DEV_RPMS:-0}" != "1" ] && [ "${TEST_SKIP_HEADERS_RPM:-0}" != "1" ]; then
    printf 'headers\n' > "$TMP_DIR/artifacts/kernel-pvm-host-headers.rpm"
  fi
}

reset_state() {
  rm -rf "$TMP_DIR/state" "$TMP_DIR/host/state" "$TMP_DIR/host/tmp" \
    "$TMP_DIR/host/etc" "$TMP_DIR/artifacts"
  mkdir -p "$TMP_DIR/state" "$TMP_DIR/host/tmp" "$TMP_DIR/artifacts"
  : > "$TMP_DIR/bootstrap.log"
  : > "$TMP_DIR/kubectl.log"
  : > "$TMP_DIR/curl.log"
  printf '%s' "${TEST_INITIAL_TAINT:-}" > "$TMP_DIR/taint.state"
  rm -f "$TMP_DIR/taint.state.gone"
}

run_bootstrap() {
  reset_state
  write_rpms
  if [ -n "${TEST_SEED_REBOOT_COUNT:-}" ]; then
    mkdir -p "$TMP_DIR/host/state"
    printf '1\n' > "$TMP_DIR/host/state/${TEST_SEED_REBOOT_COUNT}"
  fi
  PATH="$TMP_DIR/bin:$PATH" \
  TEST_LOG="$TMP_DIR/bootstrap.log" \
  KUBECTL_LOG="$TMP_DIR/kubectl.log" \
  CURL_LOG="$TMP_DIR/curl.log" \
  TAINT_STATE_FILE="$TMP_DIR/taint.state" \
  TEST_EXPECT_RELEASE="${TEST_EXPECT_RELEASE:-$OC9_RELEASE}" \
  TEST_RPM_RELEASE="${TEST_RPM_RELEASE:-$OC9_RELEASE}" \
  HOST_ROOT="$TMP_DIR/host" \
  STATE_DIR=/state \
  PVM_KERNEL_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host.rpm" \
  PVM_KERNEL_META_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host-meta.rpm" \
  PVM_KERNEL_MODULES_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host-modules.rpm" \
  PVM_KERNEL_DEVEL_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host-devel.rpm" \
  PVM_KERNEL_HEADERS_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host-headers.rpm" \
  PVM_KERNEL_DEV_PACKAGES_ENABLED="${PVM_KERNEL_DEV_PACKAGES_ENABLED:-false}" \
  PVM_KERNEL_DEB_PATH="${PVM_KERNEL_DEB_PATH:-$TMP_DIR/artifacts/missing.deb}" \
  DESIRED_KERNEL_PATTERN="${DESIRED_KERNEL_PATTERN:-cubesandbox\\.\\(oc9\\|pvm\\.host\\)}" \
  KERNEL_BOOT_ARGS="${KERNEL_BOOT_ARGS:-}" \
  PVM_ENABLED="${PVM_ENABLED:-1}" \
  REBOOT_COORDINATED=true \
  NODE_NAME=test-node \
  POD_NAMESPACE=test-ns \
  STARTUP_GATE_ENABLED="${STARTUP_GATE_ENABLED:-true}" \
  STARTUP_GATE_TAINT_KEY=cube.tencent.com/pvm-not-ready \
  STARTUP_GATE_TAINT_EFFECT=NoSchedule \
  STARTUP_GATE_CLEAR_MAINTENANCE="${STARTUP_GATE_CLEAR_MAINTENANCE:-true}" \
  CUBE_RELEASE=test-release \
  REBOOT_WAIT_SECONDS=0 \
  sh "$SCRIPT" >"$TMP_DIR/output.log" 2>&1
}

# 1. Default policy (IfAbsent) on an existing legacy pvm.host node:
#    must take the fast path with zero downloads, installs, GRUB changes, or reboots.
TEST_UNAME="$LEGACY_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
PVM_KERNEL_PACKAGE_SOURCE=download \
PVM_KERNEL_RPM_URL="https://example.invalid/kernel-core-${OC9_RELEASE}.rpm" \
REBOOT_ENABLED=true \
REBOOT_MAX_COUNT=1 \
  run_bootstrap
grep -q 'upgradePolicy=IfAbsent; fast path' "$TMP_DIR/output.log"
[ ! -s "$TMP_DIR/curl.log" ]
[ ! -s "$TMP_DIR/bootstrap.log" ]
[ ! -s "$TMP_DIR/taint.state" ]

# 2. Default policy (IfAbsent) on a fresh non-PVM stock host:
#    must install the five-package set (-i for installonly, -U for headers)
#    and point GRUB at the exact packaged release.
TEST_UNAME="$STOCK_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
PVM_KERNEL_DEV_PACKAGES_ENABLED=true \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap && {
  echo "bootstrap unexpectedly completed without the required reboot" >&2
  exit 1
}
grep -q "expected kernel from packaged artifact: ${OC9_RELEASE}" "$TMP_DIR/output.log"
grep -Fxq cubestor-nvme-udev "$TMP_DIR/bootstrap.log"
grep -q 'rpm -ivh --oldpackage --replacepkgs' "$TMP_DIR/bootstrap.log"
grep -q '/tmp/cube-pvm-host-kernel.rpm' "$TMP_DIR/bootstrap.log"
grep -q '/tmp/cube-pvm-host-kernel-meta.rpm' "$TMP_DIR/bootstrap.log"
grep -q '/tmp/cube-pvm-host-kernel-modules.rpm' "$TMP_DIR/bootstrap.log"
grep -q '/tmp/cube-pvm-host-kernel-devel.rpm' "$TMP_DIR/bootstrap.log"
ivh_line="$(grep 'rpm -ivh' "$TMP_DIR/bootstrap.log")"
case "$ivh_line" in
  *kernel-headers*) echo "installonly transaction included kernel-headers" >&2; exit 1 ;;
esac
uvh_line="$(grep 'rpm -Uvh' "$TMP_DIR/bootstrap.log")"
case "$uvh_line" in
  *kernel-headers.rpm*) ;;
  *) echo "kernel-headers was not upgraded with rpm -Uvh" >&2; exit 1 ;;
esac
case "$uvh_line" in
  *kernel-core*|*kernel-modules*|*kernel-devel*|*kernel-meta*)
    echo "rpm -Uvh upgraded an installonly package" >&2
    exit 1
    ;;
esac
grep -q "PVM_TARGET_RELEASE='${OC9_RELEASE}'" "$TMP_DIR/bootstrap.log"
if grep -q 'PVM_TARGET_RELEASE=.*pvm.host' "$TMP_DIR/bootstrap.log"; then
  echo "bootstrap selected the legacy pvm.host kernel" >&2
  exit 1
fi

# 3. upgradePolicy=Always on an existing legacy pvm.host node WITHOUT maintenance taint
#    (even if =true taint is present): must fail closed with no drain, install, GRUB, or reboot.
for taint in '' 'NoSchedule=true '; do
  TEST_UNAME="$LEGACY_RELEASE" \
  TEST_INITIAL_TAINT="$taint" \
  PVM_KERNEL_UPGRADE_POLICY=Always \
  REBOOT_ENABLED=true \
  REBOOT_MAX_COUNT=1 \
    run_bootstrap && {
    echo "Always upgrade unexpectedly proceeded without maintenance taint (${taint})" >&2
    exit 1
  }
  grep -q 'without maintenance taint' "$TMP_DIR/output.log"
  [ ! -s "$TMP_DIR/bootstrap.log" ]
  if grep -q 'delete pod' "$TMP_DIR/kubectl.log"; then
    echo "Always upgrade drained pods without maintenance taint" >&2
    exit 1
  fi
done

# 4. upgradePolicy=Always on an existing legacy pvm.host node WITH maintenance taint:
#    installs the new release, configures GRUB, and writes a release-scoped reboot counter.
TEST_UNAME="$LEGACY_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=maintenance ' \
PVM_KERNEL_UPGRADE_POLICY=Always \
REBOOT_ENABLED=true \
REBOOT_MAX_COUNT=1 \
  run_bootstrap && {
  echo "new release unexpectedly skipped reboot" >&2
  exit 1
}
grep -q 'maintenance taint verified' "$TMP_DIR/output.log"
grep -q "PVM_TARGET_RELEASE='${OC9_RELEASE}'" "$TMP_DIR/bootstrap.log"
count_file="$TMP_DIR/host/state/reboot-count-${OC9_RELEASE}"
[ "$(cat "$count_file")" = 1 ]
if [ -f "$TMP_DIR/host/state/reboot-count" ]; then
  echo "unsuffixed reboot-count was used for the new release" >&2
  exit 1
fi

# 5. Post-reboot under upgradePolicy=Always (download mode, already on target release):
#    fast path, clears maintenance taint, clears reboot counters, no reinstall.
TEST_UNAME="$OC9_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=maintenance ' \
PVM_KERNEL_UPGRADE_POLICY=Always \
PVM_KERNEL_PACKAGE_SOURCE=download \
PVM_KERNEL_RPM_URL="https://example.invalid/kernel-core-${OC9_RELEASE}.rpm" \
REBOOT_ENABLED=true \
REBOOT_MAX_COUNT=1 \
  run_bootstrap
grep -q 'downloading PVM host kernel-core rpm' "$TMP_DIR/output.log"
grep -q 'fast path' "$TMP_DIR/output.log"
[ ! -s "$TMP_DIR/taint.state" ]
if grep -q 'rpm -ivh' "$TMP_DIR/bootstrap.log"; then
  echo "download fast path reinstalled packages" >&2
  exit 1
fi
if [ -e "$TMP_DIR/host/state/reboot-count" ] || [ -e "$count_file" ]; then
  echo "fast path left a reboot counter" >&2
  exit 1
fi

# 6. upgradePolicy=Always on an already-upgraded untainted node:
#    fast path without requiring maintenance taint.
TEST_UNAME="$OC9_RELEASE" \
TEST_INITIAL_TAINT='' \
PVM_KERNEL_UPGRADE_POLICY=Always \
REBOOT_ENABLED=true \
REBOOT_MAX_COUNT=1 \
  run_bootstrap
grep -q 'fast path' "$TMP_DIR/output.log"
[ ! -s "$TMP_DIR/bootstrap.log" ]

# 7. Staged RPM that cannot be queried fails before bootloader changes.
TEST_UNAME="$STOCK_RELEASE" \
RPM_QUERY_FAIL=1 \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap && {
  echo "unreadable RPM unexpectedly continued" >&2
  exit 1
}
if [ -s "$TMP_DIR/bootstrap.log" ] && grep -q 'grubby' "$TMP_DIR/bootstrap.log"; then
  echo "unreadable RPM reached the bootloader" >&2
  exit 1
fi
grep -q 'failed to read kernel release' "$TMP_DIR/output.log"

# 8. A missing companion fails before the bootloader, and does not install a subset.
reset_state
write_rpms
rm -f "$TMP_DIR/artifacts/kernel-pvm-host-meta.rpm"
PATH="$TMP_DIR/bin:$PATH" \
TEST_LOG="$TMP_DIR/bootstrap.log" \
KUBECTL_LOG="$TMP_DIR/kubectl.log" \
CURL_LOG="$TMP_DIR/curl.log" \
TAINT_STATE_FILE="$TMP_DIR/taint.state" \
TEST_EXPECT_RELEASE="$OC9_RELEASE" \
TEST_RPM_RELEASE="$OC9_RELEASE" \
TEST_UNAME="$STOCK_RELEASE" \
HOST_ROOT="$TMP_DIR/host" \
STATE_DIR=/state \
PVM_KERNEL_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host.rpm" \
PVM_KERNEL_META_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host-meta.rpm" \
PVM_KERNEL_MODULES_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host-modules.rpm" \
PVM_KERNEL_DEVEL_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host-devel.rpm" \
PVM_KERNEL_HEADERS_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host-headers.rpm" \
PVM_KERNEL_DEB_PATH="$TMP_DIR/artifacts/missing.deb" \
DESIRED_KERNEL_PATTERN='cubesandbox\.\(oc9\|pvm\.host\)' \
KERNEL_BOOT_ARGS= \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
REBOOT_COORDINATED=true \
REBOOT_WAIT_SECONDS=0 \
NODE_NAME=test-node \
POD_NAMESPACE=test-ns \
STARTUP_GATE_ENABLED=true \
STARTUP_GATE_TAINT_KEY=cube.tencent.com/pvm-not-ready \
STARTUP_GATE_TAINT_EFFECT=NoSchedule \
CUBE_RELEASE=test-release \
  sh "$SCRIPT" >"$TMP_DIR/output.log" 2>&1 && {
  echo "missing meta RPM unexpectedly succeeded" >&2
  exit 1
}
grep -q 'required RPM not found' "$TMP_DIR/output.log"
if grep -q 'grubby' "$TMP_DIR/bootstrap.log"; then
  echo "missing meta RPM reached the bootloader" >&2
  exit 1
fi

# 9. debUrl alone must ignore the baked RPM set.
reset_state
write_rpms
printf 'deb\n' > "$TMP_DIR/artifacts/linux-image-pvm-host.deb"
PATH="$TMP_DIR/bin:$PATH" \
TEST_LOG="$TMP_DIR/bootstrap.log" \
KUBECTL_LOG="$TMP_DIR/kubectl.log" \
CURL_LOG="$TMP_DIR/curl.log" \
TAINT_STATE_FILE="$TMP_DIR/taint.state" \
TEST_EXPECT_RELEASE="$LEGACY_RELEASE" \
TEST_DEB_RELEASE="$LEGACY_RELEASE" \
TEST_UNAME="$STOCK_RELEASE" \
HOST_ROOT="$TMP_DIR/host" \
STATE_DIR=/state \
PVM_KERNEL_PACKAGE_SOURCE=download \
PVM_KERNEL_DEB_URL="https://example.invalid/linux-image.deb" \
PVM_KERNEL_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host.rpm" \
PVM_KERNEL_META_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host-meta.rpm" \
PVM_KERNEL_MODULES_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host-modules.rpm" \
PVM_KERNEL_DEVEL_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host-devel.rpm" \
PVM_KERNEL_HEADERS_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host-headers.rpm" \
PVM_KERNEL_DEB_PATH="$TMP_DIR/artifacts/linux-image-pvm-host.deb" \
DESIRED_KERNEL_PATTERN='cubesandbox\.\(oc9\|pvm\.host\)' \
KERNEL_BOOT_ARGS= \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
REBOOT_COORDINATED=true \
REBOOT_WAIT_SECONDS=0 \
NODE_NAME=test-node \
POD_NAMESPACE=test-ns \
STARTUP_GATE_ENABLED=true \
STARTUP_GATE_TAINT_KEY=cube.tencent.com/pvm-not-ready \
STARTUP_GATE_TAINT_EFFECT=NoSchedule \
CUBE_RELEASE=test-release \
  sh "$SCRIPT" >"$TMP_DIR/output.log" 2>&1 || true
grep -Fxq cubestor-nvme-udev "$TMP_DIR/bootstrap.log"
grep -q 'ignoring baked RPM' "$TMP_DIR/output.log"
if grep -q 'rpm -ivh' "$TMP_DIR/bootstrap.log"; then
  echo "debUrl installed the baked RPM" >&2
  exit 1
fi
grep -q 'dpkg -i' "$TMP_DIR/bootstrap.log"

# 10. A stale desiredKernelPattern (for example pvm.host kept by helm --reuse-values)
#     must fail before any package install or reboot.
TEST_UNAME="$STOCK_RELEASE" \
DESIRED_KERNEL_PATTERN='pvm.host' \
REBOOT_ENABLED=true \
REBOOT_MAX_COUNT=1 \
  run_bootstrap && {
  echo "stale desiredKernelPattern unexpectedly installed the packaged kernel" >&2
  exit 1
}
grep -q 'does not match DESIRED_KERNEL_PATTERN' "$TMP_DIR/output.log"
if grep -q 'rpm -ivh' "$TMP_DIR/bootstrap.log"; then
  echo "stale desiredKernelPattern reached rpm install" >&2
  exit 1
fi
if grep -q 'grubby' "$TMP_DIR/bootstrap.log"; then
  echo "stale desiredKernelPattern reached the bootloader" >&2
  exit 1
fi
unset DESIRED_KERNEL_PATTERN

# 11. Hosts with dnf install the five-package set through dnf, not rpm -ivh.
TEST_UNAME="$STOCK_RELEASE" \
TEST_HAS_DNF=1 \
PVM_KERNEL_DEV_PACKAGES_ENABLED=true \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap && {
  echo "dnf install unexpectedly skipped the required reboot" >&2
  exit 1
}
dnf_line="$(grep "dnf install -y --nogpgcheck --disablerepo='\*' --setopt=installonly_limit=3" "$TMP_DIR/bootstrap.log")"
case "$dnf_line" in
  *cube-pvm-host-kernel-devel.rpm*) ;;
  *) echo "dnf install omitted kernel-devel" >&2; exit 1 ;;
esac
case "$dnf_line" in
  *cube-pvm-host-kernel-headers.rpm*) ;;
  *) echo "dnf install omitted kernel-headers" >&2; exit 1 ;;
esac
if grep -q 'rpm -ivh' "$TMP_DIR/bootstrap.log"; then
  echo "dnf host fell back to rpm -ivh" >&2
  exit 1
fi
unset TEST_HAS_DNF

# 12. IfAbsent fast path clears release-scoped reboot counters left by a failed upgrade.
TEST_UNAME="$LEGACY_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
TEST_SEED_REBOOT_COUNT="reboot-count-${OC9_RELEASE}" \
REBOOT_ENABLED=true \
REBOOT_MAX_COUNT=1 \
  run_bootstrap
grep -q 'upgradePolicy=IfAbsent; fast path' "$TMP_DIR/output.log"
if [ -e "$TMP_DIR/host/state/reboot-count-${OC9_RELEASE}" ]; then
  echo "IfAbsent fast path left reboot-count-${OC9_RELEASE}" >&2
  exit 1
fi
unset TEST_SEED_REBOOT_COUNT

# 13. First install on a node that already runs cube-node is refused regardless
#     of taint (including maintenance), before drain, install, bootloader, or reboot.
for taint in '' 'NoSchedule=true ' 'NoSchedule=maintenance '; do
  TEST_UNAME="$STOCK_RELEASE" \
  TEST_INITIAL_TAINT="$taint" \
  TEST_CUBE_NODE_POD=cube-node-0 \
  REBOOT_ENABLED=true \
  REBOOT_MAX_COUNT=1 \
    run_bootstrap && {
    echo "existing cube-node unexpectedly installed PVM (taint=${taint})" >&2
    exit 1
  }
  grep -q 'in-place conversion is unsupported' "$TMP_DIR/output.log"
  if grep -Eq 'rpm -ivh|dnf install|grubby|delete pod' "$TMP_DIR/bootstrap.log" "$TMP_DIR/kubectl.log"; then
    echo "existing cube-node reached install, bootloader, or drain" >&2
    exit 1
  fi
done
unset TEST_CUBE_NODE_POD

# 14. kubectl get pods failure must fail closed before drain, install, or reboot.
TEST_UNAME="$STOCK_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
TEST_KUBECTL_PODS_FAIL=1 \
REBOOT_ENABLED=true \
REBOOT_MAX_COUNT=1 \
  run_bootstrap && {
  echo "kubectl get pods failure unexpectedly proceeded to install PVM" >&2
  exit 1
}
grep -q 'failed to list Cube dependent pods' "$TMP_DIR/output.log"
if grep -Eq 'rpm -ivh|dnf install|grubby|delete pod' "$TMP_DIR/bootstrap.log" "$TMP_DIR/kubectl.log"; then
  echo "kubectl get pods failure reached install, bootloader, or drain" >&2
  exit 1
fi
unset TEST_KUBECTL_PODS_FAIL

# 15. Non-cube-node components (such as cube-node-prepull) do not trigger the
#     existing compute node block on a fresh PVM node.
TEST_UNAME="$STOCK_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
TEST_EXTRA_PODS='cube-node-prepull-abc\tcube-node-prepull\n' \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap && {
  echo "fresh PVM node with prepull pod unexpectedly skipped required reboot" >&2
  exit 1
}
grep -q 'rpm -ivh --oldpackage --replacepkgs' "$TMP_DIR/bootstrap.log"
unset TEST_EXTRA_PODS

# 16. Missing boot args must not drain or reboot without a maintenance taint,
#     including a plain =true taint and a disabled startup gate.
for taint in '' 'NoSchedule=true '; do
  TEST_UNAME="$LEGACY_RELEASE" \
  TEST_INITIAL_TAINT="$taint" \
  KERNEL_BOOT_ARGS=pvm_test_arg \
  REBOOT_ENABLED=true \
  REBOOT_MAX_COUNT=1 \
    run_bootstrap && {
    echo "missing boot args unexpectedly proceeded without maintenance taint (${taint})" >&2
    exit 1
  }
  grep -q 'without maintenance taint' "$TMP_DIR/output.log"
  if grep -Eq 'delete pod|grubby' "$TMP_DIR/kubectl.log" "$TMP_DIR/bootstrap.log"; then
    echo "missing boot args drained or changed GRUB without maintenance taint" >&2
    exit 1
  fi
done
STARTUP_GATE_ENABLED=false \
TEST_UNAME="$LEGACY_RELEASE" \
TEST_INITIAL_TAINT='' \
KERNEL_BOOT_ARGS=pvm_test_arg \
REBOOT_ENABLED=true \
REBOOT_MAX_COUNT=1 \
  run_bootstrap && {
  echo "missing boot args unexpectedly proceeded with startupGate disabled" >&2
  exit 1
}
grep -q 'startupGate disabled' "$TMP_DIR/output.log"
if grep -Eq 'delete pod|grubby' "$TMP_DIR/kubectl.log" "$TMP_DIR/bootstrap.log"; then
  echo "disabled startup gate drained or changed GRUB" >&2
  exit 1
fi
unset STARTUP_GATE_ENABLED

# 17. Missing boot args with a maintenance taint drain storage pods before cube-node.
TEST_UNAME="$LEGACY_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=maintenance ' \
TEST_EXPECT_RELEASE="$LEGACY_RELEASE" \
KERNEL_BOOT_ARGS=pvm_test_arg \
TEST_EXTRA_PODS='cube-node-a\tcube-node\ncube-juicefs-a\tcube-juicefs\ncube-cubestor-a\tcube-cubestor\n' \
REBOOT_ENABLED=true \
REBOOT_MAX_COUNT=1 \
  run_bootstrap && {
  echo "missing boot args with maintenance taint unexpectedly skipped reboot" >&2
  exit 1
}
grep -q 'maintenance taint verified' "$TMP_DIR/output.log"
grep -q 'grubby' "$TMP_DIR/bootstrap.log"
delete_order="$(awk '/delete pod/ {print $6}' "$TMP_DIR/kubectl.log" | tr '\n' ' ')"
case "$delete_order" in
  "cube-juicefs-a cube-cubestor-a cube-node-a "*) ;;
  *) echo "dependent pods were not deleted storage-first: ${delete_order}" >&2; exit 1 ;;
esac
unset KERNEL_BOOT_ARGS TEST_EXTRA_PODS TEST_EXPECT_RELEASE

# 18. Dev packages default off: install only core/meta/modules with rpm.
TEST_UNAME="$STOCK_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap && {
  echo "dev-disabled bootstrap unexpectedly completed without the required reboot" >&2
  exit 1
}
grep -q 'dev packages disabled' "$TMP_DIR/output.log"
ivh_line="$(grep 'rpm -ivh' "$TMP_DIR/bootstrap.log")"
case "$ivh_line" in
  *cube-pvm-host-kernel.rpm*) ;;
  *) echo "dev-disabled install omitted kernel-core" >&2; exit 1 ;;
esac
case "$ivh_line" in
  *cube-pvm-host-kernel-meta.rpm*) ;;
  *) echo "dev-disabled install omitted kernel meta" >&2; exit 1 ;;
esac
case "$ivh_line" in
  *cube-pvm-host-kernel-modules.rpm*) ;;
  *) echo "dev-disabled install omitted kernel-modules" >&2; exit 1 ;;
esac
case "$ivh_line" in
  *devel*|*headers*)
    echo "dev-disabled install included dev packages" >&2
    exit 1
    ;;
esac
if grep -q 'rpm -Uvh' "$TMP_DIR/bootstrap.log"; then
  echo "dev-disabled install upgraded kernel-headers" >&2
  exit 1
fi
if [ -e "$TMP_DIR/host/tmp/cube-pvm-host-kernel-devel.rpm" ] \
  || [ -e "$TMP_DIR/host/tmp/cube-pvm-host-kernel-headers.rpm" ]; then
  echo "dev-disabled bootstrap staged dev RPMs on the host" >&2
  exit 1
fi

# 19. Dev packages default off with dnf: only core/meta/modules.
TEST_UNAME="$STOCK_RELEASE" \
TEST_HAS_DNF=1 \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap && {
  echo "dev-disabled dnf bootstrap unexpectedly completed without the required reboot" >&2
  exit 1
}
dnf_line="$(grep 'dnf install' "$TMP_DIR/bootstrap.log")"
case "$dnf_line" in
  *cube-pvm-host-kernel.rpm*) ;;
  *) echo "dev-disabled dnf install omitted kernel-core" >&2; exit 1 ;;
esac
case "$dnf_line" in
  *cube-pvm-host-kernel-meta.rpm*) ;;
  *) echo "dev-disabled dnf install omitted kernel meta" >&2; exit 1 ;;
esac
case "$dnf_line" in
  *cube-pvm-host-kernel-modules.rpm*) ;;
  *) echo "dev-disabled dnf install omitted kernel-modules" >&2; exit 1 ;;
esac
case "$dnf_line" in
  *devel*|*headers*)
    echo "dev-disabled dnf install included dev packages" >&2
    exit 1
    ;;
esac
unset TEST_HAS_DNF

# 20. Download mode with dev packages off must not derive or fetch them.
TEST_UNAME="$STOCK_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
PVM_KERNEL_PACKAGE_SOURCE=download \
PVM_KERNEL_RPM_URL="https://example.invalid/kernel-core-${OC9_RELEASE}.rpm" \
TEST_SKIP_DEV_RPMS=1 \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap && {
  echo "dev-disabled download unexpectedly completed without the required reboot" >&2
  exit 1
}
grep -q 'dev packages disabled' "$TMP_DIR/output.log"
if grep -Eq 'kernel-devel|kernel-headers' "$TMP_DIR/curl.log"; then
  echo "dev-disabled download fetched dev packages" >&2
  exit 1
fi
[ "$(grep -c '^curl ' "$TMP_DIR/curl.log")" = 3 ] || {
  echo "dev-disabled download did not fetch exactly three packages" >&2
  exit 1
}

# 21. Download mode with dev packages on still derives both URLs.
TEST_UNAME="$STOCK_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
PVM_KERNEL_PACKAGE_SOURCE=download \
PVM_KERNEL_RPM_URL="https://example.invalid/kernel-core-${OC9_RELEASE}.rpm" \
PVM_KERNEL_DEV_PACKAGES_ENABLED=true \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap && {
  echo "dev-enabled download unexpectedly completed without the required reboot" >&2
  exit 1
}
grep -q 'kernel-devel' "$TMP_DIR/curl.log"
grep -q 'kernel-headers' "$TMP_DIR/curl.log"

# 22. Dev packages off succeeds even when devel/headers artifacts are absent.
TEST_UNAME="$STOCK_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
TEST_SKIP_DEV_RPMS=1 \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap && {
  echo "dev-disabled bootstrap unexpectedly completed without the required reboot" >&2
  exit 1
}
grep -q 'rpm -ivh' "$TMP_DIR/bootstrap.log"
if grep -q 'required RPM not found' "$TMP_DIR/output.log"; then
  echo "dev-disabled bootstrap failed on missing dev RPMs" >&2
  exit 1
fi

# 23. Dev packages on still require both devel and headers artifacts.
TEST_SKIP_DEVEL_RPM=1 \
TEST_UNAME="$STOCK_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
PVM_KERNEL_DEV_PACKAGES_ENABLED=true \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap && {
  echo "missing devel RPM unexpectedly succeeded" >&2
  exit 1
}
grep -q 'required RPM not found' "$TMP_DIR/output.log"
if grep -Eq 'rpm -ivh|rpm -Uvh|dnf install|grubby' "$TMP_DIR/bootstrap.log"; then
  echo "missing devel RPM reached install or bootloader" >&2
  exit 1
fi

TEST_SKIP_HEADERS_RPM=1 \
TEST_UNAME="$STOCK_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
PVM_KERNEL_DEV_PACKAGES_ENABLED=true \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap && {
  echo "missing headers RPM unexpectedly succeeded" >&2
  exit 1
}
grep -q 'required RPM not found' "$TMP_DIR/output.log"
if grep -Eq 'rpm -ivh|rpm -Uvh|dnf install|grubby' "$TMP_DIR/bootstrap.log"; then
  echo "missing headers RPM reached install or bootloader" >&2
  exit 1
fi

echo "PVM host bootstrap tests passed"
