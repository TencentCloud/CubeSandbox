#!/bin/sh
# Regression tests for deploy/kubernetes/images/scripts/pvm-host-bootstrap.sh
# Covers issue #2485: host mount namespace execution (nsenter --mount + env -i),
# private temp-dir package streaming, post-install modules.dep / initramfs
# self-healing, grubby-bls initrd & default verification, Debian/Ubuntu GRUB
# config generation/drop-in/verification, version sorting & kernel upgrades,
# cluster reboot lease release on pre-reboot failures, and injection defense.
set -eu

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname "$0")" && pwd)"
BOOTSTRAP="${SCRIPT_DIR}/pvm-host-bootstrap.sh"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

assert_eq() {
  got="$1"
  want="$2"
  msg="$3"
  if [ "$got" != "$want" ]; then
    printf 'FAIL: %s (got=%s want=%s)\n' "$msg" "$got" "$want" >&2
    exit 1
  fi
  printf 'ok: %s\n' "$msg"
}

assert_grep() {
  pattern="$1"
  file="$2"
  msg="$3"
  if ! grep -Eq -- "$pattern" "$file"; then
    printf 'FAIL: %s (pattern %s not found in %s)\n' "$msg" "$pattern" "$file" >&2
    cat "$file" >&2
    exit 1
  fi
  printf 'ok: %s\n' "$msg"
}

assert_not_grep() {
  pattern="$1"
  file="$2"
  msg="$3"
  if grep -Eq -- "$pattern" "$file"; then
    printf 'FAIL: %s (unexpected pattern %s in %s)\n' "$msg" "$pattern" "$file" >&2
    cat "$file" >&2
    exit 1
  fi
  printf 'ok: %s\n' "$msg"
}

assert_no_temp_pkg_dirs() {
  msg="$1"
  for d in "$FAKE_HOST"/run/cube-pvm-host-kernel.* "$FAKE_HOST"/tmp/cube-pvm-host-kernel.*; do
    if [ -e "$d" ]; then
      printf 'FAIL: %s (leftover temp dir %s)\n' "$msg" "$d" >&2
      exit 1
    fi
  done
  printf 'ok: %s\n' "$msg"
}

# Build one shared hermetic base-utilities directory so tests never leak host
# rpm/dpkg/dracut/grubby/update-grub binaries regardless of runner distro.
HERMETIC_BIN="$TMP_DIR/hermetic-bin"
mkdir -p "$HERMETIC_BIN"
for tool in basename cat chmod cmp cp date dirname env grep hostname mkdir mktemp mv printf rm sed sh sleep sort tail tr uname; do
  tool_path="$(command -v "$tool" || true)"
  [ -n "$tool_path" ] && ln -sf "$tool_path" "$HERMETIC_BIN/$tool"
done

# Set up a fresh fake host filesystem + stubbed nsenter/tools for one test case.
setup_env() {
  case_dir="$TMP_DIR/$1"
  rm -rf "$case_dir"
  mkdir -p \
    "$case_dir/bin" \
    "$case_dir/host/boot/grub" \
    "$case_dir/host/lib/modules" \
    "$case_dir/host/etc/modules-load.d" \
    "$case_dir/host/etc/udev/rules.d" \
    "$case_dir/host/etc/default/grub.d" \
    "$case_dir/host/run" \
    "$case_dir/host/tmp" \
    "$case_dir/host/var/lib/cube-node-bootstrap" \
    "$case_dir/artifacts" \
    "$case_dir/state"

  FAKE_HOST="$case_dir/host"
  STUB_BIN="$case_dir/bin"
  CMD_LOG="$case_dir/cmd.log"
  NSENTER_LOG="$case_dir/nsenter.log"
  ERR_LOG="$case_dir/err.log"
  STUB_STATE="$case_dir/state"
  : > "$CMD_LOG"
  : > "$NSENTER_LOG"
  : > "$ERR_LOG"

  # Stub nsenter: enforce --target 1 --mount --uts --ipc --net --pid -- env -i
  # with required PATH/DEBIAN_FRONTEND, reject unknown flags or chroot, unset
  # container/LD_PRELOAD, rewrite host paths to $FAKE_HOST, and execute.
  cat > "$STUB_BIN/nsenter" <<'EOF'
#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$NSENTER_LOG"

has_target=0
has_mount=0
has_uts=0
has_ipc=0
has_net=0
has_pid=0
while [ $# -gt 0 ]; do
  case "$1" in
    --target)
      [ "${2:-}" = "1" ] || { printf 'nsenter stub: expected --target 1, got %s\n' "${2:-}" >&2; exit 1; }
      has_target=1
      shift 2
      ;;
    --mount|-m) has_mount=1; shift ;;
    --uts) has_uts=1; shift ;;
    --ipc) has_ipc=1; shift ;;
    --net) has_net=1; shift ;;
    --pid) has_pid=1; shift ;;
    --) shift; break ;;
    *)
      printf 'nsenter stub: unexpected option %s\n' "$1" >&2
      exit 1
      ;;
  esac
done

if [ "$has_target" -ne 1 ] || [ "$has_mount" -ne 1 ] || [ "$has_uts" -ne 1 ] \
  || [ "$has_ipc" -ne 1 ] || [ "$has_net" -ne 1 ] || [ "$has_pid" -ne 1 ]; then
  printf 'nsenter stub: missing required namespace flags\n' >&2
  exit 1
fi
if [ "${1:-}" = "chroot" ]; then
  printf 'nsenter stub: unexpected chroot\n' >&2
  exit 1
fi
if [ "${1:-}" != "env" ] || [ "${2:-}" != "-i" ]; then
  printf 'nsenter stub: expected env -i allowlist, got %s %s\n' "${1:-}" "${2:-}" >&2
  exit 1
fi
shift 2

saw_path=0
saw_noninteractive=0
while [ $# -gt 0 ]; do
  case "$1" in
    PATH=*)
      case "$1" in
        */usr/sbin*:/sbin*|*/usr/sbin:*:/sbin*) saw_path=1 ;;
        *:/usr/sbin:*:/sbin*) saw_path=1 ;;
      esac
      shift
      ;;
    DEBIAN_FRONTEND=noninteractive)
      saw_noninteractive=1
      export DEBIAN_FRONTEND=noninteractive
      shift
      ;;
    HOME=*|LANG=*|LC_ALL=*)
      shift
      ;;
    *=*)
      printf 'nsenter stub: unexpected env assignment %s\n' "$1" >&2
      exit 1
      ;;
    *)
      break
      ;;
  esac
done

