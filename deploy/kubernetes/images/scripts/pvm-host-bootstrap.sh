#!/bin/sh
set -eu

log() { printf '[pvm-host-bootstrap] %s\n' "$*"; }
fail() { printf '[pvm-host-bootstrap] ERROR: %s\n' "$*" >&2; exit 1; }

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname "$0")" && pwd)"
# shellcheck disable=SC1091
. "${SCRIPT_DIR}/node-prep-lib.sh"
# shellcheck disable=SC1091
. "${SCRIPT_DIR}/pvm-startup-gate-lib.sh"

HOST_ROOT="${HOST_ROOT:-/host}"
STATE_DIR="${STATE_DIR:-/var/lib/cube-node-bootstrap}"
# Match the PVM RPM and DEB release suffixes without accepting unrelated
# CubeSandbox kernels (for example a guest or bare-metal build).
DESIRED_KERNEL_PATTERN="${DESIRED_KERNEL_PATTERN:-cubesandbox\.\(oc9\|pvm\.host\)}"
# RPM_PATH is the kernel-core package; devel/headers are optional.
RPM_PATH="${PVM_KERNEL_RPM_PATH:-/artifacts/kernel-pvm-host.rpm}"
META_RPM_PATH="${PVM_KERNEL_META_RPM_PATH:-/artifacts/kernel-pvm-host-meta.rpm}"
MODULES_RPM_PATH="${PVM_KERNEL_MODULES_RPM_PATH:-/artifacts/kernel-pvm-host-modules.rpm}"
DEVEL_RPM_PATH="${PVM_KERNEL_DEVEL_RPM_PATH:-/artifacts/kernel-pvm-host-devel.rpm}"
HEADERS_RPM_PATH="${PVM_KERNEL_HEADERS_RPM_PATH:-/artifacts/kernel-pvm-host-headers.rpm}"
DEB_PATH="${PVM_KERNEL_DEB_PATH:-/artifacts/linux-image-pvm-host.deb}"
RPM_URL="${PVM_KERNEL_RPM_URL:-}"
META_RPM_URL="${PVM_KERNEL_META_RPM_URL:-}"
MODULES_RPM_URL="${PVM_KERNEL_MODULES_RPM_URL:-}"
DEVEL_RPM_URL="${PVM_KERNEL_DEVEL_RPM_URL:-}"
HEADERS_RPM_URL="${PVM_KERNEL_HEADERS_RPM_URL:-}"
DEB_URL="${PVM_KERNEL_DEB_URL:-}"
PACKAGE_SOURCE="${PVM_KERNEL_PACKAGE_SOURCE:-image}"
UPGRADE_POLICY="${PVM_KERNEL_UPGRADE_POLICY:-IfAbsent}"
case "$UPGRADE_POLICY" in
  IfAbsent|Always) ;;
  *) fail "unsupported PVM_KERNEL_UPGRADE_POLICY=${UPGRADE_POLICY} (expected IfAbsent or Always)" ;;
esac
# Kernel dev packages are optional and off by default.
DEV_PACKAGES_ENABLED="${PVM_KERNEL_DEV_PACKAGES_ENABLED:-false}"
case "$DEV_PACKAGES_ENABLED" in
  true|false) ;;
  *) fail "unsupported PVM_KERNEL_DEV_PACKAGES_ENABLED=${DEV_PACKAGES_ENABLED} (expected true or false)" ;;
esac
dev_packages_enabled() { [ "$DEV_PACKAGES_ENABLED" = "true" ]; }
KERNEL_BOOT_ARGS="${KERNEL_BOOT_ARGS:-${PVM_KERNEL_BOOT_ARGS:-}}"
REBOOT_ENABLED="${REBOOT_ENABLED:-true}"
REBOOT_MAX_COUNT="${REBOOT_MAX_COUNT:-1}"
REBOOT_COORDINATED="${REBOOT_COORDINATED:-true}"
LEASE_NAME="${LEASE_NAME:-cube-node-pvm-bootstrap}"
LEASE_TTL_SECONDS="${LEASE_TTL_SECONDS:-900}"
NODE_NAME="${NODE_NAME:-$(hostname)}"
NAMESPACE="${POD_NAMESPACE:-default}"
PVM_ENABLED="${PVM_ENABLED:-1}"
export HOST_ROOT STATE_DIR DESIRED_KERNEL_PATTERN KERNEL_BOOT_ARGS PVM_ENABLED

