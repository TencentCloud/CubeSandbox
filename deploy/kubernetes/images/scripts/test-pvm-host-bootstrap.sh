#!/bin/sh
set -eu

REPO_ROOT="$(CDPATH='' cd -- "$(dirname "$0")/../../../.." && pwd)"
SCRIPT="$REPO_ROOT/deploy/kubernetes/images/scripts/pvm-host-bootstrap.sh"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

mkdir -p "$TMP_DIR/bin" "$TMP_DIR/hostbin" "$TMP_DIR/host" "$TMP_DIR/hostfs" \
  "$TMP_DIR/artifacts" "$TMP_DIR/state"

OC9_RELEASE='6.6.117-45.16.cubesandbox.oc9.x86_64'
LEGACY_RELEASE='6.6.117-opencloudos9.cubesandbox.pvm.host-gold'
STOCK_RELEASE='6.6.119-49.oc9.x86_64'

# ---------------- Container-side mocks ($TMP_DIR/bin) ----------------

cat > "$TMP_DIR/bin/uname" <<EOF
#!/bin/sh
printf '%s\n' "\${TEST_UNAME:-$STOCK_RELEASE}"
EOF

cat > "$TMP_DIR/bin/kubectl" <<'EOF'
#!/bin/sh
printf 'kubectl %s\n' "$*" >> "$KUBECTL_LOG"
case "$*" in
  *"get lease"*jsonpath*)
    if [ -f "$LEASE_STATE_FILE" ]; then
      cat "$LEASE_STATE_FILE"
    fi
    ;;
  *"get lease"*) exit 0 ;;
  *"patch lease "*"--type json"*)
    printf '%s' "$NODE_NAME" > "$LEASE_STATE_FILE"
    exit 0
    ;;
  *"patch lease "*"--type merge"*)
    : > "$LEASE_STATE_FILE"
    exit 0
    ;;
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

cat > "$TMP_DIR/bin/cat" <<'EOF'
#!/bin/sh
if [ "${1:-}" = /proc/cmdline ]; then
  printf '%s\n' "${TEST_CMDLINE:-ro}"
  exit 0
fi
exec /bin/cat "$@"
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

# Hermetic nsenter stub:
# 1. Verifies strict invocation contract: --target 1 --mount ... -- env -i ...
#    and forbids chroot.
# 2. Rewrites host-absolute paths (/boot, /lib/modules, /etc, /var, /tmp) inside
#    the executed script to $HOST_FS and runs it with $HOST_BIN first on PATH so
#    ensure_kernel_artifacts() and configure_bootloader() execute for real.
cat > "$TMP_DIR/bin/nsenter" <<'EOF'
#!/bin/sh
set -eu
printf 'nsenter %s\n' "$*" >> "$NSENTER_LOG"

has_mount=0
has_target1=0
while [ $# -gt 0 ]; do
  case "$1" in
    --target)
      [ "${2:-}" = "1" ] && has_target1=1
      shift 2
      ;;
    --mount)
      has_mount=1
      shift
      ;;
    --uts|--ipc|--net|--pid)
      shift
      ;;
    --)
      shift
      break
      ;;
    *)
      printf 'unexpected nsenter flag: %s\n' "$1" >&2
      exit 1
      ;;
  esac
done

[ "$has_target1" -eq 1 ] || { echo "nsenter missing --target 1" >&2; exit 1; }
[ "$has_mount" -eq 1 ] || { echo "nsenter missing --mount" >&2; exit 1; }

[ "${1:-}" = "env" ] && [ "${2:-}" = "-i" ] || { echo "nsenter must invoke env -i" >&2; exit 1; }
shift 2

while [ $# -gt 0 ]; do
  case "$1" in
    *=*) shift ;;
    *) break ;;
  esac
done

if [ "${1:-}" = "chroot" ]; then
  echo "nsenter must not invoke chroot" >&2
  exit 1
fi

# Fall back only to /usr/bin:/bin. Leaving /usr/sbin visible would pick up the
# machine's real grub-mkconfig/grubby and escape the hermetic mocks.
HOST_EXEC_PATH="${HOST_BIN}:/usr/bin:/bin"
if [ "${TEST_GRUB2_ONLY:-0}" = "1" ]; then
  HOST_EXEC_PATH="${HOST_BIN_GRUB2}:/usr/bin:/bin"
elif [ "${TEST_HOST_HAS_GRUBBY:-1}" = "0" ]; then
  HOST_EXEC_PATH="${HOST_BIN_NO_GRUBBY}:/usr/bin:/bin"
fi

rewrite_paths() {
  printf '%s' "$1" | sed \
    -e "s|/sys/firmware/efi|${HOST_FS}/sys/firmware/efi|g" \
    -e "s|/boot/efi|${HOST_FS}/boot/efi|g" \
    -e "s|/boot/|${HOST_FS}/boot/|g" \
    -e "s|/lib/modules|${HOST_FS}/lib/modules|g" \
    -e "s|/var/lib/dpkg|${HOST_FS}/var/lib/dpkg|g" \
    -e "s|/var/tmp|${HOST_FS}/var/tmp|g" \
    -e "s|/etc/grub2-efi.cfg|${HOST_FS}/etc/grub2-efi.cfg|g" \
    -e "s|/etc/grub2.cfg|${HOST_FS}/etc/grub2.cfg|g" \
    -e "s|/etc/default/grub|${HOST_FS}/etc/default/grub|g" \
    -e "s|/etc/os-release|${HOST_FS}/etc/os-release|g" \
    -e "s|/etc/modules-load.d|${HOST_FS}/etc/modules-load.d|g" \
    -e "s|/etc/udev/rules.d|${HOST_FS}/etc/udev/rules.d|g"
}

