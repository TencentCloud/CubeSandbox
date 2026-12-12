#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# package_erofs_utils / erofs_tool_problem decide whether to ship mkfs.erofs
# and fsck.erofs in the TemplateCenter bin dir of a release bundle: a wrong
# version or a dynamically linked binary must never be shipped, and an
# explicit ONE_CLICK_MKFS_EROFS_BIN/ONE_CLICK_FSCK_EROFS_BIN naming a bad one
# must fail the packaging outright rather than silently skip it. This test
# exercises both functions with fake tools, with no real erofs-utils build.
set -euo pipefail

src="$(cd "$(dirname "$0")/.." && pwd)"
real_path="${PATH}"
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
cd "${tmp}"

dockerfile="${tmp}/Dockerfile.builder"
cat > "${dockerfile}" <<'EOF'
FROM scratch
ARG EROFS_UTILS_VERSION=1.9.4
EOF

# make_tool writes a fake mkfs.erofs/fsck.erofs that answers --version with
# "<name> (erofs-utils) <version>", exactly as the real tool would, and
# fails on anything else.
make_tool() {
  local path="$1" name="$2" version="$3"
  cat > "${path}" <<SH
#!/usr/bin/env bash
if [[ "\${1:-}" == "--version" ]]; then
  echo "${name} (erofs-utils) ${version}"
  exit 0
fi
exit 1
SH
  chmod +x "${path}"
}

# make_fake_ldd writes a fake `ldd` reporting a dynamically linked binary for
# any argument, so a dir with this ldd placed ahead on PATH makes
# erofs_tool_problem treat every tool as dynamic (a real ldd on a shell
# script reports "not a dynamic executable", i.e. it would count as static).
make_fake_ldd() {
  local dir="$1"
  mkdir -p "${dir}"
  cat > "${dir}/ldd" <<'SH'
#!/usr/bin/env bash
echo "linux-vdso.so.1 => (0x00007fff00000000)"
echo "libc.so.6 => /lib/x86_64-linux-gnu/libc.so.6 (0x00007f0000000000)"
SH
  chmod +x "${dir}/ldd"
}

# run_package runs package_erofs_utils dest "${dockerfile}" in a clean
# environment: path is the whole PATH to use, extra NAME=VALUE args are set
# in the environment (e.g. to set or deliberately leave unset
# ONE_CLICK_MKFS_EROFS_BIN / ONE_CLICK_FSCK_EROFS_BIN / CUBE_TEMPLATE_CENTER_MKFS_EROFS).
run_package() {
  local dest="$1" path="$2"
  shift 2
  env -i PATH="${path}" "$@" bash -euo pipefail -c '
    source "$1/lib/common.sh"
    package_erofs_utils "$2" "$3"
  ' _ "${src}" "${dest}" "${dockerfile}"
}

assert_copied() {
  local dest="$1" name="$2"
  [[ -f "${dest}/${name}" ]] || { echo "FAIL: expected ${dest}/${name} to be copied" >&2; exit 1; }
  [[ -x "${dest}/${name}" ]] || { echo "FAIL: ${dest}/${name} is not executable" >&2; exit 1; }
}

assert_not_copied() {
  local dest="$1" name="$2"
  [[ ! -e "${dest}/${name}" ]] || { echo "FAIL: expected ${dest}/${name} to NOT be copied" >&2; exit 1; }
}

# --- (a) explicit ONE_CLICK_MKFS_EROFS_BIN, good: both tools copied, fsck
#     taken from the same directory as mkfs when ONE_CLICK_FSCK_EROFS_BIN is
#     unset. ---
good_dir="${tmp}/good"
mkdir -p "${good_dir}"
make_tool "${good_dir}/mkfs.erofs" mkfs.erofs 1.9.4
make_tool "${good_dir}/fsck.erofs" fsck.erofs 1.9.4
dest_a="${tmp}/dest-a"
mkdir -p "${dest_a}"
run_package "${dest_a}" "${real_path}" ONE_CLICK_MKFS_EROFS_BIN="${good_dir}/mkfs.erofs"
assert_copied "${dest_a}" mkfs.erofs
assert_copied "${dest_a}" fsck.erofs

# --- (b) explicit, wrong version: packaging dies. ---
wrong_dir="${tmp}/wrong-version"
mkdir -p "${wrong_dir}"
make_tool "${wrong_dir}/mkfs.erofs" mkfs.erofs 1.7.3
dest_b="${tmp}/dest-b"
mkdir -p "${dest_b}"
if run_package "${dest_b}" "${real_path}" ONE_CLICK_MKFS_EROFS_BIN="${wrong_dir}/mkfs.erofs" > "${tmp}/b.log" 2>&1; then
  echo "FAIL: expected an explicit wrong-version mkfs.erofs to fail packaging" >&2
  cat "${tmp}/b.log" >&2
  exit 1
fi
grep -Fq 'ONE_CLICK_MKFS_EROFS_BIN:' "${tmp}/b.log"
grep -Fq "1.7.3" "${tmp}/b.log"
assert_not_copied "${dest_b}" mkfs.erofs

