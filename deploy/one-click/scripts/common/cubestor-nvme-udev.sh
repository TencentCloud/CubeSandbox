#!/bin/sh
# Run on the host. Only future events are affected; never retrigger live disks.
set -eu
dir=/etc/udev/rules.d
marker='# Managed by CubeSandbox: Cubestor NVMe/TCP'
early=10-cubestor-nvme.rules
late=99-zz-cubestor-nvme.rules
# The first same-named file wins, including a mask pointing to /dev/null.
supports_storage_skip() {
  for base in /etc /run /usr/local/lib /usr/lib /lib; do
    file="$base/udev/rules.d/60-persistent-storage.rules"
    if [ -e "$file" ] || [ -L "$file" ]; then
      [ -f "$file" ] && grep -Eq '^[[:space:]]*ENV[{]UDEV_DISABLE_PERSISTENT_STORAGE_RULES_FLAG[}][[:space:]]*==[[:space:]]*"1"[[:space:]]*,[[:space:]]*GOTO[[:space:]]*=[[:space:]]*"[^"]+"' "$file"
      return $?
    fi
  done
  return 1
}

case ${1:-install} in
  install|remove) ;;
  *) echo "usage: $0 [install|remove]" >&2; exit 2 ;;
esac
for name in "$early" "$late"; do
  if [ -L "$dir/$name" ] || { [ -e "$dir/$name" ] && ! grep -Fxq "$marker" "$dir/$name"; }; then
    echo "Refusing to replace unmanaged $dir/$name" >&2
    exit 1
  fi
done
if [ "${1:-install}" = remove ]; then
  if [ ! -e "$dir/$early" ] && [ ! -e "$dir/$late" ]; then
    exit 0
  fi
  rm -f "$dir/$early" "$dir/$late"
else
  if ! command -v udevadm >/dev/null 2>&1; then
    echo "WARNING: skipping Cubestor NVMe rules, udevadm not found" >&2
    exit 0
  fi
  if ! supports_storage_skip; then
    echo "WARNING: skipping Cubestor NVMe rules, no active 60-persistent-storage.rules with UDEV_DISABLE_PERSISTENT_STORAGE_RULES_FLAG support found" >&2
    exit 0
  fi
  mkdir -p "$dir"
  tmp=$(mktemp -d "$dir/.cubestor.XXXXXX")
  trap 'rm -rf "$tmp"' EXIT
  printf '%s\n' "$marker" > "$tmp/$early"
  cat >> "$tmp/$early" <<'RULE'
# Multipath namespace heads expose subsysnqn via the subsystem parent.
# The controller transport attribute is outside that parent chain.
ACTION=="add|change", SUBSYSTEM=="block", ENV{DEVTYPE}=="disk", KERNEL=="nvme*n*", ATTRS{subsysnqn}=="nqn.2026-11.io.cubestor:*", ENV{CUBESTOR_NVME}="1", ENV{UDEV_DISABLE_PERSISTENT_STORAGE_RULES_FLAG}="1"
RULE
  printf '%s\n' "$marker" > "$tmp/$late"
  cat >> "$tmp/$late" <<'RULE'
# Override the watch set by 60-block.rules without requiring final assignment.
SUBSYSTEM=="block", ENV{CUBESTOR_NVME}=="1", OPTIONS="nowatch", ENV{SYSTEMD_READY}="0"
RULE
  if udevadm --help | grep -Eq '^[[:space:]]*verify[[:space:]]'; then
    udevadm verify "$tmp/$early" "$tmp/$late"
  fi
  for name in "$late" "$early"; do
    chmod 0644 "$tmp/$name"
    mv -f "$tmp/$name" "$dir/$name"
  done
fi
udevadm control --reload