if [ "${1:-}" = "/bin/sh" ]; then
  shift
  sh_flags=""
  while [ $# -gt 0 ]; do
    case "$1" in
      -c)
        shift
        cmd="$1"
        shift
        break
        ;;
      -*)
        sh_flags="${sh_flags} $1"
        shift
        ;;
      *)
        break
        ;;
    esac
  done
  rewritten="$(rewrite_paths "$cmd")"
  # shellcheck disable=SC2086
  exec env PATH="$HOST_EXEC_PATH" \
    HOST_FS="$HOST_FS" \
    TEST_LOG="$TEST_LOG" \
    TEST_HAS_DNF="${TEST_HAS_DNF:-0}" \
    TEST_RPM_RELEASE="${TEST_RPM_RELEASE:-}" \
    RPM_QUERY_FAIL="${RPM_QUERY_FAIL:-0}" \
    TEST_INSTALL_SKIP_ARTIFACTS="${TEST_INSTALL_SKIP_ARTIFACTS:-0}" \
    TEST_INSTALL_VMLINUZ_IN_MODULES_ONLY="${TEST_INSTALL_VMLINUZ_IN_MODULES_ONLY:-0}" \
    TEST_DRACUT_FAIL="${TEST_DRACUT_FAIL:-0}" \
    TEST_GRUBBY_MISSING_INITRD="${TEST_GRUBBY_MISSING_INITRD:-0}" \
    TEST_GRUBBY_UPDATE_NOOP="${TEST_GRUBBY_UPDATE_NOOP:-0}" \
    TEST_GRUBBY_SEPARATE_BOOT="${TEST_GRUBBY_SEPARATE_BOOT:-0}" \
    TEST_GRUBBY_BAD_DEFAULT="${TEST_GRUBBY_BAD_DEFAULT:-0}" \
    TEST_GRUBBY_MISSING_ENTRY="${TEST_GRUBBY_MISSING_ENTRY:-0}" \
    /bin/sh $sh_flags -c "$rewritten" "$@"
fi

exec env PATH="$HOST_EXEC_PATH" HOST_FS="$HOST_FS" TEST_LOG="$TEST_LOG" "$@"
EOF

# ---------------- Host-side mocks ($TMP_DIR/hostbin) ----------------

cat > "$TMP_DIR/hostbin/rpm" <<'EOF'
#!/bin/sh
set -eu
if [ "${1:-}" = "-qp" ]; then
  if [ "${RPM_QUERY_FAIL:-0}" = "1" ]; then
    exit 1
  fi
  printf '%s\n' "${TEST_RPM_RELEASE}"
  exit 0
fi
printf 'rpm %s\n' "$*" >> "$TEST_LOG"
kver="${TEST_RPM_RELEASE}"
mkdir -p "$HOST_FS/boot" "$HOST_FS/lib/modules/$kver"
if [ "${TEST_INSTALL_VMLINUZ_IN_MODULES_ONLY:-0}" = "1" ]; then
  printf 'vmlinuz\n' > "$HOST_FS/lib/modules/$kver/vmlinuz"
else
  printf 'vmlinuz\n' > "$HOST_FS/boot/vmlinuz-$kver"
  printf 'vmlinuz\n' > "$HOST_FS/lib/modules/$kver/vmlinuz"
fi
if [ "${TEST_INSTALL_SKIP_ARTIFACTS:-0}" != "1" ]; then
  printf 'dep\n' > "$HOST_FS/lib/modules/$kver/modules.dep"
  printf 'initramfs\n' > "$HOST_FS/boot/initramfs-$kver.img"
  if [ "${TEST_GRUBBY_MISSING_ENTRY:-0}" != "1" ]; then
    mkdir -p "$HOST_FS/grubby"
    if [ "${TEST_GRUBBY_MISSING_INITRD:-0}" = "1" ]; then
      printf 'kernel=%s/boot/vmlinuz-%s\ninitrd=/boot\nargs="ro"\n' "$HOST_FS" "$kver" \
        > "$HOST_FS/grubby/entry-$kver"
    elif [ "${TEST_GRUBBY_SEPARATE_BOOT:-0}" = "1" ]; then
      printf 'kernel=/vmlinuz-%s\ninitrd=/initramfs-%s.img\nargs="ro"\n' "$kver" "$kver" \
        > "$HOST_FS/grubby/entry-$kver"
    else
      printf 'kernel=%s/boot/vmlinuz-%s\ninitrd=%s/boot/initramfs-%s.img\nargs="ro"\n' "$HOST_FS" "$kver" "$HOST_FS" "$kver" \
        > "$HOST_FS/grubby/entry-$kver"
    fi
  fi
fi
EOF

cat > "$TMP_DIR/hostbin/dnf" <<'EOF'
#!/bin/sh
set -eu
if [ "${TEST_HAS_DNF:-0}" != "1" ]; then
  exit 127
fi
printf 'dnf %s\n' "$*" >> "$TEST_LOG"
kver="${TEST_RPM_RELEASE}"
mkdir -p "$HOST_FS/boot" "$HOST_FS/lib/modules/$kver" "$HOST_FS/grubby"
printf 'vmlinuz\n' > "$HOST_FS/boot/vmlinuz-$kver"
printf 'vmlinuz\n' > "$HOST_FS/lib/modules/$kver/vmlinuz"
if [ "${TEST_INSTALL_SKIP_ARTIFACTS:-0}" != "1" ]; then
  printf 'dep\n' > "$HOST_FS/lib/modules/$kver/modules.dep"
  printf 'initramfs\n' > "$HOST_FS/boot/initramfs-$kver.img"
  printf 'kernel=%s/boot/vmlinuz-%s\ninitrd=%s/boot/initramfs-%s.img\nargs="ro"\n' "$HOST_FS" "$kver" "$HOST_FS" "$kver" \
    > "$HOST_FS/grubby/entry-$kver"
fi
EOF

cat > "$TMP_DIR/hostbin/dpkg" <<'EOF'
#!/bin/sh
set -eu
printf 'dpkg %s\n' "$*" >> "$TEST_LOG"
kver="${TEST_RPM_RELEASE}"
mkdir -p "$HOST_FS/boot" "$HOST_FS/lib/modules/$kver"
printf 'vmlinuz\n' > "$HOST_FS/boot/vmlinuz-$kver"
if [ "${TEST_INSTALL_SKIP_ARTIFACTS:-0}" != "1" ]; then
  printf 'dep\n' > "$HOST_FS/lib/modules/$kver/modules.dep"
  printf 'initrd\n' > "$HOST_FS/boot/initrd.img-$kver"
fi
EOF

cat > "$TMP_DIR/hostbin/depmod" <<'EOF'
#!/bin/sh
set -eu
printf 'depmod %s\n' "$*" >> "$TEST_LOG"
kver="$2"
mkdir -p "$HOST_FS/lib/modules/$kver"
printf 'generated-dep\n' > "$HOST_FS/lib/modules/$kver/modules.dep"
EOF