if [ "$saw_path" -ne 1 ] || [ "$saw_noninteractive" -ne 1 ]; then
  printf 'nsenter stub: missing required PATH (/usr/sbin:/sbin) or DEBIAN_FRONTEND=noninteractive\n' >&2
  exit 1
fi

unset container || true
unset LD_PRELOAD || true

# Rewrite host root paths inside `/bin/sh ... -c <script>` so the real script
# logic runs against $FAKE_HOST without needing root or mount namespaces.
if [ "${1:-}" = "/bin/sh" ]; then
  shift
  sh_flags=""
  while [ $# -gt 0 ]; do
    case "$1" in
      -c) shift; break ;;
      -*) sh_flags="${sh_flags}${sh_flags:+ }$1"; shift ;;
      *) break ;;
    esac
  done
  script="$1"
  shift
  rewritten="$(printf '%s' "$script" | sed \
    -e "s|/boot/|${FAKE_HOST}/boot/|g" \
    -e "s|#/boot}|#${FAKE_HOST}/boot}|g" \
    -e "s|/lib/modules/|${FAKE_HOST}/lib/modules/|g" \
    -e "s|/etc/|${FAKE_HOST}/etc/|g" \
    -e "s|/var/lib/dpkg/|${FAKE_HOST}/var/lib/dpkg/|g" \
    -e "s|base=\"/run\"|base=\"${FAKE_HOST}/run\"|g" \
    -e "s|base=\"/tmp\"|base=\"${FAKE_HOST}/tmp\"|g")"
  # shellcheck disable=SC2086
  exec /bin/sh $sh_flags -c "$rewritten" "$@"
fi

exec "$@"
EOF
  chmod +x "$STUB_BIN/nsenter"

  cat > "$STUB_BIN/depmod" <<'EOF'
#!/bin/sh
set -eu
[ -z "${container:-}" ] || { printf 'depmod stub: container env leaked (%s)\n' "$container" >&2; exit 1; }
printf 'depmod %s\n' "$*" >> "$CMD_LOG"
[ "${FAIL_DEPMOD:-0}" = "1" ] && exit 1
[ "${NOOP_DEPMOD:-0}" = "1" ] && exit 0
kver="$2"
mkdir -p "$FAKE_HOST/lib/modules/$kver"
printf 'kernel/arch/x86/kvm/kvm-pvm.ko:\n' > "$FAKE_HOST/lib/modules/$kver/modules.dep"
EOF
  chmod +x "$STUB_BIN/depmod"

  cat > "$STUB_BIN/dracut" <<'EOF'
#!/bin/sh
set -eu
[ -z "${container:-}" ] || { printf 'dracut stub: container env leaked (%s)\n' "$container" >&2; exit 1; }
printf 'dracut %s\n' "$*" >> "$CMD_LOG"
[ "${FAIL_DRACUT:-0}" = "1" ] && exit 1
[ "${NOOP_DRACUT:-0}" = "1" ] && exit 0
# dracut -f <out_path> <kver>
out="$2"
printf 'fake-initramfs\n' > "$out"
EOF
  chmod +x "$STUB_BIN/dracut"

  cat > "$STUB_BIN/grubby" <<'EOF'
#!/bin/sh
set -eu
[ -z "${container:-}" ] || { printf 'grubby stub: container env leaked (%s)\n' "$container" >&2; exit 1; }
printf 'grubby %s\n' "$*" >> "$CMD_LOG"

entry_file_for() {
  printf '%s/grubby-entry.%s' "$STUB_STATE" "$(basename "$1")"
}

case "${1:-}" in
  --info=*)
    target="${1#--info=}"
    ef="$(entry_file_for "$target")"
    if [ -f "$ef" ]; then
      cat "$ef"
      exit 0
    fi
    printf 'The param %s is incorrect\n' "$target" >&2
    exit 1
    ;;
  --remove-kernel=*)
    target="${1#--remove-kernel=}"
    rm -f "$(entry_file_for "$target")"
    ;;
  --add-kernel=*)
    k=""
    initrd=""
    args=""
    make_def=0
    for arg in "$@"; do
      case "$arg" in
        --add-kernel=*) k="${arg#--add-kernel=}" ;;
        --initrd=*) initrd="${arg#--initrd=}" ;;
        --args=*) args="${arg#--args=}" ;;
        --make-default) make_def=1 ;;
        --copy-default|--title=*) ;;
        *) printf 'grubby stub: unexpected --add-kernel arg %s\n' "$arg" >&2; exit 1 ;;
      esac
    done
    ef="$(entry_file_for "$k")"
    {
      printf 'index=0\n'
      printf 'kernel="%s"\n' "$k"
      [ -n "$args" ] && printf 'args="%s"\n' "$args"
      [ -n "$initrd" ] && printf 'initrd="%s"\n' "$initrd"
    } > "$ef"
    if [ "$make_def" -eq 1 ]; then
      printf '%s\n' "$k" > "$STUB_STATE/grubby-default"
    fi
    ;;
  --update-kernel=*)
    k="${1#--update-kernel=}"
    shift
    ef="$(entry_file_for "$k")"
    [ -f "$ef" ] || { printf 'grubby stub: update missing entry %s\n' "$k" >&2; exit 1; }
    for arg in "$@"; do
      case "$arg" in
        --initrd=*)
          val="${arg#--initrd=}"
          if [ "${GRUBBY_BLS_NOOP_UPDATE_INITRD:-0}" = "1" ]; then
            # Simulate real grubby-bls sed no-op when BLS conf has no initrd line.
            if ! grep -q '^initrd=' "$ef" || grep -q '^initrd="/boot"$' "$ef"; then
              continue
            fi
          fi
          tmp="$ef.tmp"
          grep -v '^initrd=' "$ef" > "$tmp" || true
          printf 'initrd="%s"\n' "$val" >> "$tmp"
          mv -f "$tmp" "$ef"
          ;;
        --args=*)
          val="${arg#--args=}"
          tmp="$ef.tmp"
          cur="$(sed -n 's/^args="\([^"]*\)"$/\1/p' "$ef" | tail -1)"
          grep -v '^args=' "$ef" > "$tmp" || true
          if [ -n "$cur" ]; then
            printf 'args="%s %s"\n' "$cur" "$val" >> "$tmp"
          else
            printf 'args="%s"\n' "$val" >> "$tmp"
          fi
          mv -f "$tmp" "$ef"
          ;;
        *)
          printf 'grubby stub: unexpected --update-kernel arg %s\n' "$arg" >&2
          exit 1
          ;;
      esac
    done
    ;;
  --set-default)
    [ $# -eq 2 ] || { printf 'grubby stub: --set-default expects 1 arg\n' >&2; exit 1; }
    if [ "${GRUBBY_STUCK_DEFAULT:-}" != "" ]; then
      printf '%s\n' "$GRUBBY_STUCK_DEFAULT" > "$STUB_STATE/grubby-default"
    elif [ "${GRUBBY_DEFAULT_OVERRIDE:-}" != "" ]; then
      printf '%s\n' "$GRUBBY_DEFAULT_OVERRIDE" > "$STUB_STATE/grubby-default"
    else
      printf '%s\n' "$2" > "$STUB_STATE/grubby-default"
    fi
    ;;
  --default-kernel)
    if [ -f "$STUB_STATE/grubby-default" ]; then
      cat "$STUB_STATE/grubby-default"
    fi
    ;;
  *)
    printf 'grubby stub: unexpected args: %s\n' "$*" >&2
    exit 1
    ;;