host_path() { printf '%s%s' "$HOST_ROOT" "$1"; }
lease_time() { date -u +%Y-%m-%dT%H:%M:%S.000000Z; }
lease_expired() {
  renew_time="$(kubectl -n "$NAMESPACE" get lease "$LEASE_NAME" -o jsonpath='{.spec.renewTime}' 2>/dev/null || true)"
  if [ -z "$renew_time" ]; then
    return 0
  fi
  renew_epoch="$(date -u -d "$renew_time" +%s 2>/dev/null || echo 0)"
  now_epoch="$(date -u +%s)"
  if [ "$renew_epoch" -eq 0 ]; then
    return 0
  fi
  [ $((now_epoch - renew_epoch)) -ge "$LEASE_TTL_SECONDS" ]
}
json_escape() {
  printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'
}
shell_quote() {
  printf "'%s'" "$(printf '%s' "$1" | sed "s/'/'\\\\''/g")"
}
host_sh() {
  # SECURITY: host_sh forwards its arguments to `/bin/sh -c` inside the host
  # namespace, so callers must build the command string with shell_quote for
  # any value that is not a literal constant. This function is intentionally
  # kept for scripts that assemble shell pipelines. For invocations that only
  # need argv-style execution use host_run instead, which does not go through
  # `sh -c`.
  nsenter --target 1 --uts --ipc --net --pid -- chroot "$HOST_ROOT" /bin/sh -c "$*"
}
host_run() {
  # Exec argv on the host without a shell interpreter. Preferred entry point
  # for calls that don't need pipelines / redirection because each argument
  # is passed to execve() untouched, so no meta-characters ($, `, ;, &&, etc.)
  # trigger unintended shell expansion.
  nsenter --target 1 --uts --ipc --net --pid -- chroot "$HOST_ROOT" "$@"
}

release_lease() {
  if [ "$REBOOT_COORDINATED" != "true" ]; then
    return 0
  fi
  command -v kubectl >/dev/null 2>&1 || return 0
  holder="$(kubectl -n "$NAMESPACE" get lease "$LEASE_NAME" -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true)"
  if [ "$holder" = "$NODE_NAME" ]; then
    kubectl -n "$NAMESPACE" patch lease "$LEASE_NAME" --type merge \
      -p '{"spec":{"holderIdentity":""}}' >/dev/null 2>&1 || true
    log "lease released"
  fi
}

mkdir -p "$(host_path "$STATE_DIR")"

acquire_lease() {
  if [ "$REBOOT_COORDINATED" != "true" ]; then
    log "coordinated reboot disabled; skip lease"
    return 0
  fi
  command -v kubectl >/dev/null 2>&1 || fail "kubectl is required in pvm-host-bootstrap image when coordinated reboot is enabled"
  log "waiting for lease ${NAMESPACE}/${LEASE_NAME} as ${NODE_NAME}"
  while true; do
    if ! kubectl -n "$NAMESPACE" get lease "$LEASE_NAME" >/dev/null 2>&1; then
      cat <<EOF | kubectl -n "$NAMESPACE" apply -f - >/dev/null 2>&1 || true
apiVersion: coordination.k8s.io/v1
kind: Lease
metadata:
  name: ${LEASE_NAME}
  namespace: ${NAMESPACE}
spec:
  holderIdentity: ""
  leaseDurationSeconds: ${LEASE_TTL_SECONDS}
EOF
    fi
    holder="$(kubectl -n "$NAMESPACE" get lease "$LEASE_NAME" -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true)"
    if [ -z "$holder" ] || [ "$holder" = "$NODE_NAME" ] || lease_expired; then
      now="$(lease_time)"
      patch_file="$(mktemp)"
      cat > "$patch_file" <<EOF
[
  {"op":"test","path":"/spec/holderIdentity","value":"$(json_escape "$holder")"},
  {"op":"replace","path":"/spec/holderIdentity","value":"$(json_escape "$NODE_NAME")"},
  {"op":"replace","path":"/spec/leaseDurationSeconds","value":${LEASE_TTL_SECONDS}},
  {"op":"replace","path":"/spec/renewTime","value":"${now}"}
]
EOF
      if kubectl -n "$NAMESPACE" patch lease "$LEASE_NAME" --type json --patch-file "$patch_file" >/dev/null 2>&1; then
        rm -f "$patch_file"
        log "lease acquired"
        return 0
      fi
      rm -f "$patch_file"
      log "lease changed before acquire; retrying"
    fi
    log "lease held by ${holder}; sleep 15s"
    sleep 15
  done
}