cat > "$TMP_DIR/hostbin/dracut" <<'EOF'
#!/bin/sh
set -eu
printf 'dracut %s\n' "$*" >> "$TEST_LOG"
if [ "${TEST_DRACUT_FAIL:-0}" = "1" ]; then
  exit 1
fi
out="$2"
printf 'generated-initramfs\n' > "$out"
EOF

cat > "$TMP_DIR/hostbin/update-initramfs" <<'EOF'
#!/bin/sh
set -eu
printf 'update-initramfs %s\n' "$*" >> "$TEST_LOG"
kver=""
while [ $# -gt 0 ]; do
  case "$1" in
    -k) kver="$2"; shift 2 ;;
    *) shift ;;
  esac
done
printf 'generated-initrd\n' > "$HOST_FS/boot/initrd.img-$kver"
EOF

cat > "$TMP_DIR/hostbin/grubby" <<'EOF'
#!/bin/sh
set -eu
printf 'grubby %s\n' "$*" >> "$TEST_LOG"
mkdir -p "$HOST_FS/grubby"

kver_from_path() {
  _p="$1"
  printf '%s' "${_p##*/vmlinuz-}"
}

case "${1:-}" in
  --info=*)
    kpath="${1#--info=}"
    kver="$(kver_from_path "$kpath")"
    if [ -f "$HOST_FS/grubby/entry-$kver" ]; then
      cat "$HOST_FS/grubby/entry-$kver"
    fi
    ;;
  --add-kernel=*)
    kpath="" initrd="" args="ro"
    for arg in "$@"; do
      case "$arg" in
        --add-kernel=*) kpath="${arg#--add-kernel=}" ;;
        --initrd=*) initrd="${arg#--initrd=}" ;;
        --args=*) args="ro ${arg#--args=}" ;;
      esac
    done
    kver="$(kver_from_path "$kpath")"
    printf 'kernel=%s\ninitrd=%s\nargs="%s"\n' "$kpath" "$initrd" "$args" \
      > "$HOST_FS/grubby/entry-$kver"
    ;;
  --remove-kernel=*)
    kpath="${1#--remove-kernel=}"
    kver="$(kver_from_path "$kpath")"
    rm -f "$HOST_FS/grubby/entry-$kver"
    ;;
  --update-kernel=*)
    kpath="" initrd="" add_args=""
    for arg in "$@"; do
      case "$arg" in
        --update-kernel=*) kpath="${arg#--update-kernel=}" ;;
        --initrd=*) initrd="${arg#--initrd=}" ;;
        --args=*) add_args="${arg#--args=}" ;;
      esac
    done
    kver="$(kver_from_path "$kpath")"
    f="$HOST_FS/grubby/entry-$kver"
    [ -f "$f" ] || exit 1
    if [ -n "$initrd" ] && [ "${TEST_GRUBBY_UPDATE_NOOP:-0}" != "1" ]; then
      sed -i "s|^initrd=.*|initrd=${initrd}|" "$f"
    fi
    if [ -n "$add_args" ]; then
      cur_args="$(sed -n 's/^args="\([^"]*\)"/\1/p' "$f")"
      sed -i "s|^args=.*|args=\"${cur_args} ${add_args}\"|" "$f"
    fi
    ;;
  --set-default)
    kpath="$2"
    kver="$(kver_from_path "$kpath")"
    if [ "${TEST_GRUBBY_BAD_DEFAULT:-0}" = "1" ]; then
      printf '/boot/vmlinuz-old-kernel\n' > "$HOST_FS/grubby/default"
    elif [ "${TEST_GRUBBY_SEPARATE_BOOT:-0}" = "1" ]; then
      printf '/vmlinuz-%s\n' "$kver" > "$HOST_FS/grubby/default"
    else
      printf '%s\n' "$kpath" > "$HOST_FS/grubby/default"
    fi
    ;;
  --default-kernel)
    if [ -f "$HOST_FS/grubby/default" ]; then
      cat "$HOST_FS/grubby/default"
    fi
    ;;
esac
EOF

cat > "$TMP_DIR/hostbin/update-grub" <<'EOF'
#!/bin/sh
set -eu
printf 'update-grub %s\n' "$*" >> "$TEST_LOG"
mkdir -p "$HOST_FS/boot/grub"
cmdline=""
if [ -f "$HOST_FS/etc/default/grub" ]; then
  # grub-mkconfig does not run with set -e/-u.
  set +eu
  # shellcheck disable=SC1090
  . "$HOST_FS/etc/default/grub" >/dev/null || true
  set -eu
  cmdline="${GRUB_CMDLINE_LINUX:-}"
