#!/bin/sh
set -eu
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
helper="$(dirname "$0")/../scripts/common/cubestor-nvme-udev.sh"
# Exercise host paths in a disposable tree, without contacting udev.
sed "s|^dir=/etc/udev/rules.d$|dir=$tmp/rules|; s|file=|file=$tmp|" "$helper" > "$tmp/helper"
grep -Fxq "dir=$tmp/rules" "$tmp/helper"
cat >"$tmp/udevadm" <<'MOCK'
#!/bin/sh
case "$1" in
  --help) echo "  ${MOCK_COMMAND:-verify}   Check rules" ;;
  verify) test -s "$2" && test -s "$3" && touch "$MOCK_VERIFIED" ;;
  control) test "$2" = --reload && touch "$MOCK_RELOAD" ;;
  *) exit 1 ;;
esac
MOCK
chmod +x "$tmp/udevadm"
export PATH="$tmp:$PATH"
export MOCK_RELOAD="$tmp/reloaded"
export MOCK_VERIFIED="$tmp/verified"
early=$tmp/rules/10-cubestor-nvme.rules
late=$tmp/rules/99-zz-cubestor-nvme.rules
vendor=$tmp/usr/lib/udev/rules.d/60-persistent-storage.rules
override=$tmp/etc/udev/rules.d/60-persistent-storage.rules
mkdir -p "$(dirname "$vendor")" "$(dirname "$override")"
expect_skip() {
  sh "$tmp/helper" 2>"$tmp/warning"
  grep -Fq "WARNING: skipping" "$tmp/warning"
  grep -Fq "$1" "$tmp/warning"
  test ! -e "$early"
  test ! -e "$late"
  test ! -e "$MOCK_RELOAD"
}
flag=UDEV_DISABLE_PERSISTENT_STORAGE_RULES_FLAG
expect_skip "$flag"
cat > "$vendor" <<'RULE'
ENV{UDEV_DISABLE_PERSISTENT_STORAGE_RULES_FLAG}=="1", GOTO="persistent_storage_end"
LABEL="persistent_storage_end"
RULE
sed 's/^/# /' "$vendor" > "$override"
expect_skip "$flag"
ln -sf /dev/null "$override"
expect_skip "$flag"
unlink "$override"
MOCK_COMMAND=test sh "$tmp/helper"
test -e "$MOCK_RELOAD"
test ! -e "$MOCK_VERIFIED"
sh "$tmp/helper"
test -e "$MOCK_VERIFIED"
grep -Fq 'ATTRS{subsysnqn}=="nqn.2026-11.io.cubestor:*"' "$early"
if grep -Fq 'ATTRS{transport}' "$early" "$late"; then
  echo "NVMe multipath namespace heads cannot match controller transport" >&2
  exit 1
fi
if grep -Fq nowatch "$early"; then exit 1; fi
grep -Fq 'OPTIONS="nowatch"' "$late"
grep -Fq 'ENV{SYSTEMD_READY}="0"' "$late"
unlink "$MOCK_RELOAD"
sh "$tmp/helper" remove
test ! -e "$early"
test ! -e "$late"
test -e "$MOCK_RELOAD"
unlink "$MOCK_RELOAD"
sh "$tmp/helper" remove
test ! -e "$MOCK_RELOAD"
echo custom > "$early"
if sh "$tmp/helper" 2>/dev/null || sh "$tmp/helper" remove 2>/dev/null; then exit 1; fi
grep -Fxq custom "$early"