# Only acquire the cluster reboot lease on paths that may reboot.
# Do NOT acquire on the fast-success path (already on desired kernel).

download_package() {
  pkg_url="$1"
  pkg_path="$2"
  pkg_label="$3"
  if [ -z "$pkg_url" ]; then
    return 0
  fi
  log "downloading PVM host ${pkg_label} from ${pkg_url}"
  mkdir -p "$(dirname "$pkg_path")"
  pkg_tmp="${pkg_path}.tmp.$$"
  if ! curl -fL --retry 3 -o "$pkg_tmp" "$pkg_url"; then
    rm -f "$pkg_tmp"
    fail "failed to download PVM host ${pkg_label} from ${pkg_url}"
  fi
  mv -f "$pkg_tmp" "$pkg_path"
}

derive_rpm_url() {
  core_url="$1"
  package_name="$2"
  case "$core_url" in
    *kernel-core-*) printf '%s\n' "${core_url%%kernel-core-*}${package_name}-${core_url##*kernel-core-}" ;;
    *) return 1 ;;
  esac
}

require_derived_url() {
  current_url="$1"
  package_name="$2"
  if [ -n "$current_url" ]; then
    printf '%s\n' "$current_url"
    return 0
  fi
  derived="$(derive_rpm_url "$RPM_URL" "$package_name" || true)"
  if [ -z "$derived" ]; then
    printf '[pvm-host-bootstrap] ERROR: PVM_KERNEL_RPM_URL must name a kernel-core RPM, or %s URL must be set\n' "$package_name" >&2
    return 1
  fi
  printf '%s\n' "$derived"
}

# Download overrides baked artifacts of the requested format only.
# A debUrl-only request must not fall through to a baked RPM, and the reverse.
stage_packages() {
  if [ "$PACKAGE_SOURCE" != "download" ]; then
    return 0
  fi
  if [ -z "$RPM_URL" ] && [ -z "$DEB_URL" ]; then
    return 0
  fi
  if [ -n "$RPM_URL" ]; then
    META_RPM_URL="$(require_derived_url "$META_RPM_URL" kernel)" || exit 1
    MODULES_RPM_URL="$(require_derived_url "$MODULES_RPM_URL" kernel-modules)" || exit 1
    download_package "$RPM_URL" "$RPM_PATH" "kernel-core rpm"
    download_package "$META_RPM_URL" "$META_RPM_PATH" "kernel meta rpm"
    download_package "$MODULES_RPM_URL" "$MODULES_RPM_PATH" "kernel-modules rpm"
    if dev_packages_enabled; then
      DEVEL_RPM_URL="$(require_derived_url "$DEVEL_RPM_URL" kernel-devel)" || exit 1
      HEADERS_RPM_URL="$(require_derived_url "$HEADERS_RPM_URL" kernel-headers)" || exit 1
      download_package "$DEVEL_RPM_URL" "$DEVEL_RPM_PATH" "kernel-devel rpm"
      download_package "$HEADERS_RPM_URL" "$HEADERS_RPM_PATH" "kernel-headers rpm"
    else
      log "PVM host kernel dev packages disabled; skipping kernel-devel and kernel-headers"
    fi
    if [ -z "$DEB_URL" ]; then
      log "download mode requested RPM URLs; ignoring baked DEB"
      DEB_PATH=""
    else
      download_package "$DEB_URL" "$DEB_PATH" "kernel deb"
    fi
  elif [ -n "$DEB_URL" ]; then
    download_package "$DEB_URL" "$DEB_PATH" "kernel deb"
    log "download mode requested a DEB URL; ignoring baked RPM"
    RPM_PATH=""
  fi
}