fi
if [ -d "$HOST_FS/etc/default/grub.d" ]; then
  for _cfg in "$HOST_FS/etc/default/grub.d"/*.cfg; do
    [ -f "$_cfg" ] || continue
    set +eu
    # shellcheck disable=SC1090
    . "$_cfg" >/dev/null || true
    set -eu
    cmdline="${GRUB_CMDLINE_LINUX:-$cmdline}"
  done
fi
kver="${TEST_RPM_RELEASE}"
cat > "$HOST_FS/boot/grub/grub.cfg" <<GRUBEOF
submenu 'Advanced options for Ubuntu' {
	menuentry 'Ubuntu, with Linux ${kver} (recovery mode)' {
		linux	/boot/vmlinuz-${kver} ro single
		initrd	/boot/initrd.img-${kver}
	}
	menuentry 'Ubuntu, with Linux ${kver}' {
		linux	/boot/vmlinuz-${kver} ro ${cmdline}
		initrd	/boot/initrd.img-${kver}
	}
}
GRUBEOF
EOF

cat > "$TMP_DIR/hostbin/systemctl" <<'EOF'
#!/bin/sh
printf 'systemctl %s\n' "$*" >> "$TEST_LOG"
EOF

cat > "$TMP_DIR/hostbin/reboot" <<'EOF'
#!/bin/sh
printf 'reboot %s\n' "$*" >> "$TEST_LOG"
EOF

chmod +x "$TMP_DIR/bin/"* "$TMP_DIR/hostbin/"*

cat > "$TMP_DIR/hostbin/grub2-mkconfig" <<'EOF'
#!/bin/sh
set -eu
printf 'grub2-mkconfig %s\n' "$*" >> "$TEST_LOG"
out=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    *) shift ;;
  esac
done
[ -n "$out" ] || exit 1
mkdir -p "$(dirname "$out")"
cmdline=""
if [ -f "$HOST_FS/etc/default/grub" ]; then
  set +eu
  # shellcheck disable=SC1090
  . "$HOST_FS/etc/default/grub" >/dev/null || true
  set -eu
  cmdline="${GRUB_CMDLINE_LINUX:-}"
fi
if [ -d "$HOST_FS/etc/default/grub.d" ]; then
  for _cfg in "$HOST_FS/etc/default/grub.d"/*.cfg; do
    [ -f "$_cfg" ] || continue
    set +eu
    # shellcheck disable=SC1090
    . "$_cfg" >/dev/null || true
    set -eu
    cmdline="${GRUB_CMDLINE_LINUX:-$cmdline}"
  done
fi
kver="${TEST_RPM_RELEASE}"
cat > "$out" <<GRUBEOF
menuentry 'OpenCloudOS (${kver}) (rescue)' {
	linux /boot/vmlinuz-${kver} ro single
	initrd /boot/initramfs-${kver}.img
}
menuentry 'OpenCloudOS (${kver})' {
	linux /boot/vmlinuz-${kver} ro ${cmdline}
	initrd /boot/initramfs-${kver}.img
}
GRUBEOF
EOF
chmod +x "$TMP_DIR/hostbin/grub2-mkconfig"

# Second hostbin without grubby (for Debian/Ubuntu tests). dracut is present
# so a Debian host must still prefer update-initramfs.
mkdir -p "$TMP_DIR/hostbin-deb"
for cmd in rpm dpkg depmod dracut update-initramfs update-grub systemctl reboot; do
  cp "$TMP_DIR/hostbin/$cmd" "$TMP_DIR/hostbin-deb/$cmd"
done
chmod +x "$TMP_DIR/hostbin-deb/"*

# grub2-only host: no grubby, update-grub, or update-initramfs.
mkdir -p "$TMP_DIR/hostbin-grub2"
for cmd in rpm dpkg depmod dracut grub2-mkconfig systemctl reboot; do
  cp "$TMP_DIR/hostbin/$cmd" "$TMP_DIR/hostbin-grub2/$cmd"
done
chmod +x "$TMP_DIR/hostbin-grub2/"*

# Wrap command -v dnf so it only succeeds when TEST_HAS_DNF=1:
# Put dnf in its own dir and only include it when needed by swapping permissions.
# Actually, command -v checks executable bit, so let's keep dnf non-exec unless TEST_HAS_DNF=1
# via a helper in reset_state!

write_rpms() {
  printf 'rpm\n' > "$TMP_DIR/artifacts/kernel-pvm-host.rpm"
  printf 'meta\n' > "$TMP_DIR/artifacts/kernel-pvm-host-meta.rpm"
  printf 'modules\n' > "$TMP_DIR/artifacts/kernel-pvm-host-modules.rpm"
  printf 'devel\n' > "$TMP_DIR/artifacts/kernel-pvm-host-devel.rpm"
  printf 'headers\n' > "$TMP_DIR/artifacts/kernel-pvm-host-headers.rpm"
}

reset_state() {
  rm -rf "$TMP_DIR/state" "$TMP_DIR/host/state" "$TMP_DIR/host/tmp" \
    "$TMP_DIR/host/etc" "$TMP_DIR/artifacts" "$TMP_DIR/hostfs"
  mkdir -p "$TMP_DIR/state" "$TMP_DIR/host/tmp" "$TMP_DIR/artifacts" \
    "$TMP_DIR/hostfs/boot" "$TMP_DIR/hostfs/lib/modules" "$TMP_DIR/hostfs/var/tmp" \
    "$TMP_DIR/hostfs/etc/default/grub.d"
  : > "$TMP_DIR/bootstrap.log"
  : > "$TMP_DIR/nsenter.log"
  : > "$TMP_DIR/kubectl.log"
  : > "$TMP_DIR/curl.log"
  : > "$TMP_DIR/lease.state"
  printf '%s' "${TEST_INITIAL_TAINT:-}" > "$TMP_DIR/taint.state"
  rm -f "$TMP_DIR/taint.state.gone"
  if [ "${TEST_HAS_DNF:-0}" = "1" ]; then
    chmod +x "$TMP_DIR/hostbin/dnf"
  else
    chmod -x "$TMP_DIR/hostbin/dnf"
  fi
}

run_bootstrap() {
  reset_state
  write_rpms
  if [ -n "${TEST_SEED_REBOOT_COUNT:-}" ]; then
    mkdir -p "$TMP_DIR/host/state"
    printf '1\n' > "$TMP_DIR/host/state/${TEST_SEED_REBOOT_COUNT}"
  fi
  if [ "${TEST_DEBIAN_HOST:-0}" = "1" ]; then
    printf 'deb\n' > "$TMP_DIR/artifacts/linux-image-pvm-host.deb"
    mkdir -p "$TMP_DIR/hostfs/var/lib/dpkg"
    : > "$TMP_DIR/hostfs/var/lib/dpkg/status"
    printf 'GRUB_DEFAULT=0\nGRUB_CMDLINE_LINUX="%s"\n' "${TEST_INITIAL_GRUB_CMDLINE:-quiet}" > "$TMP_DIR/hostfs/etc/default/grub"
    printf 'NAME="Ubuntu"\n' > "$TMP_DIR/hostfs/etc/os-release"
    if [ "${TEST_GRUB_DEFAULT_OVERRIDE:-0}" = "1" ]; then
      printf 'GRUB_DEFAULT=0\n' > "$TMP_DIR/hostfs/etc/default/grub.d/zz-override.cfg"
    fi
    if [ "${TEST_GRUB_NOISY_DROPIN:-0}" = "1" ]; then
      cat > "$TMP_DIR/hostfs/etc/default/grub.d/10-noisy-nonzero.cfg" <<'EOF'
FOO="$UNSET_VAR"
echo noisy
false
EOF
    fi
  fi
  if [ -n "${TEST_SEED_KERNEL:-}" ]; then
    kver="$TEST_SEED_KERNEL"
    mkdir -p "$TMP_DIR/hostfs/boot" "$TMP_DIR/hostfs/lib/modules/$kver" "$TMP_DIR/hostfs/grubby"
    printf 'vmlinuz\n' > "$TMP_DIR/hostfs/boot/vmlinuz-$kver"
    printf 'initramfs\n' > "$TMP_DIR/hostfs/boot/initramfs-$kver.img"
    printf 'dep\n' > "$TMP_DIR/hostfs/lib/modules/$kver/modules.dep"
    printf 'kernel=%s/boot/vmlinuz-%s\ninitrd=%s/boot/initramfs-%s.img\nargs="ro"\n' \
      "$TMP_DIR/hostfs" "$kver" "$TMP_DIR/hostfs" "$kver" \
      > "$TMP_DIR/hostfs/grubby/entry-$kver"
    if [ "${TEST_SEED_KERNEL_NO_INITRAMFS:-0}" = "1" ]; then
      rm -f "$TMP_DIR/hostfs/boot/initramfs-$kver.img"
    fi
  fi
  if [ "${TEST_GRUB2_EFI:-0}" = "1" ]; then
    mkdir -p "$TMP_DIR/hostfs/sys/firmware/efi" \
      "$TMP_DIR/hostfs/boot/efi/EFI/opencloudos" \
      "$TMP_DIR/hostfs/etc"
    : > "$TMP_DIR/hostfs/boot/efi/EFI/opencloudos/grub.cfg"
    ln -s "$TMP_DIR/hostfs/boot/efi/EFI/opencloudos/grub.cfg" \
      "$TMP_DIR/hostfs/etc/grub2-efi.cfg"
    printf 'GRUB_DEFAULT=0\nGRUB_CMDLINE_LINUX=""\n' > "$TMP_DIR/hostfs/etc/default/grub"
    printf 'NAME="OpenCloudOS"\n' > "$TMP_DIR/hostfs/etc/os-release"
  fi
  PATH="$TMP_DIR/bin:$PATH" \
  HOST_FS="$TMP_DIR/hostfs" \
  HOST_BIN="$TMP_DIR/hostbin" \
  HOST_BIN_NO_GRUBBY="$TMP_DIR/hostbin-deb" \
  HOST_BIN_GRUB2="$TMP_DIR/hostbin-grub2" \
  TEST_CMDLINE="${TEST_CMDLINE:-ro}" \
  TEST_LOG="$TMP_DIR/bootstrap.log" \
  NSENTER_LOG="$TMP_DIR/nsenter.log" \
  KUBECTL_LOG="$TMP_DIR/kubectl.log" \
  CURL_LOG="$TMP_DIR/curl.log" \
  TAINT_STATE_FILE="$TMP_DIR/taint.state" \
  LEASE_STATE_FILE="$TMP_DIR/lease.state" \
  TEST_RPM_RELEASE="${TEST_RPM_RELEASE:-$OC9_RELEASE}" \
  TEST_DEB_RELEASE="${TEST_DEB_RELEASE:-$LEGACY_RELEASE}" \
  HOST_ROOT="$TMP_DIR/host" \
  STATE_DIR=/state \
  PVM_KERNEL_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host.rpm" \
  PVM_KERNEL_META_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host-meta.rpm" \
  PVM_KERNEL_MODULES_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host-modules.rpm" \
  PVM_KERNEL_DEVEL_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host-devel.rpm" \
  PVM_KERNEL_HEADERS_RPM_PATH="$TMP_DIR/artifacts/kernel-pvm-host-headers.rpm" \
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
#    must install the five-package set (-i for installonly, -U for headers),
#    use nsenter --mount + env -i (no chroot), and point GRUB at the exact packaged release.
TEST_UNAME="$STOCK_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap && {
  echo "bootstrap unexpectedly completed without the required reboot" >&2
  exit 1
}
grep -q "expected kernel from packaged artifact: ${OC9_RELEASE}" "$TMP_DIR/output.log"
grep -q 'nsenter --target 1 --mount --uts --ipc --net --pid -- env -i' "$TMP_DIR/nsenter.log"
if grep -q 'chroot' "$TMP_DIR/nsenter.log"; then
  echo "nsenter unexpectedly used chroot" >&2
  exit 1
fi
grep -q 'rpm -ivh --oldpackage --replacepkgs' "$TMP_DIR/bootstrap.log"
grep -q 'cube-pvm-host-kernel.rpm' "$TMP_DIR/bootstrap.log"
grep -q 'cube-pvm-host-kernel-meta.rpm' "$TMP_DIR/bootstrap.log"
grep -q 'cube-pvm-host-kernel-modules.rpm' "$TMP_DIR/bootstrap.log"
grep -q 'cube-pvm-host-kernel-devel.rpm' "$TMP_DIR/bootstrap.log"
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
grep -q "grubby --set-default .*/boot/vmlinuz-${OC9_RELEASE}" "$TMP_DIR/bootstrap.log"
if grep -q 'vmlinuz-.*pvm.host' "$TMP_DIR/bootstrap.log"; then
  echo "bootstrap selected the legacy pvm.host kernel" >&2
  exit 1
