#!/bin/sh
set -eu

log() { printf '[pvm-host-bootstrap] %s\n' "$*"; }
fail() { printf '[pvm-host-bootstrap] ERROR: %s\n' "$*" >&2; exit 1; }

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname "$0")" && pwd)"
# node-prep-lib.sh defaults PVM_ENABLED to 0 at source time. This bootstrap
# always manages a PVM host unless the chart explicitly sets PVM_ENABLED=0,
# so establish the default before the library is sourced.
PVM_ENABLED="${PVM_ENABLED:-1}"
export PVM_ENABLED
# shellcheck disable=SC1091
. "${SCRIPT_DIR}/node-prep-lib.sh"
# shellcheck disable=SC1091
. "${SCRIPT_DIR}/pvm-startup-gate-lib.sh"

# HOST_ROOT is used only by host_path() and node-prep-lib.sh to read/write
# $STATE_DIR sentinel and counter files. Host commands enter PID 1's mount
# namespace directly via nsenter --mount instead of chrooting into $HOST_ROOT.
HOST_ROOT="${HOST_ROOT:-/host}"
STATE_DIR="${STATE_DIR:-/var/lib/cube-node-bootstrap}"
# Match the PVM RPM and DEB release suffixes without accepting unrelated
# CubeSandbox kernels (for example a guest or bare-metal build).
DESIRED_KERNEL_PATTERN="${DESIRED_KERNEL_PATTERN:-cubesandbox\.\(oc9\|pvm\.host\)}"
# RPM_PATH is the kernel-core package. Install it with the matching kernel
# meta-package, modules, devel, and headers packages.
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