rpm_kernel_release() {
  host_run rpm -qp --qf '%{VERSION}-%{RELEASE}.%{ARCH}\n' "$1"
}

# Print the release of the staged package. Fail when a package file is present
# but its release cannot be read; an empty result is only valid when no package
# of the active format is staged.
read_target_release() {
  if [ -n "$RPM_PATH" ] && [ -f "$RPM_PATH" ] && host_sh 'command -v rpm >/dev/null 2>&1'; then
    cp "$RPM_PATH" "$(host_path /tmp/cube-pvm-host-kernel-query.rpm)"
    release="$(rpm_kernel_release /tmp/cube-pvm-host-kernel-query.rpm || true)"
    rm -f "$(host_path /tmp/cube-pvm-host-kernel-query.rpm)"
    if [ -z "$release" ]; then
      printf '[pvm-host-bootstrap] ERROR: failed to read kernel release from %s\n' "$RPM_PATH" >&2
      return 1
    fi
    printf '%s\n' "$release"
    return 0
  fi
  if [ -n "$DEB_PATH" ] && [ -f "$DEB_PATH" ]; then
    release="$(dpkg-deb -f "$DEB_PATH" Package 2>/dev/null | sed 's/^linux-image-//' || true)"
    if [ -z "$release" ]; then
      printf '[pvm-host-bootstrap] ERROR: failed to read kernel release from %s\n' "$DEB_PATH" >&2
      return 1
    fi
    printf '%s\n' "$release"
  fi
}

copy_rpm_to_host() {
  src="$1"
  dest_name="$2"
  [ -f "$src" ] || fail "required RPM not found: ${src}"
  cp "$src" "$(host_path "/tmp/${dest_name}")"
}

install_kernel() {
  if [ -n "$RPM_PATH" ] && [ -f "$RPM_PATH" ] && host_sh 'command -v rpm >/dev/null 2>&1'; then
    copy_rpm_to_host "$RPM_PATH" cube-pvm-host-kernel.rpm
    copy_rpm_to_host "$META_RPM_PATH" cube-pvm-host-kernel-meta.rpm
    copy_rpm_to_host "$MODULES_RPM_PATH" cube-pvm-host-kernel-modules.rpm
    if dev_packages_enabled; then
      copy_rpm_to_host "$DEVEL_RPM_PATH" cube-pvm-host-kernel-devel.rpm
      copy_rpm_to_host "$HEADERS_RPM_PATH" cube-pvm-host-kernel-headers.rpm
    fi
    core_file=/tmp/cube-pvm-host-kernel.rpm
    meta_file=/tmp/cube-pvm-host-kernel-meta.rpm
    modules_file=/tmp/cube-pvm-host-kernel-modules.rpm
    devel_file=/tmp/cube-pvm-host-kernel-devel.rpm
    headers_file=/tmp/cube-pvm-host-kernel-headers.rpm
    TARGET_KERNEL_RELEASE="$(rpm_kernel_release "$core_file" || true)"
    [ -n "$TARGET_KERNEL_RELEASE" ] || fail "failed to read kernel release from ${RPM_PATH}"
    log "installing PVM host kernel release ${TARGET_KERNEL_RELEASE}"
    installonly_files="${core_file} ${meta_file} ${modules_file}"
    if dev_packages_enabled; then
      installonly_files="${installonly_files} ${devel_file}"
    else
      log "PVM host kernel dev packages disabled; installing kernel core/meta/modules only"
    fi
    # dnf honors installonly and keeps the previous kernel. Without dnf, -i
    # installs the installonly set and -U replaces only kernel-headers.
    if host_sh 'command -v dnf >/dev/null 2>&1'; then
      if dev_packages_enabled; then
        host_sh "dnf install -y --nogpgcheck --disablerepo='*' --setopt=installonly_limit=3 ${installonly_files} ${headers_file}"
      else
        host_sh "dnf install -y --nogpgcheck --disablerepo='*' --setopt=installonly_limit=3 ${installonly_files}"
      fi
    else
      host_sh "rpm -ivh --oldpackage --replacepkgs ${installonly_files}"
      if dev_packages_enabled; then
        host_sh "rpm -Uvh --oldpackage --replacepkgs ${headers_file}"
      fi
    fi
  elif [ -n "$DEB_PATH" ] && [ -f "$DEB_PATH" ]; then
    log "installing PVM host kernel deb from ${DEB_PATH}"
    cp "$DEB_PATH" "$(host_path /tmp/cube-pvm-host-kernel.deb)"
    TARGET_KERNEL_RELEASE="$(host_run dpkg-deb -f /tmp/cube-pvm-host-kernel.deb Package | sed 's/^linux-image-//')"
    [ -n "$TARGET_KERNEL_RELEASE" ] || fail "failed to determine kernel release from ${DEB_PATH}"
    host_sh "dpkg -i /tmp/cube-pvm-host-kernel.deb"
  else
    fail "no PVM host kernel package found: rpm=${RPM_PATH}, deb=${DEB_PATH}"
  fi
  echo "installed" > "$(host_path "$STATE_DIR/pvm-kernel-installed")"
}