fi
[ -f "$TMP_DIR/hostfs/etc/modules-load.d/kvm-pvm.conf" ]
[ -f "$TMP_DIR/hostfs/etc/udev/rules.d/99-kvm.rules" ]
# Host staging dir must be cleaned up after install.
if ls "$TMP_DIR/hostfs/var/tmp"/cube-pvm-host-kernel.* >/dev/null 2>&1; then
  echo "host staging directory was not cleaned up" >&2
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
grep -q "grubby --set-default .*/boot/vmlinuz-${OC9_RELEASE}" "$TMP_DIR/bootstrap.log"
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
HOST_FS="$TMP_DIR/hostfs" \
HOST_BIN="$TMP_DIR/hostbin" \
HOST_BIN_NO_GRUBBY="$TMP_DIR/hostbin-deb" \
TEST_LOG="$TMP_DIR/bootstrap.log" \
NSENTER_LOG="$TMP_DIR/nsenter.log" \
KUBECTL_LOG="$TMP_DIR/kubectl.log" \
CURL_LOG="$TMP_DIR/curl.log" \
TAINT_STATE_FILE="$TMP_DIR/taint.state" \
LEASE_STATE_FILE="$TMP_DIR/lease.state" \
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
# Lease must be released by EXIT trap on pre-reboot failure.
[ ! -s "$TMP_DIR/lease.state" ]

