#!/usr/bin/env bash
# ============================================================================
# build-pvm-guest-vmlinux.sh
#
# Clone https://cnb.cool/CubeSandbox/OpenCloudOS-Kernel.git
# (branch: 6.6.117-45.20.2.cubesandbox), apply the pvm-guest kernel config, and
# build the bootable guest kernel (no RPM/DEB packaging, no kernel modules).
# x86_64 emits vmlinux; arm64 merges a VA39/DAX fragment over virtconfig and
# emits arch/arm64/boot/Image.
#
# The defaults of TARGET_ARCH / REPO_URL / BRANCH / LOCAL_CONFIG_FILE /
# WORK_DIR / SRC_DIR / OUTPUT_DIR / JOBS / SKIP_DEPS can be overridden via
# environment variables. CONFIG_URL / CONFIG_SHA256 / CONFIG_FILE apply to
# x86_64 builds only.
# ============================================================================

if [ -z "${BASH_VERSION:-}" ]; then
    if command -v bash >/dev/null 2>&1; then
        exec bash "$0" "$@"
    else
        echo "ERROR: this script requires bash, but bash was not found in PATH" >&2
        exit 1
    fi
fi

set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" &>/dev/null && pwd -P)"
# shellcheck source=deploy/pvm/common.sh
source "${SCRIPT_DIR}/common.sh"

# ------------------------- Configurable parameters (env overridable) -------------------------
PVM_BUILD_PROFILE="guest"
PVM_BUILD_OUTPUT_LABEL="pvm-guest kernel"
PVM_DEPS_LABEL="guest kernel only"
PVM_TARGET_DESC="target system"

TARGET_ARCH="${TARGET_ARCH:-$(uname -m)}"
case "${TARGET_ARCH}" in
    arm64) TARGET_ARCH="aarch64" ;;
    amd64) TARGET_ARCH="x86_64" ;;
    aarch64|x86_64) ;;
    *)
        err "Unsupported TARGET_ARCH '${TARGET_ARCH}'; expected x86_64/amd64 or aarch64/arm64"
        exit 1
        ;;
esac

HOST_ARCH="$(uname -m)"
[[ "${HOST_ARCH}" == "arm64" ]] && HOST_ARCH="aarch64"
[[ "${HOST_ARCH}" == "amd64" ]] && HOST_ARCH="x86_64"
if [[ "${TARGET_ARCH}" != "${HOST_ARCH}" ]]; then
    err "Cross-compilation is not supported; TARGET_ARCH=${TARGET_ARCH}, host=${HOST_ARCH}"
    exit 1
fi

REPO_URL="${REPO_URL:-https://cnb.cool/CubeSandbox/OpenCloudOS-Kernel.git}"
BRANCH="${BRANCH:-6.6.117-45.20.2.cubesandbox}"
CONFIG_URL="${CONFIG_URL:-https://raw.githubusercontent.com/virt-pvm/misc/refs/heads/main/pvm-guest-6.12.33.config}"
CONFIG_SHA256="${CONFIG_SHA256:-8e579bea756b6dadeff1203a5e4f3bba851a7426e4e50abd436575eddfa019f4}"

# Preferred in-repo x86 config. ARM64 starts from the kernel's virtconfig and
# merges a focused CubeSandbox fragment so Kconfig resolves all dependencies.
if [[ "${TARGET_ARCH}" == "aarch64" ]]; then
    PVM_CONFIG_NAME="pvm_guest_arm64.fragment"
    LOCAL_CONFIG_FILE="${LOCAL_CONFIG_FILE:-${SCRIPT_DIR}/configs/pvm_guest_arm64.fragment}"
else
    PVM_CONFIG_NAME="pvm_guest"
    LOCAL_CONFIG_FILE="${LOCAL_CONFIG_FILE:-${SCRIPT_DIR}/configs/pvm_guest}"
fi

WORK_DIR="${WORK_DIR:-$(pwd)/pvm-guest-build}"
SRC_DIR="${SRC_DIR:-${WORK_DIR}/linux}"
CONFIG_FILE="${CONFIG_FILE:-${WORK_DIR}/${PVM_CONFIG_NAME}}"
OUTPUT_DIR="${OUTPUT_DIR:-${WORK_DIR}/output}"

JOBS="${JOBS:-$(nproc)}"