configure_bootloader() {
  [ -n "${TARGET_KERNEL_RELEASE:-}" ] || fail "target kernel release is unknown"
  log "configuring bootloader for kernel ${TARGET_KERNEL_RELEASE}"
  boot_args="$(shell_quote "$KERNEL_BOOT_ARGS")"
  target_release="$(shell_quote "$TARGET_KERNEL_RELEASE")"
  if [ -x "$(host_path /usr/sbin/grubby)" ]; then
    host_sh "PVM_KERNEL_BOOT_ARGS=${boot_args}; PVM_TARGET_RELEASE=${target_release}; pvm_kernel=/boot/vmlinuz-\$PVM_TARGET_RELEASE; test -e \"\$pvm_kernel\" || exit 1; grubby --set-default \"\$pvm_kernel\"; if [ -n \"\$PVM_KERNEL_BOOT_ARGS\" ]; then grubby --update-kernel \"\$pvm_kernel\" --args \"\$PVM_KERNEL_BOOT_ARGS\"; fi"
  elif [ -x "$(host_path /usr/sbin/update-grub)" ] || [ -x "$(host_path /usr/sbin/grub-mkconfig)" ]; then
    host_sh "PVM_KERNEL_BOOT_ARGS=${boot_args}; PVM_TARGET_RELEASE=${target_release}; test -e \"/boot/vmlinuz-\$PVM_TARGET_RELEASE\" || exit 1; if [ -f /etc/default/grub ]; then sed -i \"s|^GRUB_DEFAULT=.*|GRUB_DEFAULT=\\\"Advanced options for Ubuntu>Ubuntu, with Linux \${PVM_TARGET_RELEASE}\\\"|\" /etc/default/grub; if [ -n \"\$PVM_KERNEL_BOOT_ARGS\" ]; then if grep -q '^GRUB_CMDLINE_LINUX=' /etc/default/grub; then sed -i \"s|^GRUB_CMDLINE_LINUX=\\\"\\(.*\\)\\\"|GRUB_CMDLINE_LINUX=\\\"\\1 \${PVM_KERNEL_BOOT_ARGS}\\\"|\" /etc/default/grub; else printf 'GRUB_CMDLINE_LINUX=\\\"%s\\\"\\n' \"\$PVM_KERNEL_BOOT_ARGS\" >> /etc/default/grub; fi; fi; fi; if command -v update-grub >/dev/null 2>&1; then update-grub; elif command -v grub-mkconfig >/dev/null 2>&1; then grub-mkconfig -o /boot/grub/grub.cfg; fi"
  else
    fail "no supported bootloader tool found in host root"
  fi
  mkdir -p "$(host_path /etc/modules-load.d)" "$(host_path /etc/udev/rules.d)"
  printf 'kvm_pvm\n' > "$(host_path /etc/modules-load.d/kvm-pvm.conf)"
  printf 'KERNEL=="kvm", MODE="0666"\n' > "$(host_path /etc/udev/rules.d/99-kvm.rules)"
  host_run /bin/sh -s < "${SCRIPT_DIR}/cubestor-nvme-udev.sh" || log "WARNING: failed to configure Cubestor NVMe udev rules"
}