# 9. debUrl alone must ignore the baked RPM set.
TEST_UNAME="$STOCK_RELEASE" \
TEST_DEBIAN_HOST=1 \
TEST_HOST_HAS_GRUBBY=0 \
TEST_RPM_RELEASE="$LEGACY_RELEASE" \
TEST_DEB_RELEASE="$LEGACY_RELEASE" \
PVM_KERNEL_PACKAGE_SOURCE=download \
PVM_KERNEL_DEB_URL="https://example.invalid/linux-image.deb" \
PVM_KERNEL_DEB_PATH="$TMP_DIR/artifacts/linux-image-pvm-host.deb" \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap || true
grep -q 'ignoring baked RPM' "$TMP_DIR/output.log"
if grep -q 'rpm -ivh' "$TMP_DIR/bootstrap.log"; then
  echo "debUrl installed the baked RPM" >&2
  exit 1
fi
grep -q 'dpkg -i --force-confold' "$TMP_DIR/bootstrap.log"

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
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap && {
  echo "dnf install unexpectedly skipped the required reboot" >&2
  exit 1
}
grep -F "dnf install -y --nogpgcheck --disablerepo=* --setopt=installonly_limit=3" "$TMP_DIR/bootstrap.log" >/dev/null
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

# 16. Issue #2485 regression: RPM post-install hook silently skips depmod,
#     initramfs, and grubby entry (e.g. non-BLS kernel-install on CuLinux 3.0).
#     Bootstrap must run depmod -a, dracut -f, grubby --add-kernel --initrd,
#     and grubby --set-default before rebooting.
TEST_UNAME="$STOCK_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
TEST_INSTALL_SKIP_ARTIFACTS=1 \
KERNEL_BOOT_ARGS='nopti pti=off' \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap && {
  echo "bootstrap unexpectedly succeeded without reboot" >&2
  exit 1
}
grep -q "depmod -a ${OC9_RELEASE}" "$TMP_DIR/bootstrap.log"
grep -q "dracut -f .*/boot/initramfs-${OC9_RELEASE}.img ${OC9_RELEASE}" "$TMP_DIR/bootstrap.log"
grep -q "grubby --add-kernel=.*/boot/vmlinuz-${OC9_RELEASE} --initrd=.*/boot/initramfs-${OC9_RELEASE}.img --args=nopti pti=off" "$TMP_DIR/bootstrap.log"
grep -q "grubby --set-default .*/boot/vmlinuz-${OC9_RELEASE}" "$TMP_DIR/bootstrap.log"
grep -q "PVM kernel installed but host is not running it yet" "$TMP_DIR/output.log"

# 17. BLS RPM that only places vmlinuz under /lib/modules/<kver>/vmlinuz:
#     ensure_kernel_artifacts must copy it to /boot/vmlinuz-<kver>.
TEST_UNAME="$STOCK_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
TEST_INSTALL_VMLINUZ_IN_MODULES_ONLY=1 \
TEST_INSTALL_SKIP_ARTIFACTS=1 \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap && {
  echo "bootstrap unexpectedly succeeded without reboot" >&2
  exit 1
}
[ -s "$TMP_DIR/hostfs/boot/vmlinuz-${OC9_RELEASE}" ]
grep -q "grubby --set-default .*/boot/vmlinuz-${OC9_RELEASE}" "$TMP_DIR/bootstrap.log"

# 18. grubby-bls entry exists with broken initrd="/boot" and --update-kernel --initrd
#     silently no-ops: must remove and recreate the entry with the valid initrd.
TEST_UNAME="$STOCK_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
TEST_GRUBBY_MISSING_INITRD=1 \
TEST_GRUBBY_UPDATE_NOOP=1 \
KERNEL_BOOT_ARGS='nopti pti=off' \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap && {
  echo "bootstrap unexpectedly succeeded without reboot" >&2
  exit 1
}
grep -q "grubby --update-kernel=.*/boot/vmlinuz-${OC9_RELEASE} --initrd=.*/boot/initramfs-${OC9_RELEASE}.img" "$TMP_DIR/bootstrap.log"
grep -q "grubby --remove-kernel=.*/boot/vmlinuz-${OC9_RELEASE}" "$TMP_DIR/bootstrap.log"
grep -q "grubby --add-kernel=.*/boot/vmlinuz-${OC9_RELEASE} --initrd=.*/boot/initramfs-${OC9_RELEASE}.img" "$TMP_DIR/bootstrap.log"
grep -q "grubby --set-default .*/boot/vmlinuz-${OC9_RELEASE}" "$TMP_DIR/bootstrap.log"

# 19. Separate /boot partition: grubby --default-kernel reports /vmlinuz-<kver>
#     and initrd reports /initramfs-<kver>.img (relative to /boot).
TEST_UNAME="$STOCK_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
TEST_GRUBBY_SEPARATE_BOOT=1 \
REBOOT_ENABLED=false \
REBOOT_MAX_COUNT=0 \
  run_bootstrap && {
  echo "bootstrap unexpectedly succeeded without reboot" >&2
  exit 1
}
grep -q "PVM kernel installed but host is not running it yet" "$TMP_DIR/output.log"
if grep -q 'default kernel mismatch' "$TMP_DIR/output.log"; then
  echo "separate /boot relative path was rejected" >&2
  exit 1
fi

# 20. dracut failure must fail closed BEFORE bootloader or reboot and release Lease.
TEST_UNAME="$STOCK_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
TEST_INSTALL_SKIP_ARTIFACTS=1 \
TEST_DRACUT_FAIL=1 \
REBOOT_ENABLED=true \
REBOOT_MAX_COUNT=1 \
  run_bootstrap && {
  echo "dracut failure unexpectedly succeeded" >&2
  exit 1
}
if grep -Eq 'grubby|systemctl reboot|reboot' "$TMP_DIR/bootstrap.log"; then
  echo "dracut failure reached bootloader or reboot" >&2
  exit 1
fi
[ ! -s "$TMP_DIR/lease.state" ]

# 21. grubby --default-kernel mismatch must fail closed BEFORE reboot and release Lease.
TEST_UNAME="$STOCK_RELEASE" \
TEST_INITIAL_TAINT='NoSchedule=true ' \
TEST_GRUBBY_BAD_DEFAULT=1 \
REBOOT_ENABLED=true \
REBOOT_MAX_COUNT=1 \
  run_bootstrap && {
  echo "grubby default mismatch unexpectedly succeeded" >&2
  exit 1
}
grep -q 'grubby default kernel mismatch' "$TMP_DIR/output.log"
if grep -Eq 'systemctl reboot|reboot' "$TMP_DIR/bootstrap.log"; then
  echo "grubby default mismatch triggered reboot" >&2
  exit 1
