#!/usr/bin/env bash
set -euo pipefail

GITHUB_REPO="tencentcloud/CubeSandbox"
GITHUB_API_BASE="https://api.github.com/repos/${GITHUB_REPO}"

CN_MIRROR_LATEST_URL="https://download.cubesandbox.com/release/latest.json"
MIRROR="${MIRROR:-}"
case "${MIRROR}" in
  ""|cn) ;;
  *) echo "[online-install] ERROR: unsupported MIRROR '${MIRROR}' (expected empty or cn)." >&2; exit 2 ;;
esac
export MIRROR

SKIP_PRECHECK="${ONE_CLICK_SKIP_PRECHECK:-0}"
DOWNLOAD_URL="${CUBE_SANDBOX_DOWNLOAD_URL:-}"
INSTALL_ARGS=()

for arg in "$@"; do
  case "${arg}" in
    --url=*) DOWNLOAD_URL="${arg#--url=}" ;;
    --skip-precheck) SKIP_PRECHECK=1 ;;
    *)       INSTALL_ARGS+=("${arg}") ;;
  esac
done

# Map the host CPU architecture to the bundle architecture suffix used by
# the release pipeline (cube-sandbox-one-click-<version>-{amd64,arm64}.tar.gz).
# This must run before any download decision, including explicit --url /
# CUBE_SANDBOX_DOWNLOAD_URL (a wrong-architecture bundle fails later with
# cryptic "exec format" errors inside install.sh).
detect_bundle_arch() {
  local machine
  machine="$(uname -m)"
  case "${machine}" in
    x86_64|amd64) BUNDLE_ARCH="amd64" ;;
    aarch64|arm64) BUNDLE_ARCH="arm64" ;;
    *)
      echo "[online-install] ERROR: unsupported CPU architecture '${machine}'." >&2
      echo "[online-install] Cube Sandbox publishes bundles for x86_64 (amd64) and aarch64 (arm64) only." >&2
      exit 3
      ;;
  esac
  echo "[online-install] host architecture: ${machine} -> ${BUNDLE_ARCH} bundle" >&2
}
detect_bundle_arch

# PVM is x86_64-only (see docs/guide/pvm-deploy.md and the v0.5.0 changelog):
# the arm64 bundle ships no vmlinux-pvm guest kernel, so CUBE_PVM_ENABLE=1 on
# an aarch64 host would install a bundle that cannot create VM templates.
if [[ "${CUBE_PVM_ENABLE:-0}" == "1" && "${BUNDLE_ARCH}" != "amd64" ]]; then
  echo "[online-install] ERROR: PVM mode (CUBE_PVM_ENABLE=1) is only available on x86_64 hosts." >&2
  echo "[online-install] This host is aarch64 (arm64): PVM is not supported there. ARM64 hosts" >&2
  echo "[online-install] require bare metal with native KVM (/dev/kvm) instead." >&2
  echo "[online-install] Re-run without CUBE_PVM_ENABLE, or see: https://cubesandbox.com/guide/pvm-deploy.html" >&2
  exit 3
fi

# Avoid `ldd --version | head -1` here: under `set -euo pipefail`, `head`
# can exit early and SIGPIPE `ldd`, causing a silent false failure.
detect_glibc_version() {
  local ldd_output glibc_ver
  if ! ldd_output="$(ldd --version 2>&1)"; then
    return 1
  fi
  glibc_ver="$(awk 'NR == 1 { print $NF; exit }' <<<"${ldd_output}")"
  [[ -n "${glibc_ver}" ]] || return 1
  printf '%s\n' "${glibc_ver}"
}