reboot_count_name() {
  base_name="$1"
  if [ -z "${TARGET_KERNEL_RELEASE:-}" ]; then
    printf '%s\n' "$base_name"
    return 0
  fi
  safe_release="$(printf '%s' "$TARGET_KERNEL_RELEASE" | tr -c 'A-Za-z0-9._-' '_')"
  printf '%s-%s\n' "$base_name" "$safe_release"
}

clear_reboot_counts() {
  rm -f "$(host_path "$STATE_DIR/reboot-count")" \
    "$(host_path "$STATE_DIR/boot-args-reboot-count")"
  # Drop release-scoped counters from an earlier failed upgrade. IfAbsent fast
  # path has no TARGET_KERNEL_RELEASE, so a suffix-only cleanup would leave
  # reboot-count-<release> and the next Always attempt would fail immediately.
  rm -f "$(host_path "$STATE_DIR")"/reboot-count-* \
    "$(host_path "$STATE_DIR")"/boot-args-reboot-count-*
}

request_reboot_or_fail() {
  count_name="$(reboot_count_name "${1:-reboot-count}")"
  not_ready_message="${2:-PVM kernel installed but host is not running it yet}"
  count_file="$(host_path "$STATE_DIR/${count_name}")"
  count="0"
  [ -f "$count_file" ] && count="$(cat "$count_file" || echo 0)"
  if [ "$REBOOT_ENABLED" = "true" ] && [ "$count" -lt "$REBOOT_MAX_COUNT" ]; then
    count=$((count + 1))
    echo "$count" > "$count_file"
    lease_time > "$(host_path "$STATE_DIR/reboot-requested")"
    log "rebooting host ${NODE_NAME}; reboot-count=${count}/${REBOOT_MAX_COUNT} file=${count_name}"
    host_sh "if command -v systemctl >/dev/null 2>&1; then systemctl reboot; else reboot; fi" || true
    # The reboot command either succeeds (host goes down within a minute or
    # two) or fails (in which case waiting any longer will not help). Sleep
    # briefly so the init container exits with a clear failure signal after
    # the reboot request has had time to take effect, letting the per-node
    # StatefulSet restart the init. The prior 1 hour sleep pinned the pod
    # in Init state and hid the underlying reboot failure from operators.
    sleep "${REBOOT_WAIT_SECONDS:-120}"
    exit 1
  fi

  fail "${not_ready_message}; reboot_enabled=${REBOOT_ENABLED}, reboot_count=${count}/${REBOOT_MAX_COUNT}, missing_boot_args=$(node_prep_missing_boot_args), current_kernel=${current_kernel:-unknown}, desired_pattern=${DESIRED_KERNEL_PATTERN}"
}

require_maintenance_taint_for_existing_pvm() {
  reason="$1"
  startup_gate_active \
    || fail "refusing to ${reason} on ${NODE_NAME} with startupGate disabled"
  startup_gate_require_kubectl
  if ! startup_gate_has_maintenance_taint; then
    fail "refusing to ${reason} on ${NODE_NAME} without maintenance taint; isolate the node and run: kubectl taint node ${NODE_NAME} ${STARTUP_GATE_TAINT_KEY}=maintenance:${STARTUP_GATE_TAINT_EFFECT} --overwrite"
  fi
  log "maintenance taint verified on ${NODE_NAME}; proceeding to ${reason}"
}

current_kernel="$(uname -r || true)"
log "current kernel: ${current_kernel} (upgradePolicy=${UPGRADE_POLICY})"
running_pvm=0
if printf '%s' "$current_kernel" | grep -q "$DESIRED_KERNEL_PATTERN"; then
  running_pvm=1
fi

TARGET_KERNEL_RELEASE=""
package_matches=1

# Under IfAbsent (default), a node already running any PVM kernel matching
# DESIRED_KERNEL_PATTERN is kept as-is without staging/downloading packages,
# draining pods, modifying GRUB, or rebooting.
if [ "$UPGRADE_POLICY" = "IfAbsent" ] && [ "$running_pvm" -eq 1 ]; then
  if node_prep_kernel_ready; then
    log "PVM kernel ${current_kernel} already running (upgradePolicy=IfAbsent; fast path, no lease)"
    write_pvm_host_ready || fail "failed to write fingerprint pvm-host-ready"
    pvm_host_fingerprint_matches_file || fail "pvm-host-ready verification failed"
    clear_startup_gate_taint
    clear_reboot_counts
    release_lease
    exit 0
  fi
  log "PVM kernel is running but required boot args are missing: $(node_prep_missing_boot_args)"
  TARGET_KERNEL_RELEASE="$current_kernel"
  require_maintenance_taint_for_existing_pvm "change PVM boot args"
  ensure_startup_gate_taint
  drain_startup_gate_dependents
  invalidate_pvm_gate_sentinels
  acquire_lease
  configure_bootloader
  request_reboot_or_fail boot-args-reboot-count "PVM kernel boot args configured but host is not running with required boot args yet"