# --- (c) explicit, dynamically linked: packaging dies. ---
dynamic_dir="${tmp}/dynamic"
mkdir -p "${dynamic_dir}"
make_tool "${dynamic_dir}/mkfs.erofs" mkfs.erofs 1.9.4
fake_ldd_dir="${tmp}/fake-ldd"
make_fake_ldd "${fake_ldd_dir}"
dest_c="${tmp}/dest-c"
mkdir -p "${dest_c}"
if run_package "${dest_c}" "${fake_ldd_dir}:${real_path}" ONE_CLICK_MKFS_EROFS_BIN="${dynamic_dir}/mkfs.erofs" > "${tmp}/c.log" 2>&1; then
  echo "FAIL: expected an explicit dynamically linked mkfs.erofs to fail packaging" >&2
  cat "${tmp}/c.log" >&2
  exit 1
fi
grep -Fq 'ONE_CLICK_MKFS_EROFS_BIN:' "${tmp}/c.log"
grep -Fq 'not statically linked' "${tmp}/c.log"
assert_not_copied "${dest_c}" mkfs.erofs

# --- (d) explicit ONE_CLICK_FSCK_EROFS_BIN missing: packaging dies, even
#     though mkfs.erofs itself is fine. ---
dest_d="${tmp}/dest-d"
mkdir -p "${dest_d}"
if run_package "${dest_d}" "${real_path}" \
    ONE_CLICK_MKFS_EROFS_BIN="${good_dir}/mkfs.erofs" \
    ONE_CLICK_FSCK_EROFS_BIN="${tmp}/does-not-exist/fsck.erofs" > "${tmp}/d.log" 2>&1; then
  echo "FAIL: expected a missing explicit ONE_CLICK_FSCK_EROFS_BIN to fail packaging" >&2
  cat "${tmp}/d.log" >&2
  exit 1
fi
grep -Fq 'ONE_CLICK_FSCK_EROFS_BIN:' "${tmp}/d.log"
# mkfs.erofs is copied before fsck.erofs is even considered (see
# package_erofs_utils), so it IS on disk even though the call as a whole
# failed; what must never happen is fsck being silently skipped as if that
# were fine.
assert_copied "${dest_d}" mkfs.erofs
assert_not_copied "${dest_d}" fsck.erofs

# --- (e) not explicit, PATH has a wrong version (a distro's own
#     erofs-utils, e.g. 1.7.x): exit 0, warning, nothing copied. ---
distro_dir="${tmp}/distro-path"
mkdir -p "${distro_dir}"
make_tool "${distro_dir}/mkfs.erofs" mkfs.erofs 1.7.5
dest_e="${tmp}/dest-e"
mkdir -p "${dest_e}"
run_package "${dest_e}" "${distro_dir}:${real_path}" > "${tmp}/e.log" 2>&1
grep -Fq 'warning:' "${tmp}/e.log"
assert_not_copied "${dest_e}" mkfs.erofs
assert_not_copied "${dest_e}" fsck.erofs

# --- (f) not explicit, PATH has a dynamically linked one: warning, nothing
#     copied. ---
dest_f="${tmp}/dest-f"
mkdir -p "${dest_f}"
run_package "${dest_f}" "${fake_ldd_dir}:${dynamic_dir}:${real_path}" > "${tmp}/f.log" 2>&1
grep -Fq 'warning:' "${tmp}/f.log"
grep -Fq 'not statically linked' "${tmp}/f.log"
assert_not_copied "${dest_f}" mkfs.erofs

# --- (g) not explicit, nothing found on PATH: warning, nothing copied. ---
empty_path_dir="${tmp}/empty-path"
mkdir -p "${empty_path_dir}"
# Sanity: this restricted PATH really has no mkfs.erofs, so the "nothing
# found" branch is genuinely exercised, not accidentally skipped.
if env -i PATH="${empty_path_dir}" command -v mkfs.erofs >/dev/null 2>&1; then
  echo "FAIL: test setup error, mkfs.erofs unexpectedly resolvable on the restricted PATH" >&2
  exit 1
fi
dest_g="${tmp}/dest-g"
mkdir -p "${dest_g}"
run_package "${dest_g}" "/usr/bin:/bin" > "${tmp}/g.log" 2>&1
grep -Fq 'warning:' "${tmp}/g.log"
grep -Fq 'no mkfs.erofs found' "${tmp}/g.log"
assert_not_copied "${dest_g}" mkfs.erofs

# --- (h) not explicit, good mkfs.erofs but no fsck.erofs next to it: mkfs
#     copied, fsck warned about and not copied. ---
mkfs_only_dir="${tmp}/mkfs-only"
mkdir -p "${mkfs_only_dir}"
make_tool "${mkfs_only_dir}/mkfs.erofs" mkfs.erofs 1.9.4
dest_h="${tmp}/dest-h"
mkdir -p "${dest_h}"
run_package "${dest_h}" "${real_path}" CUBE_TEMPLATE_CENTER_MKFS_EROFS="${mkfs_only_dir}/mkfs.erofs" > "${tmp}/h.log" 2>&1
grep -Fq 'warning: not shipping fsck.erofs' "${tmp}/h.log"
assert_copied "${dest_h}" mkfs.erofs
assert_not_copied "${dest_h}" fsck.erofs

echo 'erofs-utils packaging handles explicit and PATH-discovered tools, good and bad, correctly'