# ------------------------- Configure and build guest kernel -------------------------
configure_arm64() {
    local merge_config="${SRC_DIR}/scripts/kconfig/merge_config.sh"
    [[ -x "${merge_config}" ]] || {
        err "Kernel config merger not found: ${merge_config}"
        exit 1
    }

    log "Configuring ARM64 PVM guest from virtconfig + ${LOCAL_CONFIG_FILE}"
    (
        cd "${SRC_DIR}"
        make ARCH=arm64 virtconfig
        "${merge_config}" -m .config "${LOCAL_CONFIG_FILE}"
        make ARCH=arm64 olddefconfig
    )

    local required=(
        CONFIG_ARM64_4K_PAGES=y
        CONFIG_ARM64_VA_BITS_39=y
        CONFIG_ARM64_MTE=y
        CONFIG_CGROUPS=y
        CONFIG_MEMCG=y
        CONFIG_BLK_CGROUP=y
        CONFIG_CGROUP_SCHED=y
        CONFIG_FAIR_GROUP_SCHED=y
        CONFIG_CFS_BANDWIDTH=y
        CONFIG_CPUSETS=y
        CONFIG_CGROUP_PIDS=y
        CONFIG_CGROUP_HUGETLB=y
        CONFIG_CGROUP_BPF=y
        CONFIG_CGROUP_MISC=y
        CONFIG_VSOCKETS=y
        CONFIG_VIRTIO_VSOCKETS=y
        CONFIG_VIRTIO_PCI=y
        CONFIG_VIRTIO_MMIO=y
        CONFIG_VIRTIO_BLK=y
        CONFIG_VIRTIO_NET=y
        CONFIG_VIRTIO_CONSOLE=y
        CONFIG_ARM64_PMEM=y
        CONFIG_MEMORY_HOTPLUG=y
        CONFIG_MEMORY_HOTREMOVE=y
        CONFIG_ZONE_DEVICE=y
        CONFIG_LIBNVDIMM=y
        CONFIG_BLK_DEV_PMEM=y
        CONFIG_VIRTIO_PMEM=y
        CONFIG_NVDIMM_PFN=y
        CONFIG_NVDIMM_DAX=y
        CONFIG_FS_DAX=y
        CONFIG_TRANSPARENT_HUGEPAGE_MADVISE=y
        CONFIG_SECCOMP=y
        CONFIG_SECCOMP_FILTER=y
        CONFIG_BPF_UNPRIV_DEFAULT_OFF=y
        CONFIG_STRICT_KERNEL_RWX=y
        CONFIG_RANDOMIZE_BASE=y
        CONFIG_OVERLAY_FS=y
        CONFIG_EXT4_FS=y
        CONFIG_FUSE_FS=y
        CONFIG_VIRTIO_FS=y
        CONFIG_DEVTMPFS=y
        CONFIG_DEVTMPFS_MOUNT=y
        CONFIG_PCI_HOST_GENERIC=y
        CONFIG_SERIAL_AMBA_PL011=y
        CONFIG_SERIAL_AMBA_PL011_CONSOLE=y
        CONFIG_BLK_DEV_INITRD=y
    )
    local option
    for option in "${required[@]}"; do
        grep -qxF "${option}" "${SRC_DIR}/.config" || {
            err "ARM64 guest config is missing required option: ${option}"
            exit 1
        }
    done
    grep -qxF '# CONFIG_ARM64_VA_BITS_48 is not set' "${SRC_DIR}/.config" || {
        err "ARM64 PVM guest must disable CONFIG_ARM64_VA_BITS_48"
        exit 1
    }
    grep -qxF '# CONFIG_KVM is not set' "${SRC_DIR}/.config" || {
        err "ARM64 PVM L2 guest must disable CONFIG_KVM"
        exit 1
    }
    grep -qxF '# CONFIG_AARCH32_EL0 is not set' "${SRC_DIR}/.config" || {
        err "ARM64 PVM guest must disable CONFIG_AARCH32_EL0"
        exit 1
    }
}

build_vmlinux() {
    local kernel_src
    if [[ "${TARGET_ARCH}" == "aarch64" ]]; then
        configure_arm64
        log "Building ARM64 Image with ${JOBS} parallel jobs..."
        (cd "${SRC_DIR}" && make ARCH=arm64 -j"${JOBS}" Image)
        kernel_src="${SRC_DIR}/arch/arm64/boot/Image"
    else
        log "Building x86_64 vmlinux with ${JOBS} parallel jobs..."
        (
            cd "${SRC_DIR}"
            make clean && make -j"${JOBS}" vmlinux
            mv vmlinux vmlinux.full
            objcopy -S vmlinux.full vmlinux
        )
        kernel_src="${SRC_DIR}/vmlinux"
    fi

    mkdir -p "${OUTPUT_DIR}"
    if [[ ! -s "${kernel_src}" ]]; then
        err "Build artifact is missing or empty: ${kernel_src}"
        exit 1
    fi

    cp -fv "${kernel_src}" "${OUTPUT_DIR}/vmlinux"
    log "PVM guest kernel build finished. Artifact: ${OUTPUT_DIR}/vmlinux"
    ls -lh "${OUTPUT_DIR}/vmlinux"
}

# ------------------------- Main -------------------------
main() {
    log "Working directory: ${WORK_DIR}"
    mkdir -p "${WORK_DIR}"

    # Every invocation starts from a clean OUTPUT_DIR so that a stale vmlinux
    # from a previous build can't be mistaken for a fresh artifact.
    clean_output_dir

    resolve_sudo

    if [[ "${SKIP_DEPS:-0}" != "1" ]]; then
        install_deps
    else
        warn "SKIP_DEPS=1, skipping dependency installation"
    fi

    # Make absolutely sure git/curl are available even when SKIP_DEPS=1 or
    # the platform-specific dep install silently dropped them.
    ensure_core_tools
    # Same idea for make / gcc / bc / bison / flex: without these the build
    # simply cannot run, so we insist on having them regardless of how the
    # previous dep-install step fared (or even when SKIP_DEPS=1 was set).
    ensure_build_tools

    clone_source
    if [[ "${TARGET_ARCH}" == "aarch64" ]]; then
        [[ -f "${LOCAL_CONFIG_FILE}" && -r "${LOCAL_CONFIG_FILE}" ]] || {
            err "ARM64 guest config fragment not found or unreadable: ${LOCAL_CONFIG_FILE}"
            exit 1
        }
        LOCAL_CONFIG_FILE="$(canonicalise_path "${LOCAL_CONFIG_FILE}")"
    else
        fetch_config
    fi
    build_vmlinux

    log "All done."
}

main "$@"