esac
EOF
  chmod +x "$STUB_BIN/grubby"

  cat > "$STUB_BIN/rpm" <<'EOF'
#!/bin/sh
set -eu
[ -z "${container:-}" ] || { printf 'rpm stub: container env leaked (%s)\n' "$container" >&2; exit 1; }
printf 'rpm %s\n' "$*" >> "$CMD_LOG"
# Verify package was actually streamed into host namespace and is non-empty.
pkg=""
for a in "$@"; do
  pkg="$a"
done
[ -s "$pkg" ] || { printf 'rpm stub: package missing or empty: %s\n' "$pkg" >&2; exit 1; }
if [ -n "${EXPECTED_RPM_SRC:-}" ]; then
  cmp -s "$pkg" "$EXPECTED_RPM_SRC" || { printf 'rpm stub: streamed bytes mismatch\n' >&2; exit 1; }
fi
[ "${FAIL_RPM:-0}" = "1" ] && exit 1

kver="${RPM_INSTALL_KVER:-6.6.117-45.16.cubesandbox.pvm.host.x86_64}"
mkdir -p "$FAKE_HOST/boot" "$FAKE_HOST/lib/modules/$kver"
printf 'fake-vmlinuz\n' > "$FAKE_HOST/boot/vmlinuz-$kver"
if [ "${RPM_POST_COMPLETE:-0}" = "1" ]; then
  printf 'kernel/kvm-pvm.ko:\n' > "$FAKE_HOST/lib/modules/$kver/modules.dep"
  printf 'fake-initramfs\n' > "$FAKE_HOST/boot/initramfs-$kver.img"
  {
    printf 'index=0\n'
    printf 'kernel="%s/boot/vmlinuz-%s"\n' "$FAKE_HOST" "$kver"
    printf 'initrd="%s/boot/initramfs-%s.img"\n' "$FAKE_HOST" "$kver"
    printf 'args="ro"\n'
  } > "$STUB_STATE/grubby-entry.vmlinuz-$kver"
fi
EOF
  chmod +x "$STUB_BIN/rpm"

  cat > "$STUB_BIN/systemctl" <<'EOF'
#!/bin/sh
set -eu
printf 'systemctl %s\n' "$*" >> "$CMD_LOG"
EOF
  chmod +x "$STUB_BIN/systemctl"

  export FAKE_HOST STUB_BIN CMD_LOG NSENTER_LOG ERR_LOG STUB_STATE
}

# Execute production code under real /bin/sh (dash on Ubuntu CI) with a hermetic
# PATH and container=containerd set to verify env -i stripping.
run_with_bootstrap() {
  (
    export PATH="${STUB_BIN}:${HERMETIC_BIN}"
    export HOST_ROOT="${FAKE_HOST}"
    export STATE_DIR="/var/lib/cube-node-bootstrap"
    export DESIRED_KERNEL_PATTERN="${DESIRED_KERNEL_PATTERN:-cubesandbox.pvm.host}"
    export KERNEL_BOOT_ARGS="${KERNEL_BOOT_ARGS-nopti pti=off}"
    export PVM_HOST_BOOTSTRAP_SOURCE_ONLY=1
    export container="containerd"
    /bin/sh -eu -c '. "$0"; eval "$1"' "$BOOTSTRAP" "$1"
  )
}

# Helper to install realistic Debian/Ubuntu update-grub / grub-mkconfig stub.
install_grub_gen_stub() {
  tool_name="$1"
  cat > "$STUB_BIN/$tool_name" <<'EOF'
#!/bin/sh
set -eu
[ -z "${container:-}" ] || { printf 'grub stub: container env leaked (%s)\n' "$container" >&2; exit 1; }
printf '%s %s\n' "$(basename "$0")" "$*" >> "$CMD_LOG"

out="$FAKE_HOST/boot/grub/grub.cfg"
if [ "${1:-}" = "-o" ] && [ -n "${2:-}" ]; then
  out="$2"
fi

GRUB_DEFAULT=""
GRUB_CMDLINE_LINUX=""
GRUB_DISABLE_SUBMENU=""
if [ -f "$FAKE_HOST/etc/default/grub" ]; then
  # shellcheck disable=SC1090
  . "$FAKE_HOST/etc/default/grub"
fi
for dropin in "$FAKE_HOST"/etc/default/grub.d/*.cfg; do
  [ -f "$dropin" ] || continue
  # shellcheck disable=SC1090
  . "$dropin"
done
{
  printf 'GRUB_DEFAULT=%s\n' "$GRUB_DEFAULT"
  printf 'GRUB_CMDLINE_LINUX=%s\n' "$GRUB_CMDLINE_LINUX"
} > "$STUB_STATE/grub-effective"

distro="${GRUB_STUB_DISTRO:-Ubuntu}"
mkdir -p "$(dirname "$out")"
{
  printf '# stub generated grub.cfg\n'
  if [ "${GRUB_OMIT_KERNEL:-0}" != "1" ]; then
    if [ "${GRUB_DISABLE_SUBMENU:-}" != "y" ]; then
      printf "submenu 'Advanced options for %s' \$menuentry_id_option 'gnulinux-advanced' {\n" "$distro"
    fi
    for v in "$FAKE_HOST"/boot/vmlinuz-*; do
      [ -s "$v" ] || continue
      kv="${v##*/vmlinuz-}"
      printf "\tmenuentry '%s, with Linux %s (recovery mode)' --class gnu-linux {\n" "$distro" "$kv"
      printf "\t\tlinux /boot/vmlinuz-%s root=/dev/vda1 recovery nomodeset\n" "$kv"
      printf "\t\tinitrd /boot/initrd.img-%s\n" "$kv"
      printf "\t}\n"
      printf "\tmenuentry '%s, with Linux %s' --class gnu-linux {\n" "$distro" "$kv"
      printf "\t\tlinux /boot/vmlinuz-%s root=/dev/vda1 %s\n" "$kv" "$GRUB_CMDLINE_LINUX"
      if [ "${GRUB_OMIT_INITRD:-0}" != "1" ]; then
        printf "\t\tinitrd /boot/initrd.img-%s\n" "$kv"
      fi
      printf "\t}\n"
    done
    if [ "${GRUB_DISABLE_SUBMENU:-}" != "y" ]; then
      printf "}\n"
    fi
  fi
} > "$out"
EOF
  chmod +x "$STUB_BIN/$tool_name"
}