HOST_SAFE_PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
LEASE_HELD=0
REBOOT_INITIATED=0
HOST_STAGE_DIR=""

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
validate_kver() {
  case "$1" in
    ""|-*|*/*|*..*|*[!A-Za-z0-9._+-]*)
      fail "unsafe kernel release string: $1"
      ;;
  esac
}
validate_boot_args() {
  case "$KERNEL_BOOT_ARGS" in
    *"
"*)
      fail "invalid KERNEL_BOOT_ARGS: contains newline"
      ;;
    *[!A-Za-z0-9._=:/,\ +-]*)
      fail "invalid KERNEL_BOOT_ARGS: ${KERNEL_BOOT_ARGS}"
      ;;
  esac
}
host_sh() {
  # SECURITY: host_sh is for constant/literal host shell commands only; for any
  # parameterized script pass values as positional arguments via
  # `host_run /bin/sh -eu -c '...' _ "$arg"`. Entering PID 1's mount namespace
  # (instead of chrooting into $HOST_ROOT) ensures /proc, /sys, /dev, /run, and
  # separate /boot or /boot/efi mounts are visible to kernel-install, depmod,
  # dracut, and grubby. Running under `env -i` with an explicit allowlist
  # unsets `container` (avoiding false container detection inside host tools),
  # includes /usr/sbin:/sbin in PATH, sets DEBIAN_FRONTEND=noninteractive, and
  # prevents container environment variables from leaking into host root tools.
  nsenter --target 1 --mount --uts --ipc --net --pid -- \
    env -i \
      PATH="$HOST_SAFE_PATH" \
      HOME=/root \
      LANG=C \
      LC_ALL=C \
      DEBIAN_FRONTEND=noninteractive \
      /bin/sh -c "$*"
}
host_run() {
  # Exec argv inside PID 1's host namespaces (including --mount) with a
  # sanitized environment allowlist (`env -i`). Preferred entry point both for
  # direct argv execution and for parameterized `/bin/sh -eu -c '...' _ "$arg"`
  # blocks so operator-supplied values never undergo host shell expansion.
  nsenter --target 1 --mount --uts --ipc --net --pid -- \
    env -i \
      PATH="$HOST_SAFE_PATH" \
      HOME=/root \
      LANG=C \
      LC_ALL=C \
      DEBIAN_FRONTEND=noninteractive \
      "$@"
}

release_lease() {
  LEASE_HELD=0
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

cleanup_host_stage_dir() {
  if [ -n "${HOST_STAGE_DIR:-}" ]; then
    host_run rm -rf -- "$HOST_STAGE_DIR" >/dev/null 2>&1 || true
    HOST_STAGE_DIR=""
  fi
}

cleanup_on_exit() {
  cleanup_host_stage_dir
  if [ "${LEASE_HELD:-0}" -eq 1 ] && [ "${REBOOT_INITIATED:-0}" -ne 1 ]; then
    release_lease || true
  fi
}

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
        LEASE_HELD=1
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

# Shared POSIX sh helpers embedded into host-side scripts executed via host_run.
HOST_KERNEL_HELPERS='
find_initramfs() {
  _ver="$1"
  for _cand in \
    "/boot/initramfs-${_ver}.img" \
    "/boot/initrd.img-${_ver}" \
    "/boot/initrd-${_ver}"; do
    if [ -s "$_cand" ]; then
      printf "%s\n" "$_cand"
      return 0
    fi
  done
  return 1
}
'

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
    DEVEL_RPM_URL="$(require_derived_url "$DEVEL_RPM_URL" kernel-devel)" || exit 1
    HEADERS_RPM_URL="$(require_derived_url "$HEADERS_RPM_URL" kernel-headers)" || exit 1
    download_package "$RPM_URL" "$RPM_PATH" "kernel-core rpm"
    download_package "$META_RPM_URL" "$META_RPM_PATH" "kernel meta rpm"
    download_package "$MODULES_RPM_URL" "$MODULES_RPM_PATH" "kernel-modules rpm"
    download_package "$DEVEL_RPM_URL" "$DEVEL_RPM_PATH" "kernel-devel rpm"
    download_package "$HEADERS_RPM_URL" "$HEADERS_RPM_PATH" "kernel-headers rpm"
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

# Detect host package manager using distro DB first so a Debian/Ubuntu host
# that happens to have `rpm` installed still selects the DEB package.
host_uses_rpm() {
  host_sh 'command -v rpm >/dev/null 2>&1 && [ ! -f /var/lib/dpkg/status ]'
}

host_uses_deb() {
  host_sh 'command -v dpkg >/dev/null 2>&1'
}

rpm_kernel_release_from_file() {
  rpm_file="$1"
  host_run /bin/sh -eu -c '
    umask 077
    base="/var/tmp"
    [ -d "$base" ] && [ -w "$base" ] || base="/tmp"
    tmpdir="$(mktemp -d "${base}/cube-pvm-host-query.XXXXXX")"
    cleanup() { rm -rf -- "$tmpdir"; }
    trap cleanup EXIT
    trap "exit 130" INT
    trap "exit 143" TERM
    pkg="${tmpdir}/query.rpm"
    cat > "$pkg"
    rpm -qp --qf "%{VERSION}-%{RELEASE}.%{ARCH}\n" "$pkg" </dev/null
  ' < "$rpm_file"
}

# Print the release of the staged package. Fail when a package file is present
# but its release cannot be read; an empty result is only valid when no package
# of the active format is staged.
read_target_release() {
  if [ -n "$RPM_PATH" ] && [ -f "$RPM_PATH" ] && host_uses_rpm; then
    release="$(rpm_kernel_release_from_file "$RPM_PATH" || true)"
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

create_host_stage_dir() {
  HOST_STAGE_DIR="$(host_run /bin/sh -eu -c '
    umask 077
    base="/var/tmp"
    [ -d "$base" ] && [ -w "$base" ] || base="/tmp"
    mktemp -d "${base}/cube-pvm-host-kernel.XXXXXX"
  ')"
  [ -n "$HOST_STAGE_DIR" ] || fail "failed to create staging directory on host"
}

stream_file_to_host_stage() {
  src="$1"
  dest_name="$2"
  label="$3"
  [ -f "$src" ] || fail "required ${label} not found: ${src}"
  host_run /bin/sh -eu -c 'umask 077; cat > "$1/$2"' _ "$HOST_STAGE_DIR" "$dest_name" < "$src"
}

install_kernel() {
  if [ -n "$RPM_PATH" ] && [ -f "$RPM_PATH" ] && host_uses_rpm; then
    for req_rpm in "$RPM_PATH" "$META_RPM_PATH" "$MODULES_RPM_PATH" "$DEVEL_RPM_PATH" "$HEADERS_RPM_PATH"; do
      [ -f "$req_rpm" ] || fail "required RPM not found: ${req_rpm}"
    done
    if [ -z "${TARGET_KERNEL_RELEASE:-}" ]; then
      TARGET_KERNEL_RELEASE="$(rpm_kernel_release_from_file "$RPM_PATH" || true)"
    fi
    [ -n "$TARGET_KERNEL_RELEASE" ] || fail "failed to read kernel release from ${RPM_PATH}"
    validate_kver "$TARGET_KERNEL_RELEASE"
    log "installing PVM host kernel release ${TARGET_KERNEL_RELEASE}"
    create_host_stage_dir
    stream_file_to_host_stage "$RPM_PATH" cube-pvm-host-kernel.rpm RPM
    stream_file_to_host_stage "$META_RPM_PATH" cube-pvm-host-kernel-meta.rpm RPM
    stream_file_to_host_stage "$MODULES_RPM_PATH" cube-pvm-host-kernel-modules.rpm RPM
    stream_file_to_host_stage "$DEVEL_RPM_PATH" cube-pvm-host-kernel-devel.rpm RPM
    stream_file_to_host_stage "$HEADERS_RPM_PATH" cube-pvm-host-kernel-headers.rpm RPM
    # dnf honors installonly and keeps the previous kernel. Without dnf, -i
    # installs the installonly set and -U replaces only kernel-headers.
    host_run /bin/sh -eu -c '
      stage="$1"
      core_file="${stage}/cube-pvm-host-kernel.rpm"
      meta_file="${stage}/cube-pvm-host-kernel-meta.rpm"
      modules_file="${stage}/cube-pvm-host-kernel-modules.rpm"
      devel_file="${stage}/cube-pvm-host-kernel-devel.rpm"
      headers_file="${stage}/cube-pvm-host-kernel-headers.rpm"
      if command -v dnf >/dev/null 2>&1; then
        dnf install -y --nogpgcheck --disablerepo="*" --setopt=installonly_limit=3 \
          "$core_file" "$meta_file" "$modules_file" "$devel_file" "$headers_file"
      else
        rpm -ivh --oldpackage --replacepkgs "$core_file" "$meta_file" "$modules_file" "$devel_file"
        rpm -Uvh --oldpackage --replacepkgs "$headers_file"
      fi
    ' _ "$HOST_STAGE_DIR"
    cleanup_host_stage_dir
  elif [ -n "$DEB_PATH" ] && [ -f "$DEB_PATH" ] && host_uses_deb; then
    log "installing PVM host kernel deb from ${DEB_PATH}"
    if [ -z "${TARGET_KERNEL_RELEASE:-}" ]; then
      TARGET_KERNEL_RELEASE="$(dpkg-deb -f "$DEB_PATH" Package 2>/dev/null | sed 's/^linux-image-//' || true)"
    fi
    [ -n "$TARGET_KERNEL_RELEASE" ] || fail "failed to determine kernel release from ${DEB_PATH}"
    validate_kver "$TARGET_KERNEL_RELEASE"
    create_host_stage_dir
    stream_file_to_host_stage "$DEB_PATH" cube-pvm-host-kernel.deb DEB
    host_run /bin/sh -eu -c '
      dpkg -i --force-confold "$1/cube-pvm-host-kernel.deb"
    ' _ "$HOST_STAGE_DIR"
    cleanup_host_stage_dir
  else
    fail "no matching PVM host kernel package/tool found: rpm=${RPM_PATH}, deb=${DEB_PATH}"
  fi
  echo "installed" > "$(host_path "$STATE_DIR/pvm-kernel-installed")"
}

# Verify that vmlinuz, modules.dep, and initramfs exist and are non-empty for
# TARGET_KERNEL_RELEASE, regenerating missing depmod/initramfs artifacts if a
# distro's kernel-install hook silently skipped them (for example on non-BLS
# hosts). Fail closed before reboot if any required boot artifact is missing.
ensure_kernel_artifacts() {
  [ -n "${TARGET_KERNEL_RELEASE:-}" ] || fail "target kernel release is unknown"
  validate_kver "$TARGET_KERNEL_RELEASE"
  log "verifying kernel image, modules.dep, and initramfs for ${TARGET_KERNEL_RELEASE}"
  host_run /bin/sh -eu -c "${HOST_KERNEL_HELPERS}"'
    kver="$1"
    pvm_kernel="/boot/vmlinuz-${kver}"

    if [ ! -s "$pvm_kernel" ] && [ -s "/lib/modules/${kver}/vmlinuz" ]; then
      cp -L "/lib/modules/${kver}/vmlinuz" "$pvm_kernel"
      chmod 0644 "$pvm_kernel" 2>/dev/null || true
    fi
    if [ ! -s "$pvm_kernel" ]; then
      printf "[pvm-host-bootstrap] ERROR: kernel image %s is missing or empty\n" "$pvm_kernel" >&2
      exit 1
    fi

    if [ ! -d "/lib/modules/${kver}" ]; then
      printf "[pvm-host-bootstrap] ERROR: /lib/modules/%s directory is missing\n" "$kver" >&2
      exit 1
    fi

    depmod_ran=0
    if [ ! -s "/lib/modules/${kver}/modules.dep" ]; then
      printf "[pvm-host-bootstrap] generating modules.dep for %s via depmod -a\n" "$kver"
      depmod -a "$kver"
      depmod_ran=1
    fi
    if [ ! -s "/lib/modules/${kver}/modules.dep" ]; then
      printf "[pvm-host-bootstrap] ERROR: /lib/modules/%s/modules.dep is missing or empty after depmod\n" "$kver" >&2
      exit 1
    fi

    initramfs="$(find_initramfs "$kver" || true)"
    # Always regenerate initramfs when depmod just created modules.dep: an
    # initramfs built before modules.dep existed may lack required drivers.
    # Debian/Ubuntu GRUB discovers initrd.img-* from update-initramfs. Prefer
    # that tool when dpkg is present so a co-installed dracut does not leave
    # an initramfs-*.img that update-grub will not reference.
    if [ -z "$initramfs" ] || [ "$depmod_ran" -eq 1 ]; then
      _initramfs_tool=""
      if [ -f /var/lib/dpkg/status ] && command -v update-initramfs >/dev/null 2>&1; then
        _initramfs_tool=update-initramfs
      elif command -v dracut >/dev/null 2>&1; then
        _initramfs_tool=dracut
      elif command -v update-initramfs >/dev/null 2>&1; then
        _initramfs_tool=update-initramfs
      elif command -v mkinitrd >/dev/null 2>&1; then
        _initramfs_tool=mkinitrd
      else
        printf "[pvm-host-bootstrap] ERROR: no initramfs generator (dracut, update-initramfs, mkinitrd) found on host\n" >&2
        exit 1
      fi
      case "$_initramfs_tool" in
        dracut)
          printf "[pvm-host-bootstrap] generating /boot/initramfs-%s.img via dracut\n" "$kver"
          dracut -f "/boot/initramfs-${kver}.img" "$kver"
          ;;
        update-initramfs)
          printf "[pvm-host-bootstrap] generating initrd for %s via update-initramfs\n" "$kver"
          if [ -e "/boot/initrd.img-${kver}" ] && [ ! -s "/boot/initrd.img-${kver}" ]; then
            rm -f "/boot/initrd.img-${kver}"
          fi
          if [ -s "/boot/initrd.img-${kver}" ]; then
            update-initramfs -u -k "$kver"
          else
            update-initramfs -c -k "$kver"
          fi
          ;;
        mkinitrd)
          printf "[pvm-host-bootstrap] generating /boot/initramfs-%s.img via mkinitrd\n" "$kver"
          mkinitrd -f "/boot/initramfs-${kver}.img" "$kver"
          ;;
      esac
      initramfs="$(find_initramfs "$kver" || true)"
    fi

    if [ -z "$initramfs" ]; then
      printf "[pvm-host-bootstrap] ERROR: initramfs for %s is missing or empty under /boot\n" "$kver" >&2
      exit 1
    fi
  ' _ "$TARGET_KERNEL_RELEASE"
}

configure_bootloader() {
  [ -n "${TARGET_KERNEL_RELEASE:-}" ] || fail "target kernel release is unknown"
  validate_kver "$TARGET_KERNEL_RELEASE"
  validate_boot_args
  log "configuring bootloader for kernel ${TARGET_KERNEL_RELEASE}"
  host_run /bin/sh -eu -c "${HOST_KERNEL_HELPERS}"'
    kver="$1"
    boot_args="$2"
    pvm_kernel="/boot/vmlinuz-${kver}"

    if [ ! -s "$pvm_kernel" ]; then
      printf "[pvm-host-bootstrap] ERROR: kernel image %s is missing or empty\n" "$pvm_kernel" >&2
      exit 1
    fi

    initramfs="$(find_initramfs "$kver" || true)"
    initramfs_base="${initramfs##*/}"
    sq="$(printf "\047")"

    has_expected_initrd() {
      _info="$1"
      _expected="$2"
      _stripped="${_expected#/boot}"
      _found=1
      while IFS= read -r _line; do
        case "$_line" in
          initrd=*)
            _val="${_line#initrd=}"
            _val="${_val#\"}"
            _val="${_val%\"}"
            _val="${_val#"$sq"}"
            _val="${_val%"$sq"}"
            for _tok in $_val; do
              if [ "$_tok" = "$_expected" ] || { [ -n "$_stripped" ] && [ "$_tok" = "$_stripped" ]; }; then
                _found=0
                break
              fi
            done
            ;;
        esac
        [ "$_found" -eq 0 ] && break
      done <<EOF_INFO