fi
[ ! -s "$TMP_DIR/lease.state" ]

# 22. Debian/Ubuntu host with `rpm` installed (has /var/lib/dpkg/status) selects DEB,
#     regenerates missing initrd via update-initramfs, parses non-recovery grub.cfg
#     menuentry, and idempotently writes boot args without duplicating tokens.
(
  TEST_UNAME="$STOCK_RELEASE" \
  TEST_INITIAL_TAINT='NoSchedule=true ' \
  TEST_DEBIAN_HOST=1 \
  TEST_HOST_HAS_GRUBBY=0 \
  TEST_INSTALL_SKIP_ARTIFACTS=1 \
  TEST_RPM_RELEASE="$LEGACY_RELEASE" \
  TEST_DEB_RELEASE="$LEGACY_RELEASE" \
  PVM_KERNEL_DEB_PATH="$TMP_DIR/artifacts/linux-image-pvm-host.deb" \
  KERNEL_BOOT_ARGS='nopti pti=off' \
  REBOOT_ENABLED=false \
  REBOOT_MAX_COUNT=0 \
    run_bootstrap
) && {
  echo "Debian install unexpectedly succeeded without reboot" >&2
  exit 1
}
if grep -q 'rpm -ivh' "$TMP_DIR/bootstrap.log"; then
  echo "Debian host with rpm installed unexpectedly ran rpm -ivh" >&2
  exit 1
fi
grep -q 'dpkg -i --force-confold' "$TMP_DIR/bootstrap.log"
grep -q "update-initramfs -c -k ${LEGACY_RELEASE}" "$TMP_DIR/bootstrap.log"
if grep -q 'dracut ' "$TMP_DIR/bootstrap.log"; then
  echo "Debian host with dracut installed did not prefer update-initramfs" >&2
  exit 1
fi
grep -q "GRUB_DEFAULT='Advanced options for Ubuntu>Ubuntu, with Linux ${LEGACY_RELEASE}'" "$TMP_DIR/hostfs/etc/default/grub"
grep -q 'GRUB_CMDLINE_LINUX="quiet nopti pti=off"' "$TMP_DIR/hostfs/etc/default/grub"
grep -q "PVM kernel installed but host is not running it yet" "$TMP_DIR/output.log"
[ "$(stat -c %a "$TMP_DIR/hostfs/etc/default/grub")" = "644" ]
[ "$(stat -c %a "$TMP_DIR/hostfs/etc/default/grub.d/99-cubesandbox-pvm.cfg")" = "644" ]
if find "$TMP_DIR/hostfs/etc/default" \( -name 'grub.cube.*' -o -name '99-cubesandbox-pvm.cfg.*' \) | grep -q .; then
  echo "GRUB temp file was left behind" >&2
  exit 1
fi

# 22b. Debian/Ubuntu GRUB_CMDLINE_LINUX update is idempotent (does not duplicate args).
(
  TEST_UNAME="$STOCK_RELEASE" \
  TEST_INITIAL_TAINT='NoSchedule=true ' \
  TEST_DEBIAN_HOST=1 \
  TEST_HOST_HAS_GRUBBY=0 \
  TEST_INITIAL_GRUB_CMDLINE='quiet nopti pti=off' \
  TEST_RPM_RELEASE="$LEGACY_RELEASE" \
  TEST_DEB_RELEASE="$LEGACY_RELEASE" \
  PVM_KERNEL_DEB_PATH="$TMP_DIR/artifacts/linux-image-pvm-host.deb" \
  KERNEL_BOOT_ARGS='nopti pti=off' \
  REBOOT_ENABLED=false \
  REBOOT_MAX_COUNT=0 \
    run_bootstrap
) && {
  echo "Debian idempotent install unexpectedly succeeded without reboot" >&2
  exit 1
}
grep -qx 'GRUB_CMDLINE_LINUX="quiet nopti pti=off"' "$TMP_DIR/hostfs/etc/default/grub"

# 23. Exhausted reboot budget (REBOOT_ENABLED=true and reboot-count-<release> >= max):
#     must fast-fail without draining, acquiring lease, reinstalling, or touching GRUB.
(
  TEST_UNAME="$STOCK_RELEASE" \
  TEST_INITIAL_TAINT='NoSchedule=true ' \
  TEST_SEED_REBOOT_COUNT="reboot-count-${OC9_RELEASE}" \
  REBOOT_ENABLED=true \
  REBOOT_MAX_COUNT=1 \
    run_bootstrap
) && {
  echo "exhausted reboot budget unexpectedly succeeded" >&2
  exit 1
}
grep -q 'reboot_count=1/1' "$TMP_DIR/output.log"
if grep -Eq 'rpm -ivh|dnf install|grubby|delete pod|patch lease' "$TMP_DIR/bootstrap.log" "$TMP_DIR/kubectl.log"; then
  echo "exhausted reboot budget still mutated host or drained pods" >&2
  exit 1
fi

# 25. A later grub.d drop-in that overrides GRUB_DEFAULT must fail closed
#     before reboot and must release the lease.
(
  TEST_UNAME="$STOCK_RELEASE" \
  TEST_INITIAL_TAINT='NoSchedule=true ' \
  TEST_DEBIAN_HOST=1 \
  TEST_HOST_HAS_GRUBBY=0 \
  TEST_GRUB_DEFAULT_OVERRIDE=1 \
  TEST_INSTALL_SKIP_ARTIFACTS=1 \
  TEST_RPM_RELEASE="$LEGACY_RELEASE" \
  TEST_DEB_RELEASE="$LEGACY_RELEASE" \
  PVM_KERNEL_DEB_PATH="$TMP_DIR/artifacts/linux-image-pvm-host.deb" \
  KERNEL_BOOT_ARGS='nopti pti=off' \
  REBOOT_ENABLED=true \
  REBOOT_MAX_COUNT=1 \
    run_bootstrap
) && {
  echo "overridden GRUB_DEFAULT unexpectedly succeeded" >&2
  exit 1
}
grep -q 'effective GRUB_DEFAULT 0 does not match menuentry' "$TMP_DIR/output.log"
if grep -Eq 'systemctl reboot|^reboot ' "$TMP_DIR/bootstrap.log"; then
  echo "overridden GRUB_DEFAULT triggered reboot" >&2
  exit 1