KVER="6.6.117-45.16.cubesandbox.pvm.host.x86_64"

# --- Test 1: Issue #2485 exact scenario (silent %posttrans failure recovery) ---
setup_env case_issue_2485
RPM_SRC="$TMP_DIR/case_issue_2485/artifacts/kernel-pvm-host.rpm"
printf 'fake-rpm-bytes-2485\n' > "$RPM_SRC"
(
  export PVM_KERNEL_RPM_PATH="$RPM_SRC"
  export EXPECTED_RPM_SRC="$RPM_SRC"
  export RPM_POST_COMPLETE=0
  run_with_bootstrap 'install_kernel && ensure_kernel_artifacts && configure_bootloader'
)

assert_grep '--target 1 --mount --uts --ipc --net --pid -- env -i' "$NSENTER_LOG" \
  "nsenter enters host mount namespace with sanitized env -i"
assert_not_grep 'chroot' "$NSENTER_LOG" \
  "nsenter never falls back to chroot"
assert_no_temp_pkg_dirs "private temp rpm dir cleaned up after install"
assert_eq "$(cat "$FAKE_HOST/var/lib/cube-node-bootstrap/pvm-kernel-installed")" "installed" \
  "pvm-kernel-installed sentinel written"
assert_not_grep '^rpm -Uvh' "$CMD_LOG" "rpm -Uvh never called (fallback kernel preserved)"
assert_grep "^depmod -a ${KVER}$" "$CMD_LOG" \
  "depmod -a invoked when modules.dep is missing"
assert_grep "^dracut -f .*/boot/initramfs-${KVER}\.img ${KVER}$" "$CMD_LOG" \
  "dracut -f invoked when initramfs is missing"
assert_grep "^grubby --add-kernel=.*/boot/vmlinuz-${KVER} --initrd=.*/boot/initramfs-${KVER}\.img --args=nopti pti=off --copy-default --title=" "$CMD_LOG" \
  "grubby --add-kernel adds entry with initrd and boot args without premature --make-default"
assert_not_grep '--make-default' "$CMD_LOG" \
  "grubby --make-default not used before verification"
assert_grep "^grubby --set-default .*/boot/vmlinuz-${KVER}$" "$CMD_LOG" \
  "grubby --set-default selects PVM kernel after verification"
[ -s "$FAKE_HOST/lib/modules/$KVER/modules.dep" ] || { echo "FAIL: modules.dep missing" >&2; exit 1; }
[ -s "$FAKE_HOST/boot/initramfs-$KVER.img" ] || { echo "FAIL: initramfs missing" >&2; exit 1; }
assert_eq "$(cat "$FAKE_HOST/etc/modules-load.d/kvm-pvm.conf")" "kvm_pvm" "kvm-pvm.conf written"
assert_eq "$(cat "$FAKE_HOST/etc/udev/rules.d/99-kvm.rules")" 'KERNEL=="kvm", MODE="0666"' "99-kvm.rules written"

# --- Test 2: Happy path when kernel-install already generated everything ---
setup_env case_happy_path
RPM_SRC="$TMP_DIR/case_happy_path/artifacts/kernel-pvm-host.rpm"
printf 'fake-rpm-bytes-happy\n' > "$RPM_SRC"
(
  export PVM_KERNEL_RPM_PATH="$RPM_SRC"
  export EXPECTED_RPM_SRC="$RPM_SRC"
  export RPM_POST_COMPLETE=1
  run_with_bootstrap 'install_kernel && ensure_kernel_artifacts && configure_bootloader'
)
assert_not_grep '^depmod ' "$CMD_LOG" "depmod skipped when modules.dep already exists"
assert_not_grep '^dracut ' "$CMD_LOG" "dracut skipped when initramfs already exists"
assert_not_grep '^grubby --add-kernel' "$CMD_LOG" "grubby --add-kernel skipped when entry already exists"
assert_grep "^grubby --update-kernel=.*/boot/vmlinuz-${KVER} --args=nopti pti=off$" "$CMD_LOG" \
  "grubby --update-kernel appends missing boot args on existing entry"
assert_grep "^grubby --set-default .*/boot/vmlinuz-${KVER}$" "$CMD_LOG" "grubby --set-default runs on happy path"

# --- Test 3: grubby-bls separate /boot initrd="/boot" & silent no-op recovery ---
setup_env case_grubby_bls_noop
mkdir -p "$FAKE_HOST/lib/modules/$KVER"
printf 'fake-vmlinuz\n' > "$FAKE_HOST/boot/vmlinuz-$KVER"
printf 'kernel/kvm-pvm.ko:\n' > "$FAKE_HOST/lib/modules/$KVER/modules.dep"
printf 'fake-initramfs\n' > "$FAKE_HOST/boot/initramfs-$KVER.img"
{
  printf 'index=0\n'
  printf 'kernel="%s/boot/vmlinuz-%s"\n' "$FAKE_HOST" "$KVER"
  printf 'initrd="/boot"\n'
} > "$STUB_STATE/grubby-entry.vmlinuz-$KVER"
(
  export GRUBBY_BLS_NOOP_UPDATE_INITRD=1
  export GRUBBY_DEFAULT_OVERRIDE="/vmlinuz-${KVER}"
  run_with_bootstrap 'configure_bootloader'
)
assert_grep "^grubby --remove-kernel=.*/boot/vmlinuz-${KVER}$" "$CMD_LOG" \
  "grubby-bls no-op on initrd=/boot triggers remove+add entry recreation"
assert_grep "^grubby --add-kernel=.*/boot/vmlinuz-${KVER} --initrd=.*/boot/initramfs-${KVER}\.img" "$CMD_LOG" \
  "grubby recreates BLS entry with real initrd"