# Snap Docker cannot read /usr/local/services (#1753).
reject_snap_docker() {
  local p resolved
  p="$(command -v docker 2>/dev/null || true)"
  [[ -n "${p}" ]] || return 0
  resolved="$(readlink -f "${p}" 2>/dev/null || true)"
  [[ "${p}" == /snap/* || "${resolved}" == /snap/* || "${resolved}" == /usr/bin/snap ]] || return 0
  echo "[online-install] ERROR: snap Docker is not supported; it cannot read /usr/local/services." >&2
  echo "[online-install]   sudo snap remove docker" >&2
  echo "[online-install]   then install docker-ce: https://docs.docker.com/engine/install/ubuntu/" >&2
  exit 3
}

# ---------------------------------------------------------------------------
# Pre-download preflight checks (lightweight, self-contained)
# ---------------------------------------------------------------------------
check_bpf_fs_preflight() {
  # Let the regular OS preflight report unsupported non-Linux hosts.
  [[ "$(uname)" == "Linux" ]] || return 0

  local bpf_dir="/sys/fs/bpf"
  if ! grep -qw bpf /proc/filesystems; then
    echo "[online-install] ERROR: Your kernel does not support the 'bpf' filesystem (eBPF is missing or not enabled)." >&2
    echo "[online-install] Cubelet's embedded network runtime requires eBPF to function properly." >&2
    echo "[online-install] Please upgrade your kernel or enable CONFIG_BPF_SYSCALL." >&2
    exit 3
  fi

  local bpf_fs_type=""
  if [[ -d "${bpf_dir}" ]]; then
    bpf_fs_type="$(df -T "${bpf_dir}" 2>/dev/null | awk 'NR==2 {print $2}' || true)"
  fi
  if [[ "${bpf_fs_type}" != "bpf" ]]; then
    echo "[online-install] ERROR: /sys/fs/bpf is not mounted as a bpf filesystem (type: ${bpf_fs_type:-unknown})." >&2
    echo "[online-install] Cubelet's embedded network runtime requires bpffs for its pinned eBPF maps." >&2
    echo "[online-install] Troubleshooting: https://github.com/TencentCloud/CubeSandbox/blob/master/docs/guide/troubleshooting/deployment.md#bpffs-is-not-mounted" >&2
    exit 3
  fi
}

check_selinux_preflight() {
  local skip="${ONE_CLICK_SKIP_SELINUX_CHECK:-0}"
  case "${skip}" in
    0|1) ;;
    *)
      echo "[online-install] ERROR: ONE_CLICK_SKIP_SELINUX_CHECK must be 0 or 1 (got: '${skip}')." >&2
      exit 2
      ;;
  esac
  if [[ "${skip}" == "1" ]]; then
    echo "[online-install] ONE_CLICK_SKIP_SELINUX_CHECK=1 — skipping host SELinux preflight check." >&2
    return 0
  fi

  local selinux_path="${ONE_CLICK_SELINUX_ENFORCE_PATH:-/sys/fs/selinux/enforce}"
  local enforcing=0 enforce=""

  if [[ -r "${selinux_path}" ]]; then
    read -r enforce < "${selinux_path}" 2>/dev/null || true
    [[ "${enforce}" == "1" ]] && enforcing=1
  elif [[ -z "${ONE_CLICK_SELINUX_ENFORCE_PATH:-}" ]] && command -v getenforce >/dev/null 2>&1; then
    [[ "$(getenforce 2>/dev/null || true)" == "Enforcing" ]] && enforcing=1
  fi

  if [[ "${enforcing}" == "1" ]]; then
    echo "[online-install] WARNING: SELinux is in enforcing mode and may block CubeSandbox container bind-mounts or services." >&2
    echo "[online-install] ERROR: Host SELinux preflight check failed (SELinux is enforcing)." >&2
    echo "[online-install] Switch SELinux to permissive mode before deploying:" >&2
    echo "[online-install]   sudo setenforce 0" >&2
    echo "[online-install]   sudo sed -i 's/^SELINUX=enforcing/SELINUX=permissive/' /etc/selinux/config" >&2
    echo "[online-install] Or set ONE_CLICK_SKIP_SELINUX_CHECK=1 to skip this check:" >&2
    echo "[online-install]   curl .../online-install.sh | sudo env ONE_CLICK_SKIP_SELINUX_CHECK=1 bash" >&2
    exit 3
  fi
}

check_early_preflight() {
  if [[ "${SKIP_PRECHECK:-0}" == "1" ]]; then
    echo "[online-install] Skipping pre-download preflight checks." >&2
    return 0
  fi

  echo "[online-install] Running pre-download preflight checks..." >&2

  # 1. OS check (Must be first to avoid Linux-specific command/path failures on non-Linux OS)
  if [[ "$(uname)" != "Linux" ]]; then
    echo "[online-install] ERROR: Cube Sandbox only supports Linux." >&2
    exit 3
  fi

  # Glibc version check (fail fast before download)
  local glibc_ver
  if ! glibc_ver="$(detect_glibc_version)"; then
    echo "[online-install] ERROR: unable to detect glibc version (ldd --version failed)." >&2
    exit 3
  fi
  local gc_major="${glibc_ver%%.*}"
  local gc_minor="${glibc_ver#*.}"
  gc_minor="${gc_minor%%.*}"
  [[ "${gc_minor}" =~ ^[0-9]+$ ]] || gc_minor=0
  [[ "${gc_major}" =~ ^[0-9]+$ ]] || gc_major=0
  if (( gc_major < 2 )) || { (( gc_major == 2 )) && (( gc_minor < 31 )); }; then
    cat >&2 <<EOF
[online-install] ERROR: glibc version ${glibc_ver} is too old (minimum required: 2.31).
[online-install]   The system must have glibc >= 2.31 (Ubuntu 20.04 LTS baseline).
[online-install]   Detected: glibc ${glibc_ver}.
[online-install]   Supported: Ubuntu 20.04+, Debian 11+, RHEL/CentOS 8+, OpenCloudOS 8+.
EOF
    exit 3
  fi
  echo "[online-install] glibc version ${glibc_ver} OK (>= 2.31)" >&2

  # 2. Root check (install.sh and services require root anyway)
  if [[ "${EUID}" -ne 0 ]]; then
    echo "[online-install] ERROR: This script must run as root." >&2
    echo "[online-install] Please run with sudo or as root user." >&2
    exit 1
  fi

  # 3. Essential commands for downloading and extracting
  local cmd
  for cmd in tar awk curl wget; do
    if ! command -v "${cmd}" >/dev/null 2>&1; then
      if [[ "${cmd}" == "curl" || "${cmd}" == "wget" ]]; then
        # We need at least one of curl or wget to download the bundle
        if ! command -v curl >/dev/null 2>&1 && ! command -v wget >/dev/null 2>&1; then
          echo "[online-install] ERROR: required command not found: curl or wget" >&2
          exit 2
        fi
      else
        echo "[online-install] ERROR: required command not found: ${cmd}" >&2
        exit 2
      fi
    fi
  done

  # 4. python3 check (needed for JSON release discovery if --url is omitted)
  if [[ -z "${DOWNLOAD_URL}" ]] && ! command -v python3 >/dev/null 2>&1; then
    echo "[online-install] ERROR: required command not found: python3 (needed to parse latest release JSON)" >&2
    echo "[online-install] Please install python3 or specify the download URL manually with --url=<url>" >&2
    exit 2
  fi

  # 5. KVM check
  if [[ ! -e /dev/kvm ]]; then
    if [[ "${CUBE_PVM_ENABLE:-0}" == "1" ]]; then
      echo "[online-install] ERROR: PVM mode is enabled (CUBE_PVM_ENABLE=1), but /dev/kvm was not found." >&2
      echo "[online-install] Please make sure:" >&2
      echo "[online-install]   1. You have installed the PVM host kernel and rebooted into it (check with: uname -r)." >&2
      echo "[online-install]   2. The PVM KVM module is loaded on the host: sudo modprobe kvm_pvm" >&2
      echo "[online-install] For the full setup flow, see: https://cubesandbox.com/guide/pvm-deploy.html" >&2
      echo "[online-install] Note: Cube Sandbox requires /dev/kvm to function." >&2
    else
      echo "[online-install] ERROR: KVM is not supported or not enabled (/dev/kvm not found)." >&2
      echo "[online-install] If this host cannot expose hardware KVM (e.g., nested virtualization is disabled)," >&2
      echo "[online-install] you can use the prebuilt PVM kernel to enable KVM on this host first:" >&2
      echo "[online-install]   1. Download the prebuilt PVM kernel (RPM/DEB) matching your OS from Releases:" >&2
      echo "[online-install]        https://github.com/TencentCloud/CubeSandbox/releases" >&2
      echo "[online-install]   2. Follow the PVM deployment guide for host setup and installation steps:" >&2
      echo "[online-install]        https://cubesandbox.com/guide/pvm-deploy.html" >&2
      echo "[online-install] Note: Cube Sandbox requires /dev/kvm to function." >&2
    fi
    exit 3
  fi

  # 5a. PVM consistency check: if kvm_pvm module is loaded but
  # CUBE_PVM_ENABLE is not 1, warn the user before downloading the
  # large bundle.  The ordinary guest kernel will cause VM template
  # creation failures on a PVM host.
  if lsmod 2>/dev/null | grep -qE '^kvm_pvm[[:space:]]'; then
    if [[ "${CUBE_PVM_ENABLE:-0}" != "1" ]]; then
      echo "[online-install] ERROR: PVM host detected (kvm_pvm module loaded) but CUBE_PVM_ENABLE is not 1." >&2
      echo "[online-install]" >&2
      echo "[online-install] The installer will use the ordinary guest kernel (vmlinux) instead" >&2
      echo "[online-install] of the PVM-optimized guest kernel (vmlinux-pvm). This will cause VM" >&2
      echo "[online-install] template creation failures with minimal error messages." >&2
      echo "[online-install]" >&2
      echo "[online-install] Solution: re-run with CUBE_PVM_ENABLE=1:" >&2
      echo "[online-install]   curl .../online-install.sh | CUBE_PVM_ENABLE=1 bash" >&2
      echo "[online-install]" >&2
      echo "[online-install] To bypass this check (not recommended):" >&2
      echo "[online-install]   curl .../online-install.sh | ONE_CLICK_SKIP_PVM_CHECK=1 bash" >&2
      echo "[online-install]" >&2
      echo "[online-install] See: https://cubesandbox.com/guide/pvm-deploy.html" >&2
      if [[ "${ONE_CLICK_SKIP_PVM_CHECK:-0}" != "1" ]]; then
        exit 3
      fi
      echo "[online-install] ONE_CLICK_SKIP_PVM_CHECK=1 -- bypassing PVM consistency check (not recommended)." >&2
    else
      echo "[online-install] PVM host detected (kvm_pvm loaded) and CUBE_PVM_ENABLE=1 -- proceeding with PVM guest kernel." >&2
    fi
  fi

  # 5b. Host SELinux check (mirrors check_selinux_preflight in install.sh)
  check_selinux_preflight

  # 6. Memory check (>= 8GB or configurable threshold)
  local mem_total_kb
  mem_total_kb="$(awk '/^MemTotal:/ {print $2; exit}' /proc/meminfo 2>/dev/null || true)"
  [[ "${mem_total_kb}" =~ ^[0-9]+$ ]] || mem_total_kb=0

  local min_mem_kb=7500000
  if [[ -n "${CUBE_MIN_MEMORY_KB:-}" ]]; then
    if [[ "${CUBE_MIN_MEMORY_KB}" =~ ^[0-9]+$ ]] && [[ "${CUBE_MIN_MEMORY_KB}" -gt 0 ]]; then
      # Enforce that the threshold cannot be lower than the default 8GB (7500000 KB)
      if [[ "${CUBE_MIN_MEMORY_KB}" -ge 7500000 ]]; then
        min_mem_kb="${CUBE_MIN_MEMORY_KB}"
      fi
    else
      echo "[online-install] ERROR: Invalid CUBE_MIN_MEMORY_KB '${CUBE_MIN_MEMORY_KB}' (must be a positive integer greater than 0)." >&2
      exit 2
    fi
  fi

  if [[ "${mem_total_kb}" -lt "${min_mem_kb}" ]]; then
    echo "[online-install] ERROR: System memory must be at least $((min_mem_kb / 1024 / 1024))GB (found $((mem_total_kb / 1024 / 1024)) GB)." >&2
    exit 3
  fi

  # 7. /data/cubelet XFS filesystem check
  local cubelet_dir="/data/cubelet"
  local check_path="${cubelet_dir}"
  while [[ ! -e "${check_path}" ]]; do
    local parent
    parent="$(dirname "${check_path}")"
    [[ "${parent}" != "${check_path}" ]] || break
    check_path="${parent}"
  done

  # Check if the closest existing parent directory is writable by root (detects read-only mounts)
  if [[ ! -w "${check_path}" ]]; then
    echo "[online-install] ERROR: Path '${check_path}' is not writable. It may be mounted on a read-only filesystem." >&2
    exit 1
  fi

  local fs_type
  fs_type="$(df -T "${check_path}" 2>/dev/null | awk 'NR==2 {print $2}')"
  if [[ "${fs_type}" != "xfs" ]]; then
    echo "[online-install] ERROR: The filesystem that will host /data/cubelet is on '${check_path}' (type: ${fs_type:-unknown}), which is not XFS." >&2
    echo "[online-install] Cube Sandbox requires the /data/cubelet directory to reside on an XFS filesystem." >&2
    echo "[online-install] Options:" >&2
    echo "[online-install]   1. Mount a dedicated XFS-formatted partition at /data/cubelet:" >&2
    echo "[online-install]        mkfs.xfs /dev/<your-partition>" >&2
    echo "[online-install]        mount /dev/<your-partition> /data/cubelet" >&2
    echo "[online-install]   2. Ensure the parent path (${check_path}) itself is on XFS." >&2
    echo "[online-install]" >&2
    echo "[online-install] Troubleshooting: https://github.com/TencentCloud/CubeSandbox/issues/311" >&2
    exit 3
  fi

  # 8. cgroup v2 'cpu' controller check (mirrors check_cgroup_cpu_preflight in install.sh)
  local cgroot="/sys/fs/cgroup"
  local cg_fstype
  cg_fstype="$(stat -fc %T "${cgroot}" 2>/dev/null || echo unknown)"
  if [[ "${cg_fstype}" == "cgroup2fs" ]]; then
    local cg_controllers=""
    if [[ -r "${cgroot}/cgroup.controllers" ]]; then
      cg_controllers="$(cat "${cgroot}/cgroup.controllers" 2>/dev/null || true)"
    fi
    if ! grep -qw cpu <<<"${cg_controllers}"; then
      echo "[online-install] ERROR: Kernel cgroup v2 does not expose the 'cpu' controller (cgroup.controllers='${cg_controllers:-<empty>}')." >&2
      echo "[online-install] cubelet cannot set CPU quotas without it." >&2
      echo "[online-install] See: https://github.com/TencentCloud/CubeSandbox/issues/366" >&2
      exit 3
    fi
    local cg_subtree=""
    if [[ -r "${cgroot}/cgroup.subtree_control" ]]; then
      cg_subtree="$(cat "${cgroot}/cgroup.subtree_control" 2>/dev/null || true)"
    fi
    if ! grep -qw cpu <<<"${cg_subtree}"; then
      echo "[online-install] cgroup v2 'cpu' controller not enabled on ${cgroot}/cgroup.subtree_control; trying to enable it" >&2
      if ! printf '+cpu\n' >"${cgroot}/cgroup.subtree_control" 2>/dev/null; then
        echo "[online-install] ERROR: Failed to enable the cgroup v2 'cpu' controller on ${cgroot}/cgroup.subtree_control." >&2
        echo "[online-install] On Ubuntu / Debian this is usually caused by 'multipathd' (or another service) running real-time threads under the root cgroup, which blocks '+cpu' with 'Invalid argument'." >&2
        echo "[online-install] Quick fix:" >&2
        echo "[online-install]     systemctl disable --now multipathd.service multipathd.socket" >&2
        echo "[online-install]     echo +cpu > ${cgroot}/cgroup.subtree_control" >&2
        echo "[online-install] Full repro and fix: https://github.com/TencentCloud/CubeSandbox/issues/366" >&2
        exit 3
      fi
      echo "[online-install] enabled '+cpu' on ${cgroot}/cgroup.subtree_control" >&2
    fi
  fi

  # 9. Check deployment role early and check Docker/DNS installability (for control role)
  local deploy_role="${ONE_CLICK_DEPLOY_ROLE:-control}"
  case "${deploy_role}" in
    control|compute) ;;
    *)
      echo "[online-install] ERROR: Invalid ONE_CLICK_DEPLOY_ROLE '${deploy_role}' (expected 'control' or 'compute')." >&2
      exit 1
      ;;
  esac

  reject_snap_docker

  if [[ "${deploy_role}" != "compute" ]]; then
    # Verify package manager is available to install Docker if it is not present
    if ! command -v docker >/dev/null 2>&1; then
      if ! command -v apt-get >/dev/null 2>&1 && ! command -v yum >/dev/null 2>&1; then
        echo "[online-install] ERROR: Docker is not installed and no supported package manager (apt-get or yum) was found to install it." >&2
        exit 2
      fi
    fi

    # DNS check (requires resolvectl or NetworkManager loaded status)
    if ! command -v resolvectl >/dev/null 2>&1; then
      if command -v systemctl >/dev/null 2>&1; then
        local nm_load_state
        nm_load_state="$(systemctl show -p LoadState --value NetworkManager 2>/dev/null || true)"
        if [[ "${nm_load_state}" != "loaded" ]]; then
          echo "[online-install] ERROR: DNS setup requires resolvectl or NetworkManager." >&2
          exit 3
        fi
      else
        echo "[online-install] ERROR: DNS setup requires resolvectl or systemd/NetworkManager." >&2
        exit 3
      fi

      # Mirror check_dns_preflight: when resolvectl is absent and we fallback to NetworkManager,
      # we require either dnsmasq to be already installed, or a supported package manager to install it.
      if ! command -v dnsmasq >/dev/null 2>&1; then
        if ! command -v dnf >/dev/null 2>&1 && ! command -v yum >/dev/null 2>&1 && ! command -v apt-get >/dev/null 2>&1; then
          echo "[online-install] ERROR: resolvectl is absent and NetworkManager fallback is used, but dnsmasq is not installed and no supported package manager (dnf, yum, or apt-get) was found to install it." >&2
          exit 2
        fi
      fi
    fi
  fi

  echo "[online-install] Pre-download preflight checks passed." >&2
}

# Run the mandatory bpffs check before fetching release info or downloading the
# large bundle. Unlike the optional early checks, this is never skipped.
check_bpf_fs_preflight

# Run optional early preflight checks before fetching release info or downloading
# the large bundle.
check_early_preflight

# ---------------------------------------------------------------------------
# Helper: HTTP GET to stdout (curl or wget)
# ---------------------------------------------------------------------------
http_get() {
  local url="$1"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "${url}"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO- "${url}"
  else
    echo "[online-install] ERROR: curl or wget is required" >&2
    exit 1
  fi
}

# Pick the newest non-draft, non-prerelease release that carries a one-click
# bundle for the requested architecture, from a /releases list JSON (newest
# first) piped on stdin. Prints the browser_download_url on stdout; on no
# match, prints a diagnostic to stderr and exits 1.
#
# The JSON travels on stdin rather than argv: the full release list payload
# can exceed the kernel's per-argument size limit (MAX_ARG_STRLEN, 128 KiB),
# which a single-release JSON (the previous implementation) only avoided by
# accident.
select_github_asset_url() {
  local arch="$1"
  python3 -c '
import json, re, sys

arch = sys.argv[1]
try:
    releases = json.load(sys.stdin)
except ValueError:
    sys.stderr.write("[online-install] ERROR: GitHub releases response is not valid JSON.\n")
    sys.exit(2)

version = r"(?:[0-9a-f]+|v[0-9A-Za-z][0-9A-Za-z._-]*)"
any_re = re.compile(r"^cube-sandbox-one-click-" + version + r"-([A-Za-z0-9]+)\.tar\.gz$")

seen_arches = set()
scanned = 0
for release in releases:
    if release.get("draft") or release.get("prerelease"):
        continue
    scanned += 1
    for asset in release.get("assets", []):
        m = any_re.match(asset.get("name", ""))
        if not m:
            continue
        if m.group(1) == arch:
            print(asset.get("browser_download_url", ""))
            sys.exit(0)
        seen_arches.add(m.group(1))

if seen_arches:
    sys.stderr.write("[online-install] The recent CubeSandbox releases publish one-click bundles only for: "
                     + ", ".join(sorted(seen_arches)) + " (this host needs: " + arch + ").\n")
else:
    sys.stderr.write("[online-install] No cube-sandbox-one-click-*.tar.gz asset in the " + str(scanned)
                     + " recent stable releases scanned (the newest release may be a kernel or\n")
    sys.stderr.write("[online-install] guest-image release, which carries no one-click bundle).\n")
sys.exit(1)
' "${arch}"
}

# Resolve the bundle URL from the CN mirror latest.json. The mirror is
# migrating to a per-architecture schema; until it does, a legacy single
# "url" entry is accepted as follows:
#   - a basename whose suffix does not name a known arch is the historically
#     documented shape (version, SHA or date basenames from the amd64-only
#     era), so it keeps working on amd64 and is refused elsewhere (today it
#     points at the amd64 bundle, which must not be installed on an aarch64
#     host);
#   - a basename that names a known arch (amd64/arm64) is accepted only on
#     that arch.
#   new:      {"amd64": {"url": "...-amd64.tar.gz"}, "arm64": {"url": "...-arm64.tar.gz"}}
#   legacy:   {"url": "...-amd64.tar.gz"}  (or the older "...-<version-or-sha>.tar.gz")
select_cn_mirror_url() {
  local arch="$1" latest_json="$2"
  python3 - "${arch}" "${latest_json}" <<'PY'
import json, re, sys

arch = sys.argv[1]
try:
    data = json.loads(sys.argv[2])
except ValueError:
    sys.stderr.write("[online-install] ERROR: the CN mirror latest.json response is not valid JSON"
                     " (a maintenance page or CDN error page is a common cause).\n")
    sys.stderr.write("[online-install] Install from GitHub instead (drop MIRROR=cn), or pass the "
                     + arch + " bundle URL directly with --url=<...>.\n")
    sys.exit(2)

entry = data.get(arch)
if isinstance(entry, dict) and entry.get("url"):
    print(entry["url"])
    sys.exit(0)
if isinstance(entry, str) and entry:
    print(entry)
    sys.exit(0)

url = data.get("url", "")
basename = url.rsplit("/", 1)[-1] if url else ""
suffix_re = re.compile(r"-(amd64|arm64)\.tar\.gz$")
named = suffix_re.search(basename) if url else None
if url and ((named and named.group(1) == arch) or (not named and arch == "amd64")):
    print(url)
    sys.exit(0)

if url:
    if named:
        sys.stderr.write("[online-install] The CN mirror latest.json carries only '" + basename
                         + "', which is not a " + arch + " bundle.\n")
    else:
        sys.stderr.write("[online-install] The CN mirror latest.json carries only the legacy '" + basename
                         + "' (no arch suffix in the name; the legacy entry predates multi-arch\n")
        sys.stderr.write("[online-install] bundles and is amd64-only), which cannot be installed on a "
                         + arch + " host.\n")
    sys.stderr.write("[online-install] Install from GitHub instead (drop MIRROR=cn), or pass the "
                     + arch + " bundle URL directly with --url=<...>.\n")
else:
    sys.stderr.write("[online-install] latest.json has no usable url entry for architecture '" + arch + "'.\n")
sys.exit(1)
PY
}

# ---------------------------------------------------------------------------
# Auto-detect download URL if --url / CUBE_SANDBOX_DOWNLOAD_URL was not given.
#
# Discovery order:
#   1. MIRROR=cn   -> https://download.cubesandbox.com/release/latest.json
#                     (JSON body: per-arch entries, or a legacy single
#                      "url" pointing at one cube-sandbox-one-click-<v>-<arch>.tar.gz)
#   2. default     -> GitHub API releases list; pick the newest stable release
#                     that carries a one-click bundle for THIS host architecture
#
# Why walk the release list instead of /releases/latest: kernel and
# guest-image releases are published through the same GitHub releases page,
# so /releases/latest often points at a release that contains no one-click
# bundle at all (e.g. kernel-release-20261216-1), which made every
# non-mirror install fail until the next product release.
# ---------------------------------------------------------------------------
if [[ -z "${DOWNLOAD_URL}" ]]; then
  if [[ "${MIRROR}" == "cn" ]]; then
    echo "[online-install] MIRROR=cn, fetching latest release info from ${CN_MIRROR_LATEST_URL}..." >&2

    LATEST_JSON="$(http_get "${CN_MIRROR_LATEST_URL}")" || {
      echo "[online-install] ERROR: failed to fetch ${CN_MIRROR_LATEST_URL}." >&2
      echo "[online-install] You can specify the URL manually:" >&2
      echo "[online-install]   online-install.sh --url=<download-url> [install.sh options...]" >&2
      exit 1
    }

    DOWNLOAD_URL="$(select_cn_mirror_url "${BUNDLE_ARCH}" "${LATEST_JSON}")" || {
      echo "[online-install] You can specify the URL manually:" >&2
      echo "[online-install]   online-install.sh --url=<download-url> [install.sh options...]" >&2
      exit 1
    }

    echo "[online-install] CN mirror ${BUNDLE_ARCH} asset: ${DOWNLOAD_URL}" >&2
  else
    echo "[online-install] no --url provided, fetching release list from github.com/${GITHUB_REPO}..." >&2

    DOWNLOAD_URL="$(http_get "${GITHUB_API_BASE}/releases?per_page=100" | select_github_asset_url "${BUNDLE_ARCH}")" || {
      echo "[online-install] You can browse release assets at: https://github.com/${GITHUB_REPO}/releases" >&2
      echo "[online-install] and install a specific bundle manually:" >&2
      echo "[online-install]   online-install.sh --url=<download-url> [install.sh options...]" >&2
      exit 1
    }

    echo "[online-install] latest ${BUNDLE_ARCH} release asset: ${DOWNLOAD_URL}" >&2
  fi
fi

# ---------------------------------------------------------------------------
# Derive the expected directory name from the tarball filename.
# The tarball produced by build-release-bundle.sh is always named
#   cube-sandbox-one-click-<version-or-sha>.tar.gz
# and extracts to a single top-level directory with the same stem.
# ---------------------------------------------------------------------------
TARBALL_FILENAME="${DOWNLOAD_URL##*/}"   # basename of URL
BUNDLE_DIRNAME="${TARBALL_FILENAME%.tar.gz}"

if [[ "${BUNDLE_DIRNAME}" != cube-sandbox-one-click-* ]]; then
  echo "[online-install] ERROR: unexpected tarball filename '${TARBALL_FILENAME}'." >&2
  echo "[online-install] Expected: cube-sandbox-one-click-<version-or-sha>-<amd64|arm64>.tar.gz" >&2
  exit 1
fi

# A bundle for the wrong architecture downloads fine but fails later inside
# install.sh with cryptic "exec format" errors -- fail here instead.
if [[ "${BUNDLE_DIRNAME}" =~ -(amd64|arm64)$ && "${BASH_REMATCH[1]}" != "${BUNDLE_ARCH}" ]]; then
  echo "[online-install] ERROR: bundle '${TARBALL_FILENAME}' is for ${BASH_REMATCH[1]}, but this host needs the ${BUNDLE_ARCH} bundle." >&2
  echo "[online-install] Fetch the cube-sandbox-one-click-<version-or-sha>-${BUNDLE_ARCH}.tar.gz asset instead." >&2
  exit 1
fi

# ---------------------------------------------------------------------------
# Download
# ---------------------------------------------------------------------------
WORK_DIR="$(mktemp -d)"
trap 'rm -rf "${WORK_DIR}"' EXIT

echo "[online-install] downloading ${TARBALL_FILENAME}..." >&2
if command -v curl >/dev/null 2>&1; then
  curl -fSL "${DOWNLOAD_URL}" -o "${WORK_DIR}/bundle.tar.gz"
elif command -v wget >/dev/null 2>&1; then
  wget -q "${DOWNLOAD_URL}" -O "${WORK_DIR}/bundle.tar.gz"
else
  echo "[online-install] ERROR: curl or wget is required" >&2
  exit 1
fi

# ---------------------------------------------------------------------------
# Extract and verify
# ---------------------------------------------------------------------------
echo "[online-install] extracting ${TARBALL_FILENAME}..." >&2
tar -xzf "${WORK_DIR}/bundle.tar.gz" -C "${WORK_DIR}"

BUNDLE_DIR="${WORK_DIR}/${BUNDLE_DIRNAME}"
if [[ ! -d "${BUNDLE_DIR}" ]]; then
  echo "[online-install] ERROR: expected directory '${BUNDLE_DIRNAME}' not found after extraction." >&2
  echo "[online-install] The archive may be corrupted or have an unexpected layout." >&2
  exit 1
fi

# ---------------------------------------------------------------------------
# Run install.sh
# ---------------------------------------------------------------------------
echo "[online-install] running install.sh (version ${BUNDLE_DIRNAME#cube-sandbox-one-click-})..." >&2
chmod +x "${BUNDLE_DIR}/install.sh"
"${BUNDLE_DIR}/install.sh" "${INSTALL_ARGS[@]+"${INSTALL_ARGS[@]}"}"