$_info
EOF_INFO
      return "$_found"
    }

    has_expected_args() {
      _info="$1"
      _want="$2"
      [ -n "$_want" ] || return 0
      _args_line=""
      while IFS= read -r _line; do
        case "$_line" in
          args=*)
            _args_line="${_line#args=}"
            _args_line="${_args_line#\"}"
            _args_line="${_args_line%\"}"
            _args_line="${_args_line#"$sq"}"
            _args_line="${_args_line%"$sq"}"
            break
            ;;
        esac
      done <<EOF_INFO
$_info
EOF_INFO
      for _arg in $_want; do
        case " ${_args_line} " in
          *" ${_arg} "*) ;;
          *) return 1 ;;
        esac
      done
      return 0
    }

    extract_grub_title() {
      _rest="$1"
      _rest="${_rest#"${_rest%%[! 	]*}"}"
      case "$_rest" in
        "${sq}"*)
          _rest="${_rest#"$sq"}"
          printf "%s" "${_rest%%"$sq"*}"
          ;;
        "\""*)
          _rest="${_rest#\"}"
          printf "%s" "${_rest%%\"*}"
          ;;
      esac
    }

    # Scan grub.cfg for the first non-recovery menuentry loading vmlinuz-${kver}.
    # Sets PARSED_GRUB_ENTRY, PARSED_HAS_INITRD, and PARSED_HAS_ARGS.
    scan_grub_cfg() {
      _cfg="$1"
      PARSED_GRUB_ENTRY=""
      PARSED_HAS_INITRD=0
      PARSED_HAS_ARGS=0
      [ -s "$_cfg" ] || return 1

      _cur_sub=""
      _in_sub=0
      _cur_entry=""
      _in_entry=0
      _match_kver=0
      _match_initrd=0
      _match_args=0

      while IFS= read -r _raw || [ -n "$_raw" ]; do
        _trimmed="${_raw#"${_raw%%[! 	]*}"}"
        case "$_trimmed" in
          submenu" "*|submenu"	"*)
            _cur_sub="$(extract_grub_title "${_trimmed#submenu}")"
            _in_sub=1
            ;;
          menuentry" "*|menuentry"	"*)
            _cur_entry="$(extract_grub_title "${_trimmed#menuentry}")"
            _in_entry=1
            _match_kver=0
            _match_initrd=0
            _match_args=0
            ;;
          linux" "*|linux"	"*|linuxefi" "*|linuxefi"	"*|linux16" "*|linux16"	"*)
            if [ "$_in_entry" -eq 1 ]; then
              case " ${_trimmed} " in
                *"/vmlinuz-${kver} "*|*" vmlinuz-${kver} "*)
                  case "$_cur_entry" in
                    *"(recovery mode)"*|*"(rescue)"*) ;;
                    *)
                      _match_kver=1
                      _match_args=1
                      for _arg in $boot_args; do
                        case " ${_trimmed} " in
                          *" ${_arg} "*) ;;
                          *) _match_args=0; break ;;
                        esac
                      done
                      ;;
                  esac
                  ;;
              esac
            fi
            ;;
          initrd" "*|initrd"	"*|initrdefi" "*|initrdefi"	"*|initrd16" "*|initrd16"	"*)
            if [ "$_in_entry" -eq 1 ] && [ -n "$initramfs_base" ]; then
              case " ${_trimmed} " in
                *"/${initramfs_base} "*|*" ${initramfs_base} "*)
                  _match_initrd=1
                  ;;
              esac
            fi
            ;;
          "}"|"}"" "*|"}""	"*)
            if [ "$_in_entry" -eq 1 ]; then
              if [ "$_match_kver" -eq 1 ]; then
                if [ "$_in_sub" -eq 1 ] && [ -n "$_cur_sub" ]; then
                  PARSED_GRUB_ENTRY="${_cur_sub}>${_cur_entry}"
                else
                  PARSED_GRUB_ENTRY="${_cur_entry}"
                fi
                PARSED_HAS_INITRD="$_match_initrd"
                PARSED_HAS_ARGS="$_match_args"
                return 0
              fi
              _in_entry=0
              _cur_entry=""
            elif [ "$_in_sub" -eq 1 ]; then
              _in_sub=0
              _cur_sub=""
            fi
            ;;
        esac
      done < "$_cfg"
      return 1
    }

    append_missing_tokens() {
      _cur="$1"
      _add="$2"
      _out="$_cur"
      for _tok in $_add; do
        case " ${_out} " in
          *" ${_tok} "*) ;;
          *) _out="${_out:+${_out} }${_tok}" ;;
        esac
      done
      printf "%s" "$_out"
    }

    sh_single_quote() {
      _q="$1"
      _res=""
      while :; do
        case "$_q" in
          *"${sq}"*)
            _res="${_res}${_q%%"$sq"*}${sq}\\${sq}${sq}"
            _q="${_q#*"$sq"}"
            ;;
          *)
            _res="${_res}${_q}"
            break
            ;;
        esac
      done
      printf "%s%s%s" "$sq" "$_res" "$sq"
    }

    update_etc_default_grub() {
      _def_entry="$1"
      _args="$2"
      [ -f /etc/default/grub ] || return 0
      _tmp="$(mktemp /etc/default/grub.cube.XXXXXX)" || exit 1
      if ! {
        _saw_default=0
        _saw_cmdline=0
        while IFS= read -r _line || [ -n "$_line" ]; do
          case "$_line" in
            GRUB_DEFAULT=*)
              if [ -n "$_def_entry" ]; then
                printf "GRUB_DEFAULT=%s\n" "$(sh_single_quote "$_def_entry")"
              else
                printf "%s\n" "$_line"
              fi
              _saw_default=1
              ;;
            GRUB_CMDLINE_LINUX=*)
              if [ -n "$_args" ]; then
                _val="${_line#GRUB_CMDLINE_LINUX=}"
                _val="${_val#\"}"
                _val="${_val%\"}"
                _val="${_val#"$sq"}"
                _val="${_val%"$sq"}"
                _merged="$(append_missing_tokens "$_val" "$_args")"
                printf "GRUB_CMDLINE_LINUX=\"%s\"\n" "$_merged"
              else
                printf "%s\n" "$_line"
              fi
              _saw_cmdline=1
              ;;
            *)
              printf "%s\n" "$_line"
              ;;
          esac
        done < /etc/default/grub
        if [ -n "$_def_entry" ] && [ "$_saw_default" -eq 0 ]; then
          printf "GRUB_DEFAULT=%s\n" "$(sh_single_quote "$_def_entry")"
        fi
        if [ -n "$_args" ] && [ "$_saw_cmdline" -eq 0 ]; then
          printf "GRUB_CMDLINE_LINUX=\"%s\"\n" "$_args"
        fi
      } > "$_tmp"; then
        rm -f "$_tmp"
        exit 1
      fi
      chmod 0644 "$_tmp" || { rm -f "$_tmp"; exit 1; }
      mv -f "$_tmp" /etc/default/grub
    }

    write_grub_dropin() {
      _def_entry="$1"
      _args="$2"
      [ -d /etc/default/grub.d ] || return 0
      _dropin="/etc/default/grub.d/99-cubesandbox-pvm.cfg"
      _tmp="$(mktemp "${_dropin}.XXXXXX")" || exit 1
      if ! {
        printf "# Managed by CubeSandbox pvm-host-bootstrap\n"
        if [ -n "$_def_entry" ]; then
          printf "GRUB_DEFAULT=%s\n" "$(sh_single_quote "$_def_entry")"
        fi
        if [ -n "$_args" ]; then
          printf "for _cube_arg in %s; do\n" "$_args"
          printf "  case \" \${GRUB_CMDLINE_LINUX:-} \" in\n"
          printf "    *\" \${_cube_arg} \"*) ;;\n"
          printf "    *) GRUB_CMDLINE_LINUX=\"\${GRUB_CMDLINE_LINUX:+\${GRUB_CMDLINE_LINUX} }\${_cube_arg}\" ;;\n"
          printf "  esac\n"
          printf "done\n"
        fi
      } > "$_tmp"; then
        rm -f "$_tmp"
        exit 1
      fi
      chmod 0644 "$_tmp" || { rm -f "$_tmp"; exit 1; }
      mv -f "$_tmp" "$_dropin"
    }

    fallback_grub_entry() {
      _distro="Ubuntu"
      if [ -f /etc/os-release ]; then
        while IFS= read -r _line; do
          case "$_line" in
            NAME=*)
              _distro="${_line#NAME=}"
              _distro="${_distro#\"}"
              _distro="${_distro%\"}"
              _distro="${_distro#"$sq"}"
              _distro="${_distro%"$sq"}"
              break
              ;;
          esac
        done < /etc/os-release
      fi
      printf "Advanced options for %s>%s, with Linux %s" "$_distro" "$_distro" "$kver"
    }

    if command -v grubby >/dev/null 2>&1; then
      entry_info="$(grubby --info="$pvm_kernel" 2>/dev/null || true)"
      if ! printf "%s\n" "$entry_info" | grep -q "^kernel="; then
        if [ -z "$initramfs" ]; then
          printf "[pvm-host-bootstrap] ERROR: initramfs for %s is missing or empty under /boot\n" "$kver" >&2
          exit 1
        fi
        # Add without --make-default first so the default entry is only switched
        # once initrd and required boot args are verified.
        if [ -n "$boot_args" ]; then
          grubby --add-kernel="$pvm_kernel" --initrd="$initramfs" --args="$boot_args" --copy-default --title="CubeSandbox PVM (${kver})"
        else
          grubby --add-kernel="$pvm_kernel" --initrd="$initramfs" --copy-default --title="CubeSandbox PVM (${kver})"
        fi
      else
        if [ -n "$initramfs" ] && ! has_expected_initrd "$entry_info" "$initramfs"; then
          grubby --update-kernel="$pvm_kernel" --initrd="$initramfs"
          entry_info="$(grubby --info="$pvm_kernel" 2>/dev/null || true)"
          # grubby-bls implements --update-kernel --initrd via sed replacement
          # and silently no-ops when the BLS entry has no initrd line. Recreate
          # the entry so the initrd line is written cleanly.
          if ! has_expected_initrd "$entry_info" "$initramfs"; then
            grubby --remove-kernel="$pvm_kernel"
            if [ -n "$boot_args" ]; then
              grubby --add-kernel="$pvm_kernel" --initrd="$initramfs" --args="$boot_args" --copy-default --title="CubeSandbox PVM (${kver})"
            else
              grubby --add-kernel="$pvm_kernel" --initrd="$initramfs" --copy-default --title="CubeSandbox PVM (${kver})"
            fi
          fi
        fi
        entry_info="$(grubby --info="$pvm_kernel" 2>/dev/null || true)"
        if [ -n "$boot_args" ] && ! has_expected_args "$entry_info" "$boot_args"; then
          grubby --update-kernel="$pvm_kernel" --args="$boot_args"
        fi
      fi

      entry_info="$(grubby --info="$pvm_kernel" 2>/dev/null || true)"
      if ! printf "%s\n" "$entry_info" | grep -q "^kernel="; then
        printf "[pvm-host-bootstrap] ERROR: grubby entry missing for %s after configuration\n" "$pvm_kernel" >&2
        exit 1
      fi
      if [ -n "$initramfs" ] && ! has_expected_initrd "$entry_info" "$initramfs"; then
        printf "[pvm-host-bootstrap] ERROR: grubby entry for %s is missing expected initrd %s\n" "$pvm_kernel" "$initramfs" >&2
        exit 1
      fi
      if [ -n "$boot_args" ] && ! has_expected_args "$entry_info" "$boot_args"; then
        printf "[pvm-host-bootstrap] ERROR: grubby entry for %s is missing required boot args: %s\n" "$pvm_kernel" "$boot_args" >&2
        exit 1
      fi

      grubby --set-default "$pvm_kernel"

      # On separate /boot partitions grubby --default-kernel may report
      # /vmlinuz-<kver> relative to /boot instead of /boot/vmlinuz-<kver>.
      default_kernel="$(grubby --default-kernel 2>/dev/null || true)"
      case "$default_kernel" in
        "$pvm_kernel"|"/vmlinuz-${kver}") ;;
        *)
          printf "[pvm-host-bootstrap] ERROR: grubby default kernel mismatch: expected %s, got %s\n" "$pvm_kernel" "${default_kernel:-<empty>}" >&2
          exit 1
          ;;
      esac
    elif command -v update-grub >/dev/null 2>&1 \
      || command -v grub-mkconfig >/dev/null 2>&1 \
      || command -v grub2-mkconfig >/dev/null 2>&1; then
      if [ -z "$initramfs" ]; then
        printf "[pvm-host-bootstrap] ERROR: initramfs for %s is missing or empty under /boot\n" "$kver" >&2
        exit 1
      fi
      grub_cfg="/boot/grub/grub.cfg"
      run_grub_gen() {
        if command -v update-grub >/dev/null 2>&1; then
          update-grub
        elif command -v grub-mkconfig >/dev/null 2>&1; then
          grub-mkconfig -o "$grub_cfg"
        else
          grub2-mkconfig -o "$grub_cfg"
        fi
      }
      if ! command -v update-grub >/dev/null 2>&1 && ! command -v grub-mkconfig >/dev/null 2>&1; then
        if [ -d /sys/firmware/efi ] && [ -e /etc/grub2-efi.cfg ]; then
          grub_cfg="$(readlink -f /etc/grub2-efi.cfg 2>/dev/null || printf "%s" /etc/grub2-efi.cfg)"
        elif [ -e /etc/grub2.cfg ]; then
          grub_cfg="$(readlink -f /etc/grub2.cfg 2>/dev/null || printf "%s" /etc/grub2.cfg)"
        else
          grub_cfg="/boot/grub2/grub.cfg"
          for _efi_cfg in /boot/efi/EFI/*/grub.cfg; do
            if [ -f "$_efi_cfg" ]; then
              grub_cfg="$_efi_cfg"
              break
            fi
          done
        fi
      fi

      # First ensure boot args are configured and generate grub.cfg so we can
      # discover the exact distro-specific submenu/menuentry title.
      update_etc_default_grub "" "$boot_args"
      write_grub_dropin "" "$boot_args"
      run_grub_gen

      if scan_grub_cfg "$grub_cfg"; then
        target_entry="$PARSED_GRUB_ENTRY"
      else
        target_entry="$(fallback_grub_entry)"
      fi

      update_etc_default_grub "$target_entry" "$boot_args"
      write_grub_dropin "$target_entry" "$boot_args"
      run_grub_gen

      if ! scan_grub_cfg "$grub_cfg"; then
        printf "[pvm-host-bootstrap] ERROR: generated %s does not contain menuentry for vmlinuz-%s\n" "$grub_cfg" "$kver" >&2
        exit 1
      fi
      if [ "$PARSED_GRUB_ENTRY" != "$target_entry" ]; then
        printf "[pvm-host-bootstrap] ERROR: generated %s menuentry drifted: expected %s, parsed %s\n" "$grub_cfg" "$target_entry" "$PARSED_GRUB_ENTRY" >&2
        exit 1
      fi
      if [ "$PARSED_HAS_INITRD" -ne 1 ]; then
        printf "[pvm-host-bootstrap] ERROR: generated %s entry for vmlinuz-%s is missing initrd %s\n" "$grub_cfg" "$kver" "$initramfs_base" >&2
        exit 1
      fi
      if [ -n "$boot_args" ] && [ "$PARSED_HAS_ARGS" -ne 1 ]; then
        printf "[pvm-host-bootstrap] ERROR: generated %s entry for vmlinuz-%s is missing required boot args: %s\n" "$grub_cfg" "$kver" "$boot_args" >&2
        exit 1
      fi
      # GRUB loads /etc/default/grub and then /etc/default/grub.d/*.cfg in
      # lexical order. A later drop-in can override GRUB_DEFAULT back to the
      # previous kernel; refuse to reboot unless the effective value is the
      # menuentry we just selected.
      effective_default="$(
        GRUB_DEFAULT=""
        if [ -f /etc/default/grub ]; then
          . /etc/default/grub
        fi
        if [ -d /etc/default/grub.d ]; then
          for _gcfg in /etc/default/grub.d/*.cfg; do
            [ -f "$_gcfg" ] || continue
            . "$_gcfg"
          done
        fi
        printf "%s" "${GRUB_DEFAULT:-}"
      )" || {
        printf "[pvm-host-bootstrap] ERROR: failed to read effective GRUB_DEFAULT\n" >&2
        exit 1
      }
      if [ "$effective_default" != "$PARSED_GRUB_ENTRY" ]; then
        printf "[pvm-host-bootstrap] ERROR: effective GRUB_DEFAULT %s does not match menuentry %s\n" "${effective_default:-<empty>}" "$PARSED_GRUB_ENTRY" >&2
        exit 1
      fi
    else
      printf "[pvm-host-bootstrap] ERROR: no supported bootloader tool found on host\n" >&2
      exit 1
    fi

    mkdir -p /etc/modules-load.d /etc/udev/rules.d
    printf "kvm_pvm\n" > /etc/modules-load.d/kvm-pvm.conf
    printf "KERNEL==\"kvm\", MODE=\"0666\"\n" > /etc/udev/rules.d/99-kvm.rules
  ' _ "$TARGET_KERNEL_RELEASE" "$KERNEL_BOOT_ARGS"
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

reboot_budget_exhausted() {
  count_name="$(reboot_count_name "${1:-reboot-count}")"
  [ "$REBOOT_ENABLED" = "true" ] || return 1
  count_file="$(host_path "$STATE_DIR/${count_name}")"
  count="0"
  [ -f "$count_file" ] && count="$(cat "$count_file" || echo 0)"
  [ "$count" -ge "$REBOOT_MAX_COUNT" ]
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
    REBOOT_INITIATED=1
    host_sh "if command -v systemctl >/dev/null 2>&1; then systemctl reboot; else reboot; fi" || true
    # The reboot command either succeeds (host goes down within a minute or
    # two) or fails (in which case waiting any longer will not help). Sleep
    # briefly so the init container exits with a clear failure signal after
    # the reboot request has had time to take effect, letting the per-node
    # StatefulSet restart the init. The prior 1 hour sleep pinned the pod
    # in Init state and hid the underlying reboot failure from operators.
    sleep "${REBOOT_WAIT_SECONDS:-120}"
    # If sleep returned, the host did not shut down; allow EXIT trap to release
    # the cluster reboot lease so other nodes are not blocked.
    REBOOT_INITIATED=0
    exit 1
  fi

  fail "${not_ready_message}; reboot_enabled=${REBOOT_ENABLED}, reboot_count=${count}/${REBOOT_MAX_COUNT}, missing_boot_args=$(node_prep_missing_boot_args), current_kernel=${current_kernel:-unknown}, desired_pattern=${DESIRED_KERNEL_PATTERN}"
}

validate_boot_args
mkdir -p "$(host_path "$STATE_DIR")"
trap cleanup_on_exit EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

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
  ensure_startup_gate_taint
  if reboot_budget_exhausted boot-args-reboot-count; then
    request_reboot_or_fail boot-args-reboot-count "PVM kernel boot args configured but host is not running with required boot args yet"
  fi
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
  ensure_startup_gate_taint
  if reboot_budget_exhausted boot-args-reboot-count; then
    request_reboot_or_fail boot-args-reboot-count "PVM kernel boot args configured but host is not running with required boot args yet"
  fi
  drain_startup_gate_dependents
  invalidate_pvm_gate_sentinels
  acquire_lease
  configure_bootloader
  request_reboot_or_fail boot-args-reboot-count "PVM kernel boot args configured but host is not running with required boot args yet"
fi

# Guard cross-release upgrades on nodes already running a PVM kernel: require
# an explicit maintenance taint before draining, installing, or rebooting.
if [ "$running_pvm" -eq 1 ]; then
  startup_gate_active \
    || fail "refusing to upgrade existing PVM kernel (${current_kernel} -> ${TARGET_KERNEL_RELEASE}) on ${NODE_NAME} with startupGate disabled"
  startup_gate_require_kubectl
  if ! startup_gate_has_maintenance_taint; then
    fail "refusing to upgrade existing PVM kernel (${current_kernel} -> ${TARGET_KERNEL_RELEASE}) on ${NODE_NAME} without maintenance taint; isolate/drain the node and run: kubectl taint node ${NODE_NAME} ${STARTUP_GATE_TAINT_KEY}=maintenance:${STARTUP_GATE_TAINT_EFFECT} --overwrite"
  fi
  log "maintenance taint verified on ${NODE_NAME}; proceeding with PVM kernel upgrade (${current_kernel} -> ${TARGET_KERNEL_RELEASE})"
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
if reboot_budget_exhausted reboot-count; then
  request_reboot_or_fail reboot-count "PVM kernel installed but host is not running it yet"
fi
drain_startup_gate_dependents
invalidate_pvm_gate_sentinels
acquire_lease
install_kernel
ensure_kernel_artifacts
configure_bootloader
request_reboot_or_fail reboot-count "PVM kernel installed but host is not running it yet"