fi

stage_packages
if ! TARGET_KERNEL_RELEASE="$(read_target_release)"; then
  exit 1
fi
if [ -n "$TARGET_KERNEL_RELEASE" ]; then
  log "expected kernel from packaged artifact: ${TARGET_KERNEL_RELEASE}"
  [ "$current_kernel" = "$TARGET_KERNEL_RELEASE" ] || package_matches=0
fi

# Fail before drain, install, or reboot when the packaged release cannot satisfy
# the configured pattern. helm --reuse-values keeps a previous chart default
# such as pvm.host, which does not match an *.cubesandbox.oc9.* RPM release.
if [ -n "$TARGET_KERNEL_RELEASE" ] && [ -n "$DESIRED_KERNEL_PATTERN" ] \
  && ! printf '%s' "$TARGET_KERNEL_RELEASE" | grep -q "$DESIRED_KERNEL_PATTERN"; then
  fail "packaged kernel ${TARGET_KERNEL_RELEASE} does not match DESIRED_KERNEL_PATTERN=${DESIRED_KERNEL_PATTERN}; update bootstrap.pvmHostKernel.desiredKernelPattern before upgrading (helm --reuse-values keeps the previous chart default)"
fi

# Fast path: live kernel matches the pattern and, when a package is staged,
# the exact release that package delivers.
if node_prep_kernel_ready && [ "$package_matches" -eq 1 ]; then
  log "PVM kernel check passed (fast path; no lease)"
  write_pvm_host_ready || fail "failed to write fingerprint pvm-host-ready"
  pvm_host_fingerprint_matches_file || fail "pvm-host-ready verification failed"
  clear_startup_gate_taint
  clear_reboot_counts
  release_lease
  exit 0
fi

if [ "$running_pvm" -eq 1 ] && [ "$package_matches" -eq 1 ]; then
  log "PVM kernel is running but required boot args are missing: $(node_prep_missing_boot_args)"
  if [ -z "$TARGET_KERNEL_RELEASE" ]; then
    TARGET_KERNEL_RELEASE="$current_kernel"
  fi
  require_maintenance_taint_for_existing_pvm "change PVM boot args"
  ensure_startup_gate_taint
  drain_startup_gate_dependents
  invalidate_pvm_gate_sentinels
  acquire_lease
  configure_bootloader
  request_reboot_or_fail boot-args-reboot-count "PVM kernel boot args configured but host is not running with required boot args yet"
fi

if [ "$running_pvm" -eq 1 ]; then
  require_maintenance_taint_for_existing_pvm "upgrade existing PVM kernel (${current_kernel} -> ${TARGET_KERNEL_RELEASE})"
fi

# First-time install on a node that already runs cube-node is unsupported
# (sandbox templates use different guest kernels and bootstrap would reboot
# the active node). startupGate off has no pod-list RBAC; the operator gate
# covers that case.
if [ "$running_pvm" -eq 0 ] && startup_gate_active; then
  startup_gate_require_kubectl
  if startup_gate_has_cube_node_pod; then
    fail "refusing to install PVM kernel and reboot existing non-PVM compute node ${NODE_NAME} (cube-node pod present): in-place conversion is unsupported; remove cube.tencent.com/allow-pvm-bootstrap if applied by mistake, or migrate sandboxes, retire the node, reinstall the OS, and rejoin with both cube-node=true and allow-pvm-bootstrap=true"
  fi
fi

ensure_startup_gate_taint
drain_startup_gate_dependents
invalidate_pvm_gate_sentinels
acquire_lease
install_kernel
configure_bootloader
request_reboot_or_fail reboot-count "PVM kernel installed but host is not running it yet"