fi
[ ! -s "$TMP_DIR/lease.state" ]

# 26. grub2-mkconfig on an EFI host (no grubby / update-grub) follows
#     /etc/grub2-efi.cfg and records the parsed menuentry as GRUB_DEFAULT.
(
  TEST_UNAME="$STOCK_RELEASE" \
  TEST_INITIAL_TAINT='NoSchedule=true ' \
  TEST_GRUB2_ONLY=1 \
  TEST_GRUB2_EFI=1 \
  REBOOT_ENABLED=false \
  REBOOT_MAX_COUNT=0 \
    run_bootstrap
) && {
  echo "grub2 EFI install unexpectedly succeeded without reboot" >&2
  exit 1
}
grep -q 'grub2-mkconfig -o' "$TMP_DIR/bootstrap.log"
efi_cfg="$TMP_DIR/hostfs/boot/efi/EFI/opencloudos/grub.cfg"
grep -q "menuentry 'OpenCloudOS (${OC9_RELEASE})'" "$efi_cfg"
grep -q "GRUB_DEFAULT='OpenCloudOS (${OC9_RELEASE})'" "$TMP_DIR/hostfs/etc/default/grub"
grep -q "PVM kernel installed but host is not running it yet" "$TMP_DIR/output.log"
if grep -q 'does not match menuentry' "$TMP_DIR/output.log"; then
  echo "grub2 EFI effective GRUB_DEFAULT was rejected" >&2
  exit 1
fi

# 27. Already on a PVM kernel with missing boot args updates the grubby entry
#     instead of reinstalling packages.
(
  TEST_UNAME="$LEGACY_RELEASE" \
  TEST_INITIAL_TAINT='NoSchedule=true ' \
  TEST_SEED_KERNEL="$LEGACY_RELEASE" \
  TEST_CMDLINE='ro quiet' \
  KERNEL_BOOT_ARGS='nopti pti=off' \
  REBOOT_ENABLED=false \
  REBOOT_MAX_COUNT=0 \
    run_bootstrap
) && {
  echo "missing boot args unexpectedly succeeded without reboot" >&2
  exit 1
}
grep -q "grubby --update-kernel=.*/boot/vmlinuz-${LEGACY_RELEASE} --args=nopti pti=off" "$TMP_DIR/bootstrap.log"
grep -q 'PVM kernel boot args configured but host is not running with required boot args yet' "$TMP_DIR/output.log"
if grep -q 'rpm -ivh' "$TMP_DIR/bootstrap.log"; then
  echo "missing boot args reinstalled packages" >&2
  exit 1
fi

# 28. Exhausted boot-args reboot budget fails before drain, install, or GRUB.
(
  TEST_UNAME="$LEGACY_RELEASE" \
  TEST_INITIAL_TAINT='NoSchedule=true ' \
  TEST_SEED_KERNEL="$LEGACY_RELEASE" \
  TEST_SEED_REBOOT_COUNT="boot-args-reboot-count-${LEGACY_RELEASE}" \
  TEST_CMDLINE='ro quiet' \
  KERNEL_BOOT_ARGS='nopti pti=off' \
  REBOOT_ENABLED=true \
  REBOOT_MAX_COUNT=1 \
    run_bootstrap
) && {
  echo "exhausted boot-args budget unexpectedly succeeded" >&2
  exit 1
}
grep -q 'reboot_count=1/1' "$TMP_DIR/output.log"
if grep -Eq 'rpm -ivh|dnf install|grubby|delete pod' "$TMP_DIR/bootstrap.log" "$TMP_DIR/kubectl.log"; then
  echo "exhausted boot-args budget still mutated the host" >&2
  exit 1
fi

# 29. A grub.d drop-in that prints, references an unset variable, and ends
#     with a failing command must not hide a correct GRUB_DEFAULT.
(
  TEST_UNAME="$STOCK_RELEASE" \
  TEST_INITIAL_TAINT='NoSchedule=true ' \
  TEST_DEBIAN_HOST=1 \
  TEST_HOST_HAS_GRUBBY=0 \
  TEST_GRUB_NOISY_DROPIN=1 \
  TEST_INSTALL_SKIP_ARTIFACTS=1 \
  TEST_RPM_RELEASE="$LEGACY_RELEASE" \
  TEST_DEB_RELEASE="$LEGACY_RELEASE" \
  PVM_KERNEL_DEB_PATH="$TMP_DIR/artifacts/linux-image-pvm-host.deb" \
  KERNEL_BOOT_ARGS='nopti pti=off' \
  REBOOT_ENABLED=false \
  REBOOT_MAX_COUNT=0 \
    run_bootstrap
) && {
  echo "noisy grub drop-in unexpectedly succeeded without reboot" >&2
  exit 1
}
if grep -q 'failed to read effective GRUB_DEFAULT\|does not match menuentry' "$TMP_DIR/output.log"; then
  echo "noisy grub drop-in was treated as a GRUB_DEFAULT failure" >&2
  cat "$TMP_DIR/output.log" >&2
  exit 1
fi
grep -q "PVM kernel installed but host is not running it yet" "$TMP_DIR/output.log" || {
  echo "----- noisy drop-in output -----" >&2
  cat "$TMP_DIR/output.log" >&2
  exit 1
}

# 30. Missing initramfs on the boot-args path must fail before reboot.
(
  TEST_UNAME="$LEGACY_RELEASE" \
  TEST_INITIAL_TAINT='NoSchedule=true ' \
  TEST_SEED_KERNEL="$LEGACY_RELEASE" \
  TEST_SEED_KERNEL_NO_INITRAMFS=1 \
  TEST_CMDLINE='ro quiet' \
  KERNEL_BOOT_ARGS='nopti pti=off' \
  REBOOT_ENABLED=true \
  REBOOT_MAX_COUNT=1 \
    run_bootstrap
) && {
  echo "missing initramfs unexpectedly succeeded" >&2
  exit 1
}
grep -q 'initramfs for .* is missing or empty' "$TMP_DIR/output.log"
if grep -Eq 'systemctl reboot|^reboot |grubby --set-default' "$TMP_DIR/bootstrap.log"; then
  echo "missing initramfs reached reboot or set-default" >&2
  exit 1
fi
[ ! -s "$TMP_DIR/lease.state" ]

echo "PVM host bootstrap tests passed"