printf 'ok: separate /boot default-kernel (/vmlinuz-<kver>) accepted\n'

# --- Test 4: Upgrade picks newer /lib/modules/<kver>/vmlinuz over older /boot & ignores backups ---
setup_env case_upgrade_and_backups
OLD_KVER="6.6.69-1.2.cubesandbox.pvm.host.x86_64"
mkdir -p "$FAKE_HOST/lib/modules/$OLD_KVER" "$FAKE_HOST/lib/modules/$KVER"
printf 'old\n' > "$FAKE_HOST/boot/vmlinuz-$OLD_KVER"
printf 'ok\n' > "$FAKE_HOST/lib/modules/$OLD_KVER/modules.dep"
printf 'ok\n' > "$FAKE_HOST/boot/initramfs-$OLD_KVER.img"
printf 'backup\n' > "$FAKE_HOST/boot/vmlinuz-${KVER}.old"
printf 'backup\n' > "$FAKE_HOST/boot/vmlinuz-${KVER}.rpmsave"
printf 'new-from-modules\n' > "$FAKE_HOST/lib/modules/$KVER/vmlinuz"
run_with_bootstrap 'ensure_kernel_artifacts && configure_bootloader'
[ -s "$FAKE_HOST/boot/vmlinuz-$KVER" ] || { echo "FAIL: newer /lib/modules vmlinuz not copied to /boot" >&2; exit 1; }
assert_grep "^depmod -a ${KVER}$" "$CMD_LOG" "upgrade selects 6.6.117 from /lib/modules over 6.6.69 in /boot and ignores .old/.rpmsave"
assert_grep "^grubby --set-default .*/boot/vmlinuz-${KVER}$" "$CMD_LOG" "grubby selects upgraded 6.6.117"

# --- Test 5: depmod_ran=1 forces initramfs rebuild even when stale initramfs exists ---
setup_env case_depmod_rebuilds_initramfs
mkdir -p "$FAKE_HOST/lib/modules/$KVER"
printf 'fake-vmlinuz\n' > "$FAKE_HOST/boot/vmlinuz-$KVER"
printf 'stale-initramfs\n' > "$FAKE_HOST/boot/initramfs-$KVER.img"
run_with_bootstrap 'ensure_kernel_artifacts'
assert_grep "^depmod -a ${KVER}$" "$CMD_LOG" "depmod runs when modules.dep missing"
assert_grep "^dracut -f .*/boot/initramfs-${KVER}\.img ${KVER}$" "$CMD_LOG" \
  "dracut rebuilds initramfs when depmod_ran=1 despite pre-existing initramfs"

# --- Test 6: Fail-closed checks with verified diagnostic messages ---
setup_env case_fail_closed
printf 'fake-vmlinuz\n' > "$FAKE_HOST/boot/vmlinuz-$KVER"
if run_with_bootstrap 'ensure_kernel_artifacts' 2>"$ERR_LOG"; then
  echo "FAIL: ensure_kernel_artifacts unexpectedly passed with missing /lib/modules/<kver>" >&2
  exit 1
fi
assert_grep "/lib/modules/${KVER} directory is missing" "$ERR_LOG" \
  "ensure_kernel_artifacts fails closed when /lib/modules/<kver> is absent"

mkdir -p "$FAKE_HOST/lib/modules/$KVER"
if ( export FAIL_DEPMOD=1; run_with_bootstrap 'ensure_kernel_artifacts' ) 2>"$ERR_LOG"; then
  echo "FAIL: ensure_kernel_artifacts unexpectedly passed when depmod failed" >&2
  exit 1
fi
assert_not_grep '^dracut ' "$CMD_LOG" "dracut not called after depmod failure"

if ( export NOOP_DEPMOD=1; run_with_bootstrap 'ensure_kernel_artifacts' ) 2>"$ERR_LOG"; then
  echo "FAIL: ensure_kernel_artifacts unexpectedly passed with missing modules.dep" >&2
  exit 1
fi
assert_grep "modules\.dep is missing or empty after depmod" "$ERR_LOG" \
  "ensure_kernel_artifacts fails when modules.dep stays missing"

printf 'kernel/kvm-pvm.ko:\n' > "$FAKE_HOST/lib/modules/$KVER/modules.dep"
if ( export NOOP_DRACUT=1; run_with_bootstrap 'ensure_kernel_artifacts' ) 2>"$ERR_LOG"; then
  echo "FAIL: ensure_kernel_artifacts unexpectedly passed with missing initramfs" >&2
  exit 1
fi
assert_grep "initramfs for ${KVER} is missing or empty" "$ERR_LOG" \
  "ensure_kernel_artifacts fails when initramfs stays missing"

rm -f "$STUB_BIN/dracut"
if run_with_bootstrap 'ensure_kernel_artifacts' 2>"$ERR_LOG"; then
  echo "FAIL: ensure_kernel_artifacts unexpectedly passed without any initramfs generator" >&2
  exit 1
fi
assert_grep "no initramfs generator" "$ERR_LOG" \
  "ensure_kernel_artifacts fails closed when no initramfs generator is available"

printf 'fake-initramfs\n' > "$FAKE_HOST/boot/initramfs-$KVER.img"
if ( export GRUBBY_STUCK_DEFAULT="/boot/vmlinuz-5.10.0-60.67.0.96.ule3.x86_64"; run_with_bootstrap 'configure_bootloader' ) 2>"$ERR_LOG"; then
  echo "FAIL: configure_bootloader unexpectedly passed on grubby default-kernel mismatch" >&2
  exit 1
fi
assert_grep "grubby default kernel mismatch" "$ERR_LOG" \
  "configure_bootloader fails on grubby --default-kernel mismatch"

# --- Test 7: install_kernel failure cleanup + dual-package Debian host with rpm installed ---
setup_env case_install_cleanup_and_distro
RPM_SRC="$TMP_DIR/case_install_cleanup_and_distro/artifacts/kernel-pvm-host.rpm"
DEB_SRC="$TMP_DIR/case_install_cleanup_and_distro/artifacts/linux-image-pvm-host.deb"
printf 'fake-rpm-fail\n' > "$RPM_SRC"
printf 'fake-deb-ok\n' > "$DEB_SRC"
if (
  export PVM_KERNEL_RPM_PATH="$RPM_SRC"
  export PVM_KERNEL_DEB_PATH="$DEB_SRC"
  export EXPECTED_RPM_SRC="$RPM_SRC"
  export FAIL_RPM=1
  run_with_bootstrap 'install_kernel'
) 2>"$ERR_LOG"; then
  echo "FAIL: install_kernel unexpectedly succeeded when rpm failed" >&2
  exit 1
fi
assert_no_temp_pkg_dirs "temp rpm dir cleaned up on rpm failure"
[ ! -f "$FAKE_HOST/var/lib/cube-node-bootstrap/pvm-kernel-installed" ] || {
  echo "FAIL: pvm-kernel-installed written despite rpm failure" >&2
  exit 1
}

# Simulate Debian/Ubuntu host that ALSO has rpm installed (/var/lib/dpkg/status present).
mkdir -p "$FAKE_HOST/var/lib/dpkg"
printf 'Package: base-files\n' > "$FAKE_HOST/var/lib/dpkg/status"
cat > "$STUB_BIN/dpkg" <<'EOF'
#!/bin/sh
set -eu
[ -z "${container:-}" ] || { printf 'dpkg stub: container env leaked (%s)\n' "$container" >&2; exit 1; }
[ "${DEBIAN_FRONTEND:-}" = "noninteractive" ] || { printf 'dpkg stub: DEBIAN_FRONTEND not noninteractive\n' >&2; exit 1; }
printf 'dpkg %s\n' "$*" >> "$CMD_LOG"
pkg=""
for a in "$@"; do
  pkg="$a"
done
[ -s "$pkg" ] || { printf 'dpkg stub: package missing or empty\n' >&2; exit 1; }
cmp -s "$pkg" "$EXPECTED_DEB_SRC" || { printf 'dpkg stub: streamed deb bytes mismatch\n' >&2; exit 1; }
EOF
chmod +x "$STUB_BIN/dpkg"
: > "$CMD_LOG"
(
  export PVM_KERNEL_RPM_PATH="$RPM_SRC"
  export PVM_KERNEL_DEB_PATH="$DEB_SRC"
  export EXPECTED_DEB_SRC="$DEB_SRC"
  run_with_bootstrap 'install_kernel'
)
assert_grep '^dpkg -i --force-confold ' "$CMD_LOG" \
  "Debian host with rpm binary installed still selects dpkg via /var/lib/dpkg/status"
assert_not_grep '^rpm ' "$CMD_LOG" "rpm not invoked on Debian host"
assert_no_temp_pkg_dirs "temp deb dir cleaned up after dpkg install"

# --- Test 8: Debian/Ubuntu GRUB path (distro detection, drop-in override, idempotency, -u & 0-byte initrd, grub-mkconfig) ---
setup_env case_debian_grub
rm -f "$STUB_BIN/rpm" "$STUB_BIN/dracut" "$STUB_BIN/grubby"
DEB_SRC="$TMP_DIR/case_debian_grub/artifacts/linux-image-pvm-host.deb"
DEB_KVER="6.6.117-45.16.cubesandbox.pvm.host"
printf 'fake-deb-bytes\n' > "$DEB_SRC"
mkdir -p "$FAKE_HOST/var/lib/dpkg"
printf 'Package: base-files\n' > "$FAKE_HOST/var/lib/dpkg/status"
printf "GRUB_DEFAULT=0\nGRUB_CMDLINE_LINUX='quiet'\n" > "$FAKE_HOST/etc/default/grub"
# Cloud-image drop-in that overrides GRUB_CMDLINE_LINUX to verify 99-cubesandbox-pvm.cfg wins.
printf 'GRUB_CMDLINE_LINUX="console=ttyS0"\n' > "$FAKE_HOST/etc/default/grub.d/50-cloudimg-settings.cfg"
printf 'NAME="Debian GNU/Linux"\n' > "$FAKE_HOST/etc/os-release"

cat > "$STUB_BIN/dpkg" <<'EOF'
#!/bin/sh
set -eu
printf 'dpkg %s\n' "$*" >> "$CMD_LOG"
kver="6.6.117-45.16.cubesandbox.pvm.host"
mkdir -p "$FAKE_HOST/boot" "$FAKE_HOST/lib/modules/$kver"
printf 'fake-vmlinuz\n' > "$FAKE_HOST/boot/vmlinuz-$kver"
# Leave a 0-byte initrd to verify update-initramfs removes it and uses -c.
: > "$FAKE_HOST/boot/initrd.img-$kver"
EOF
cat > "$STUB_BIN/update-initramfs" <<'EOF'
#!/bin/sh
set -eu
printf 'update-initramfs %s\n' "$*" >> "$CMD_LOG"
kver="$3"
printf 'fake-initrd\n' > "$FAKE_HOST/boot/initrd.img-$kver"
EOF
chmod +x "$STUB_BIN/dpkg" "$STUB_BIN/update-initramfs"
install_grub_gen_stub update-grub

(
  export PVM_KERNEL_RPM_PATH="$TMP_DIR/case_debian_grub/artifacts/missing.rpm"
  export PVM_KERNEL_DEB_PATH="$DEB_SRC"
  export GRUB_STUB_DISTRO="Debian GNU/Linux"
  run_with_bootstrap 'install_kernel && ensure_kernel_artifacts && configure_bootloader && configure_bootloader'
)
assert_grep "^depmod -a ${DEB_KVER}$" "$CMD_LOG" "depmod runs on deb path when modules.dep missing"
assert_grep "^update-initramfs -c -k ${DEB_KVER}$" "$CMD_LOG" \
  "0-byte initrd.img removed so update-initramfs uses -c"
assert_grep '^update-grub ' "$CMD_LOG" "update-grub runs on deb path"
assert_grep "GRUB_DEFAULT=Advanced options for Debian GNU/Linux>Debian GNU/Linux, with Linux ${DEB_KVER}" "$STUB_STATE/grub-effective" \
  "Debian non-Ubuntu GRUB submenu/menuentry derived from grub.cfg"
assert_grep 'GRUB_CMDLINE_LINUX=console=ttyS0 nopti pti=off$' "$STUB_STATE/grub-effective" \
  "99-cubesandbox-pvm.cfg drop-in survives 50-cloudimg-settings.cfg without duplicating args"
assert_grep 'GRUB_CMDLINE_LINUX="quiet nopti pti=off"$' "$FAKE_HOST/etc/default/grub" \
  "single-quoted GRUB_CMDLINE_LINUX updated idempotently across repeated runs"
assert_no_temp_pkg_dirs "temp deb dir cleaned up on Debian path"

# Verify update-initramfs -u is used when stale non-empty initrd exists and depmod_ran=1.
rm -f "$FAKE_HOST/lib/modules/$DEB_KVER/modules.dep"
: > "$CMD_LOG"
run_with_bootstrap 'ensure_kernel_artifacts'
assert_grep "^update-initramfs -u -k ${DEB_KVER}$" "$CMD_LOG" \
  "update-initramfs -u runs when non-empty initrd exists and depmod_ran=1"

# Verify grub-mkconfig fallback + GRUB_DISABLE_SUBMENU=y + fail-closed on missing initrd in grub.cfg.
rm -f "$STUB_BIN/update-grub"
install_grub_gen_stub grub-mkconfig
printf 'GRUB_DISABLE_SUBMENU=y\n' >> "$FAKE_HOST/etc/default/grub"
: > "$CMD_LOG"
(
  export GRUB_STUB_DISTRO="Debian GNU/Linux"
  run_with_bootstrap 'configure_bootloader'
)
assert_grep '^grub-mkconfig -o .*/boot/grub/grub\.cfg$' "$CMD_LOG" "grub-mkconfig fallback invoked"
assert_grep "^GRUB_DEFAULT=Debian GNU/Linux, with Linux ${DEB_KVER}$" "$STUB_STATE/grub-effective" \
  "top-level menuentry selected when GRUB_DISABLE_SUBMENU=y"

if ( export GRUB_OMIT_INITRD=1; run_with_bootstrap 'configure_bootloader' ) 2>"$ERR_LOG"; then
  echo "FAIL: configure_bootloader unexpectedly passed when grub.cfg omitted initrd" >&2
  exit 1
fi
assert_grep "missing initrd initrd\.img-${DEB_KVER}" "$ERR_LOG" \
  "configure_bootloader fails closed when grub.cfg entry lacks initrd"

# --- Test 9: mkinitrd fallback ---
setup_env case_mkinitrd
rm -f "$STUB_BIN/dracut"
cat > "$STUB_BIN/mkinitrd" <<'EOF'
#!/bin/sh
set -eu
printf 'mkinitrd %s\n' "$*" >> "$CMD_LOG"
printf 'fake-mkinitrd\n' > "$2"
EOF
chmod +x "$STUB_BIN/mkinitrd"
mkdir -p "$FAKE_HOST/lib/modules/$KVER"
printf 'fake-vmlinuz\n' > "$FAKE_HOST/boot/vmlinuz-$KVER"
printf 'kernel/kvm-pvm.ko:\n' > "$FAKE_HOST/lib/modules/$KVER/modules.dep"
run_with_bootstrap 'ensure_kernel_artifacts'
assert_grep "^mkinitrd -f .*/boot/initramfs-${KVER}\.img ${KVER}$" "$CMD_LOG" "mkinitrd fallback invoked"

# --- Test 10: Security injection tests (DESIRED_KERNEL_PATTERN & KERNEL_BOOT_ARGS) ---
setup_env case_injection
PWN_MARKER="$TMP_DIR/pwned"
if (
  export DESIRED_KERNEL_PATTERN="\$(touch ${PWN_MARKER})"
  run_with_bootstrap 'ensure_kernel_artifacts'
) 2>"$ERR_LOG"; then
  echo "FAIL: injection pattern unexpectedly succeeded" >&2
  exit 1
fi
[ ! -e "$PWN_MARKER" ] || { echo "FAIL: pattern command injection executed!" >&2; exit 1; }
assert_grep "invalid DESIRED_KERNEL_PATTERN" "$ERR_LOG" "metacharacters in DESIRED_KERNEL_PATTERN rejected"

if (
  export DESIRED_KERNEL_PATTERN="/../../tmp/evil"
  run_with_bootstrap 'ensure_kernel_artifacts'
) 2>"$ERR_LOG"; then
  echo "FAIL: path traversal pattern unexpectedly succeeded" >&2
  exit 1
fi
assert_grep "invalid DESIRED_KERNEL_PATTERN" "$ERR_LOG" "path traversal in DESIRED_KERNEL_PATTERN rejected"

if (
  export KERNEL_BOOT_ARGS="nopti|;e touch ${PWN_MARKER};s|a|a"
  run_with_bootstrap 'configure_bootloader'
) 2>"$ERR_LOG"; then
  echo "FAIL: sed injection boot args unexpectedly succeeded" >&2
  exit 1
fi
[ ! -e "$PWN_MARKER" ] || { echo "FAIL: sed command injection executed!" >&2; exit 1; }
assert_grep "invalid KERNEL_BOOT_ARGS" "$ERR_LOG" "sed metacharacters in KERNEL_BOOT_ARGS rejected"

if (
  export KERNEL_BOOT_ARGS="nopti \$(touch ${PWN_MARKER})"
  run_with_bootstrap 'configure_bootloader'
) 2>"$ERR_LOG"; then
  echo "FAIL: shell injection boot args unexpectedly succeeded" >&2
  exit 1
fi
[ ! -e "$PWN_MARKER" ] || { echo "FAIL: boot args shell injection executed!" >&2; exit 1; }
assert_grep "invalid KERNEL_BOOT_ARGS" "$ERR_LOG" "shell substitution in KERNEL_BOOT_ARGS rejected"

# --- Test 11: End-to-end main() - lease released on pre-reboot failure, fast path, boot-args path, budget exhausted ---
setup_env case_main_e2e
RPM_SRC="$TMP_DIR/case_main_e2e/artifacts/kernel-pvm-host.rpm"
printf 'fake-rpm-e2e\n' > "$RPM_SRC"
cat > "$STUB_BIN/uname" <<'EOF'
#!/bin/sh
printf '%s\n' "${FAKE_UNAME:-5.10.0-60.67.0.96.ule3.x86_64}"
EOF
chmod +x "$STUB_BIN/uname"

# Stub kubectl for Lease acquire/release testing.
cat > "$STUB_BIN/kubectl" <<'EOF'
#!/bin/sh
set -eu
printf 'kubectl %s\n' "$*" >> "$CMD_LOG"
case "$*" in
  *" get lease "*-o\ jsonpath=\{.spec.holderIdentity\})
    [ -f "$STUB_STATE/lease-holder" ] && cat "$STUB_STATE/lease-holder" || true
    ;;
  *" get lease "*-o\ jsonpath=\{.spec.renewTime\})
    [ -f "$STUB_STATE/lease-renew" ] && cat "$STUB_STATE/lease-renew" || true
    ;;
  *" get lease "*)
    [ -f "$STUB_STATE/lease-exists" ] || exit 1
    ;;
  *" apply -f -"*)
    cat >/dev/null
    : > "$STUB_STATE/lease-exists"
    : > "$STUB_STATE/lease-holder"
    ;;
  *" patch lease "*"--type json"*)
    printf '%s' "${NODE_NAME:-test-node}" > "$STUB_STATE/lease-holder"
    date -u +%Y-%m-%dT%H:%M:%S.000000Z > "$STUB_STATE/lease-renew"
    ;;
  *" patch lease "*"--type merge"*)
    : > "$STUB_STATE/lease-holder"
    ;;
esac
EOF
chmod +x "$STUB_BIN/kubectl"

# 11a: dracut failure must NOT reboot, must NOT increment reboot-count, and MUST release lease.
if (
  export PATH="${STUB_BIN}:${HERMETIC_BIN}"
  export HOST_ROOT="${FAKE_HOST}"
  export STATE_DIR="/var/lib/cube-node-bootstrap"
  export PVM_KERNEL_RPM_PATH="$RPM_SRC"
  export PVM_ENABLED="1"
  export DESIRED_KERNEL_PATTERN="cubesandbox.pvm.host"
  export KERNEL_BOOT_ARGS="nopti pti=off"
  export REBOOT_COORDINATED="true"
  export NODE_NAME="node-fail-1"
  export STARTUP_GATE_ENABLED="false"
  export REBOOT_WAIT_SECONDS=1
  export FAIL_DRACUT=1
  /bin/sh "$BOOTSTRAP"
) 2>"$ERR_LOG"; then
  echo "FAIL: main() unexpectedly succeeded when dracut failed" >&2
  exit 1
fi
[ ! -f "$FAKE_HOST/var/lib/cube-node-bootstrap/reboot-count" ] || {
  echo "FAIL: reboot-count incremented despite dracut failure" >&2
  exit 1
}
assert_not_grep '^systemctl reboot' "$CMD_LOG" "node is NOT rebooted when dracut fails"
assert_eq "$(cat "$STUB_STATE/lease-holder")" "" "cluster reboot lease released via EXIT trap on dracut failure"

# 11b: Exhausted reboot-count=1/1 fails fast without acquiring lease or reinstalling rpm.
printf '1\n' > "$FAKE_HOST/var/lib/cube-node-bootstrap/reboot-count"
: > "$CMD_LOG"
if (
  export PATH="${STUB_BIN}:${HERMETIC_BIN}"
  export HOST_ROOT="${FAKE_HOST}"
  export STATE_DIR="/var/lib/cube-node-bootstrap"
  export PVM_KERNEL_RPM_PATH="$RPM_SRC"
  export PVM_ENABLED="1"
  export DESIRED_KERNEL_PATTERN="cubesandbox.pvm.host"
  export KERNEL_BOOT_ARGS="nopti pti=off"
  export REBOOT_COORDINATED="true"
  export REBOOT_MAX_COUNT="1"
  export NODE_NAME="node-exhausted"
  export STARTUP_GATE_ENABLED="false"
  /bin/sh "$BOOTSTRAP"
) 2>"$ERR_LOG"; then
  echo "FAIL: main() unexpectedly succeeded when reboot budget was exhausted" >&2
  exit 1
fi
assert_grep "reboot_count=1/1" "$ERR_LOG" "exhausted reboot budget reports reboot_count=1/1"
assert_not_grep '^kubectl .* patch lease' "$CMD_LOG" "exhausted reboot budget does not acquire lease"
assert_not_grep '^rpm ' "$CMD_LOG" "exhausted reboot budget skips redundant rpm reinstall"

# 11c: Fast path on ready PVM kernel creates fresh STATE_DIR, clears stale reboot-count, writes pvm-host-ready.
rm -rf "$FAKE_HOST/var/lib/cube-node-bootstrap"
: > "$CMD_LOG"
: > "$NSENTER_LOG"
(
  export PATH="${STUB_BIN}:${HERMETIC_BIN}"
  export HOST_ROOT="${FAKE_HOST}"
  export STATE_DIR="/var/lib/cube-node-bootstrap"
  export PVM_ENABLED="1"
  export FAKE_UNAME="$KVER"
  export DESIRED_KERNEL_PATTERN="cubesandbox.pvm.host"
  export KERNEL_BOOT_ARGS=""
  export REBOOT_COORDINATED="false"
  export STARTUP_GATE_ENABLED="false"
  /bin/sh "$BOOTSTRAP"
)
[ -f "$FAKE_HOST/var/lib/cube-node-bootstrap/pvm-host-ready" ] || {
  echo "FAIL: fast path did not write pvm-host-ready" >&2
  exit 1
}
[ ! -s "$NSENTER_LOG" ] || { echo "FAIL: fast path unexpectedly invoked nsenter" >&2; exit 1; }
printf 'ok: fast path creates STATE_DIR, writes pvm-host-ready, and skips nsenter\n'

# 11d: Running PVM kernel with missing boot args uses boot-args-reboot-count (not install_kernel).
mkdir -p "$FAKE_HOST/boot" "$FAKE_HOST/lib/modules/$KVER"
printf 'fake-vmlinuz\n' > "$FAKE_HOST/boot/vmlinuz-$KVER"
printf 'fake-initramfs\n' > "$FAKE_HOST/boot/initramfs-$KVER.img"
: > "$CMD_LOG"
if (
  export PATH="${STUB_BIN}:${HERMETIC_BIN}"
  export HOST_ROOT="${FAKE_HOST}"
  export STATE_DIR="/var/lib/cube-node-bootstrap"
  export PVM_ENABLED="1"
  export FAKE_UNAME="$KVER"
  export DESIRED_KERNEL_PATTERN="cubesandbox.pvm.host"
  export KERNEL_BOOT_ARGS="cube_test_missing_arg"
  export REBOOT_COORDINATED="true"
  export REBOOT_ENABLED="false"
  export NODE_NAME="node-boot-args"
  export STARTUP_GATE_ENABLED="false"
  /bin/sh "$BOOTSTRAP"
) 2>"$ERR_LOG"; then
  echo "FAIL: boot-args path unexpectedly succeeded when REBOOT_ENABLED=false" >&2
  exit 1
fi
assert_not_grep '^rpm ' "$CMD_LOG" "boot-args path skips install_kernel"
assert_grep "^grubby --add-kernel=.*/boot/vmlinuz-${KVER}" "$CMD_LOG" "boot-args path configures bootloader"
assert_grep "reboot_enabled=false" "$ERR_LOG" "boot-args path fails with reboot_enabled=false"
assert_eq "$(cat "$STUB_STATE/lease-holder")" "" "lease released on REBOOT_ENABLED=false exit"

echo "All pvm-host-bootstrap tests passed"
