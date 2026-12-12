# syntax=docker/dockerfile:1.7

# ── erofs-utils stage ──────────────────────────────────────────────────────────
# Layered EROFS rootfs: CubeTemplateCenter converts image layers with exactly
# this mkfs.erofs release (pinned in pkgs/rootfsmanifest, which derives the
# converter id from it); any other version disables EROFS builds. Built for the
# target platform, static, and without any optional library: the blobs are
# uncompressed, so the output does not depend on them, and erofs-utils would
# otherwise link whatever optional libraries (openssl, libxml2, json-c,
# libcurl, ...) the build host happens to have. The same stage is in
# CubeTemplateCenter/docker/Dockerfile, docker/Dockerfile.builder and
# deploy/one-click/CubeTemplateCenter/Dockerfile; keep the three identical.
FROM ubuntu:24.04 AS erofs-utils
ARG EROFS_UTILS_VERSION=1.9.4
ARG EROFS_UTILS_SHA256=46ce2f7dfe6a7d9bb6bff9611ecd62d5e3e194aa677cae2f25064b511d61aaa8
ARG EROFS_UTILS_GITHUB_SHA256=7d135aa2550326a5acf20f53c518aea5a8900015ce50700044e40f818c31dd80
# APT_MIRROR_BASE (make builder-image MIRROR=cn) points apt at a mirror the
# same way the builder image does: amd64 under ${APT_MIRROR_BASE}/ubuntu,
# arm64 under ${APT_MIRROR_BASE}/ubuntu-ports. Empty, or GITHUB_ACTIONS=true,
# keeps the upstream archive. As in the builder image, ca-certificates comes
# from the upstream archive first, since a mirror may redirect to https.
ARG APT_MIRROR_BASE=
ARG GITHUB_ACTIONS=false
RUN set -eux; \
    if [ "${GITHUB_ACTIONS}" != "true" ] && [ -n "${APT_MIRROR_BASE}" ]; then \
        case "${APT_MIRROR_BASE}" in \
            http://*|https://*) ;; \
            *) echo "APT_MIRROR_BASE must be an http(s) URL: ${APT_MIRROR_BASE}" >&2; exit 1;; \
        esac; \
        case "${APT_MIRROR_BASE}" in \
            *[\$\`\"\;\!\&\|\\]*) echo "APT_MIRROR_BASE contains characters unsafe for sed: ${APT_MIRROR_BASE}" >&2; exit 1;; \
        esac; \
        apt-get update -o Acquire::Retries=3; \
        DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends ca-certificates; \
        for list in /etc/apt/sources.list /etc/apt/sources.list.d/ubuntu.sources; do \
            [ -f "${list}" ] || continue; \
            sed -i "s|http://archive.ubuntu.com/ubuntu|${APT_MIRROR_BASE}/ubuntu|g; \
                    s|http://security.ubuntu.com/ubuntu|${APT_MIRROR_BASE}/ubuntu|g; \
                    s|http://ports.ubuntu.com/ubuntu-ports|${APT_MIRROR_BASE}/ubuntu-ports|g" "${list}"; \
        done; \
    fi
RUN apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        autoconf \
        automake \
        build-essential \
        ca-certificates \
        curl \
        libtool \
        pkg-config \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /src
# kernel.org is the canonical home of the tarball, but not every build
# network reaches it (GitHub's arm64 runners cannot connect to it at all),
# so retry briefly and then fall back to the GitHub mirror. The two archives
# are byte-identical after extraction, but not as tarballs; each source has
# its own pinned digest.
RUN set -eux; \
    if curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 2 --retry-all-errors \
            -o /tmp/erofs-utils.tar.gz \
            "https://git.kernel.org/pub/scm/linux/kernel/git/xiang/erofs-utils.git/snapshot/erofs-utils-v${EROFS_UTILS_VERSION}.tar.gz"; then \
        echo "${EROFS_UTILS_SHA256}  /tmp/erofs-utils.tar.gz" | sha256sum -c -; \
    else \
        echo "kernel.org unreachable; falling back to the GitHub mirror" >&2; \
        curl -fsSL --connect-timeout 15 --retry 3 --retry-delay 2 --retry-all-errors \
            -o /tmp/erofs-utils.tar.gz \
            "https://github.com/erofs/erofs-utils/archive/refs/tags/v${EROFS_UTILS_VERSION}.tar.gz"; \
        echo "${EROFS_UTILS_GITHUB_SHA256}  /tmp/erofs-utils.tar.gz" | sha256sum -c -; \
    fi; \
    tar -xzf /tmp/erofs-utils.tar.gz --strip-components=1; \
    rm -f /tmp/erofs-utils.tar.gz; \
    ./autogen.sh; \
    ./configure --enable-static --disable-shared \
        --disable-fuse --disable-lz4 --disable-lzma \
        --without-zlib --without-libzstd --without-libdeflate --without-qpl --without-xxhash \
        --without-uuid --without-selinux --without-libcurl --without-openssl --without-libxml2 \
        --without-json-c --without-libnl3; \
    make -j"$(nproc)" LDFLAGS="-all-static"; \
    install -s -m 0755 mkfs/mkfs.erofs /usr/local/bin/mkfs.erofs; \
    install -s -m 0755 fsck/fsck.erofs /usr/local/bin/fsck.erofs; \
    /usr/local/bin/mkfs.erofs --version | grep -qx "mkfs.erofs (erofs-utils) ${EROFS_UTILS_VERSION}"; \
    for bin in /usr/local/bin/mkfs.erofs /usr/local/bin/fsck.erofs; do \
        if ldd "$bin" >/dev/null 2>&1; then echo "$bin is not statically linked" >&2; exit 1; fi; \
    done

# ── Builder stage ──────────────────────────────────────────────────────────────
FROM ubuntu:20.04

ARG DEBIAN_FRONTEND=noninteractive
# Base URL of a China-reachable Ubuntu apt mirror (set via `make builder-image
# MIRROR=cn`). When set, amd64 packages resolve under ${APT_MIRROR_BASE}/ubuntu and
# arm64 under ${APT_MIRROR_BASE}/ubuntu-ports; empty leaves the image default
# (archive.ubuntu.com on amd64, ports.ubuntu.com on arm64). The rewrite is also
# skipped when GITHUB_ACTIONS=true so CI always builds against upstream.
ARG APT_MIRROR_BASE=
ARG GO_VERSION=1.25.7
ARG PROTOC_VERSION=28.3
ARG LIBSECCOMP_VERSION=2.5.5
ARG RUST_TOOLCHAIN_DEFAULT=1.89
ARG RUST_TOOLCHAIN_HYPERVISOR=1.77.2
ARG RUST_TOOLCHAIN_E2BAPI=1.85
ARG RUST_TOOLCHAIN_AGENT=1.89
ARG GITHUB_ACTIONS=false
# Base URLs for Rustup. Defaults to upstream official https://static.rust-lang.org.
# Set via `make builder-image MIRROR=cn` to use China-reachable mirror https://rsproxy.cn.
ARG RUSTUP_DIST_SERVER=https://static.rust-lang.org
ARG RUSTUP_UPDATE_ROOT=https://static.rust-lang.org/rustup
# Base URL of a China-reachable LLVM apt mirror (e.g. set via `make builder-image
# MIRROR=cn`). When set, the clang-14 apt packages are sourced from this mirror;
# empty uses upstream apt.llvm.org. The GPG signing key is copied from
# docker/llvm-snapshot.gpg.key so the build does not fetch it from apt.llvm.org.
ARG LLVM_MIRROR_BASE=
ARG TARGETARCH

ENV LANG=C.UTF-8 \
    LC_ALL=C.UTF-8 \
    GOPATH=/go \
    RUSTUP_HOME=/usr/local/rustup \
    CARGO_HOME=/usr/local/cargo \
    PATH=/usr/local/go/bin:/go/bin:/usr/local/cargo/bin:${PATH} \
    CARGO_NET_GIT_FETCH_WITH_CLI=true \
    OPENSSL_INCLUDE_DIR=/usr/include \
    X86_64_UNKNOWN_LINUX_GNU_OPENSSL_LIB_DIR=/usr/lib/x86_64-linux-gnu \
    X86_64_UNKNOWN_LINUX_MUSL_OPENSSL_LIB_DIR=/usr/lib/x86_64-linux-gnu \
    AARCH64_UNKNOWN_LINUX_GNU_OPENSSL_LIB_DIR=/usr/lib/aarch64-linux-gnu \
    AARCH64_UNKNOWN_LINUX_MUSL_OPENSSL_LIB_DIR=/usr/lib/aarch64-linux-gnu \
    LIBSECCOMP_LINK_TYPE=static \
    LIBSECCOMP_LIB_PATH=/usr/local/lib64/libseccomp/lib

RUN set -eux; \
    TARGETARCH="${TARGETARCH:-$(dpkg --print-architecture)}"; \
    case "${TARGETARCH}" in \
      amd64) PROTOC_ARCH=x86_64;; \
      arm64) PROTOC_ARCH=aarch_64;; \
      *)     PROTOC_ARCH=$(uname -m | sed 's/^aarch64$/aarch_64/');; \
    esac; \
    { \
      echo "TARGETARCH=${TARGETARCH}"; \
      echo "TARGET_UNAME_ARCH=$(uname -m)"; \
      echo "PROTOC_ARCH=${PROTOC_ARCH}"; \
    } > /etc/buildenv

RUN apt-get update -o Acquire::Retries=3 \
    && apt install -y ca-certificates --no-install-recommends

RUN set -eux; \
    if [ "${GITHUB_ACTIONS}" != "true" ] && [ -n "${APT_MIRROR_BASE}" ]; then \
        case "${APT_MIRROR_BASE}" in \
            http://*|https://*) ;; \
            *) echo "APT_MIRROR_BASE must be an http(s) URL: ${APT_MIRROR_BASE}" >&2; exit 1;; \
        esac; \
        case "${APT_MIRROR_BASE}" in \
            *[\$\`\"\;\!\&\|\\]*) echo "APT_MIRROR_BASE contains characters unsafe for sed: ${APT_MIRROR_BASE}" >&2; exit 1;; \
        esac; \
        sed -i "s|http://archive.ubuntu.com/ubuntu|${APT_MIRROR_BASE}/ubuntu|g; \
                s|http://security.ubuntu.com/ubuntu|${APT_MIRROR_BASE}/ubuntu|g; \
                s|http://ports.ubuntu.com/ubuntu-ports|${APT_MIRROR_BASE}/ubuntu-ports|g" \
            /etc/apt/sources.list; \
    fi

RUN . /etc/buildenv \
    && apt-get update -o Acquire::Retries=3 \
    && apt-get install -y --no-install-recommends \
        bash \
        bc \
        binutils-dev \
        build-essential \
        ca-certificates \
        clang \
        cmake \
        cpio \
        curl \
        dmsetup \
        dnsmasq \
        dosfstools \
        file \
        flex \
        bison \
        gperf \
        git \
        git-lfs \
        jq \
        libaio-dev \
        libcap-dev \
        libcap-ng-dev \
        libcmocka-dev \
        libcunit1-dev \
        libdevmapper-dev \
        libelf-dev \
        libbpf-dev \
        libfuse3-dev \
        libglib2.0-dev \
        libiscsi-dev \
        libjson-c-dev \
        libkeyutils-dev \
        libncurses5-dev \
        libncursesw5-dev \
        libnuma-dev \
        libpixman-1-dev \
        libseccomp-dev \
        libssl-dev \
        libtool \
        llvm \
        logrotate \
        make \
        meson \
        mtools \
        musl-tools \
        docker.io \
        e2fsprogs \
        nasm \
        ninja-build \
        ntfs-3g \
        patchelf \
        pkg-config \
        procps \
        python-is-python3 \
        python3 \
        python3-dev \
        python3-distutils \
        python3-pip \
        python3-pyelftools \
        python3-setuptools \
        python3-venv \
        python3.9 \
        python3.9-distutils \
        python3.9-venv \
        qemu-utils \
        socat \
        sudo \
        unzip \
        uuid-dev \
        wget \
        xfsprogs \
        xz-utils \
        zip \
        zlib1g-dev \
        autoconf \
        automake \
        help2man \
        gnupg \
        lsb-release \
        software-properties-common \
    && if [ "${TARGETARCH}" = "amd64" ]; then \
       apt-get install -y --no-install-recommends gcc-multilib; \
       apt-get install -y gcc-aarch64-linux-gnu; \
    else \
       apt-get install -y --no-install-recommends; \
       apt-get install -y gcc-x86-64-linux-gnu; \
    fi \
    && rm -rf /var/lib/apt/lists/*

# Python build-deps for CubeS3lvol's SPDK/DPDK.
# The pinned SPDK needs python >= 3.9 (genrpc.py uses
# argparse.BooleanOptionalAction) and DPDK needs meson >= 0.57.2, neither of
# which ubuntu 20.04's stock python3.8 / apt meson (0.53.2) provides. Install
# python3.9 and keep its toolchain in a venv that setup_dep.sh puts on its own
# PATH, so the shared builder's /usr/bin/python3 and apt meson stay untouched
# for the Go/Rust/kernel tracks.
RUN /usr/bin/python3.9 -m venv /opt/s3lvol-tools \
    && /opt/s3lvol-tools/bin/pip install --no-cache-dir \
        meson==1.10.0 \
        ninja==1.11.1 \
        jinja2==3.1.4 \
        tabulate==0.9.0 \
        pyelftools==0.31

# Install clang-14. With LLVM_MIRROR_BASE set, configure apt repo using the mirror base URL;
# otherwise default to https://apt.llvm.org. The GPG key is vendored in
# docker/llvm-snapshot.gpg.key. Fingerprint: 6084 F3CF 814B 57C1 CF12 EFD5 15CF 4D18 AF4F 7421
COPY docker/llvm-snapshot.gpg.key /etc/apt/trusted.gpg.d/apt.llvm.org.asc
RUN set -eux; \
    . /etc/os-release; \
    distro="${VERSION_CODENAME}"; \
    if [ -n "${LLVM_MIRROR_BASE}" ]; then \
        base_url="${LLVM_MIRROR_BASE}"; \
    else \
        base_url="https://apt.llvm.org"; \
    fi; \
    base_url="${base_url%/}"; \
    echo "deb ${base_url}/${distro}/ llvm-toolchain-${distro}-14 main" > /etc/apt/sources.list.d/llvm-14.list; \
    apt-get update -o Acquire::Retries=3 \
    && apt-get install -y --no-install-recommends clang-14 llvm-14 lld-14 lldb-14 \
    && rm -rf /var/lib/apt/lists/* && clang-14 --version && llvm-strip-14 --version \
    && update-alternatives --install /usr/bin/clang clang /usr/bin/clang-14 200 \
    && update-alternatives --install /usr/bin/clang++ clang++ /usr/bin/clang++-14 200 \
    && clang --version \
    && if [ -x /usr/bin/llvm-strip-14 ] && [ ! -e /usr/local/bin/llvm-strip ]; then ln -s /usr/bin/llvm-strip-14 /usr/local/bin/llvm-strip; fi \
    && if [ ! -e /usr/bin/musl-g++ ]; then ln -s /usr/bin/g++ /usr/bin/musl-g++; fi

RUN . /etc/buildenv \
    && curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${TARGETARCH}.tar.gz" -o /tmp/go.tgz \
    && rm -rf /usr/local/go \
    && tar -C /usr/local -xzf /tmp/go.tgz \
    && rm -f /tmp/go.tgz

RUN . /etc/buildenv \
    && wget -q "https://github.com/protocolbuffers/protobuf/releases/download/v${PROTOC_VERSION}/protoc-${PROTOC_VERSION}-linux-${PROTOC_ARCH}.zip" -O /tmp/protoc.zip \
    && unzip -q /tmp/protoc.zip -d /tmp/protoc \
    && install -m 0755 /tmp/protoc/bin/protoc /usr/local/bin/protoc \
    && cp -r /tmp/protoc/include/* /usr/local/include/ \
    && rm -rf /tmp/protoc /tmp/protoc.zip

RUN go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.11 \
    && go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.1 \
    && go install github.com/pseudomuto/protoc-gen-doc/cmd/protoc-gen-doc@v1.5.1

RUN curl --proto '=https' --tlsv1.2 -sSf https://sh.rustup.rs \
    | sh -s -- -y --profile minimal --default-toolchain none

ENV RUSTUP_DIST_SERVER="${RUSTUP_DIST_SERVER}"
ENV RUSTUP_UPDATE_ROOT="${RUSTUP_UPDATE_ROOT}"

RUN set -eux; \
    . /etc/buildenv \
    && for toolchain in "${RUST_TOOLCHAIN_HYPERVISOR}" "${RUST_TOOLCHAIN_E2BAPI}" "${RUST_TOOLCHAIN_AGENT}"; do \
        rustup toolchain install "${toolchain}" --profile minimal; \
        rustup component add rust-src clippy rustfmt rust-analyzer llvm-tools-preview --toolchain "${toolchain}"; \
        rustup target add ${TARGET_UNAME_ARCH}-unknown-linux-musl --toolchain "${toolchain}"; \
    done; \
    rustup default "${RUST_TOOLCHAIN_DEFAULT}"

RUN mkdir -p "${CARGO_HOME}" /root/.cargo \
    && printf '[registries.crates-io]\nprotocol = "sparse"\n\n[net]\ngit-fetch-with-cli = true\n' > "${CARGO_HOME}/config.toml" \
    && ln -sf "${CARGO_HOME}/config.toml" /root/.cargo/config.toml \
    && ln -sf "${CARGO_HOME}/env" /root/.cargo/env

RUN . /etc/buildenv \
    && tmp_dir="$(mktemp -d)" \
    && wget -q "https://github.com/seccomp/libseccomp/releases/download/v${LIBSECCOMP_VERSION}/libseccomp-${LIBSECCOMP_VERSION}.tar.gz" -O "${tmp_dir}/libseccomp.tgz" \
    && tar -xzf "${tmp_dir}/libseccomp.tgz" -C "${tmp_dir}" --strip-components=1 \
    && cd "${tmp_dir}" \
    && CC=musl-gcc ./configure --host=${TARGET_UNAME_ARCH}-linux-musl CPPFLAGS="-I/usr/include/${TARGET_UNAME_ARCH}-linux-musl -idirafter /usr/include -idirafter /usr/include/${TARGET_UNAME_ARCH}-linux-gnu" CFLAGS="-O2 -I/usr/include/${TARGET_UNAME_ARCH}-linux-musl -idirafter /usr/include -idirafter /usr/include/${TARGET_UNAME_ARCH}-linux-gnu" --disable-shared --enable-static --prefix=/usr/local/lib64/libseccomp \
    && make -j"$(nproc)" \
    && make install \
    && rm -rf "${tmp_dir}"

RUN . /etc/buildenv \
    && openssl_dir=/usr/include/${TARGET_UNAME_ARCH}-linux-gnu/openssl \
    && if [ -n "${openssl_dir}" ] && [ -f "${openssl_dir}/opensslconf.h" ] && [ ! -f /usr/include/openssl/opensslconf.h ]; then \
        cp "${openssl_dir}/opensslconf.h" /usr/include/openssl/opensslconf.h; \
    fi

# ISA-L SVE sources on aarch64 need arm_sve.h, which Ubuntu 20.04's gcc-9
# does not ship. gcc-10 does. Keep this off the earlier apt layer so LLVM
# and rustup stay cacheable when only this changes.
RUN . /etc/buildenv \
    && if [ "$(uname -m)" = aarch64 ]; then \
        apt-get update -o Acquire::Retries=3 \
        && apt-get install -y --no-install-recommends gcc-10 g++-10 \
        && rm -rf /var/lib/apt/lists/*; \
    fi

# CubeS3lvol prebuilt SPDK + AWS CRT (stamp-driven; trimmed after compile).
COPY CubeS3lvol/setup_dep.sh /tmp/s3lvol-dep/setup_dep.sh
COPY CubeS3lvol/patches /tmp/s3lvol-dep/patches
RUN chmod +x /tmp/s3lvol-dep/setup_dep.sh \
    && /tmp/s3lvol-dep/setup_dep.sh --jobs "$(nproc)" --emit-builder-prebuilt \
    && rm -rf /tmp/s3lvol-dep

# The pinned mkfs.erofs (see the erofs-utils stage): CubeTemplateCenter tests
# that convert with the real converter find it through
# CUBE_TEMPLATE_CENTER_MKFS_EROFS, and fail instead of skipping in CI.
# The label lets `make builder-image` rebuild an image that predates it.
COPY --from=erofs-utils /usr/local/bin/mkfs.erofs /usr/local/bin/fsck.erofs /usr/local/bin/
ENV CUBE_TEMPLATE_CENTER_MKFS_EROFS=/usr/local/bin/mkfs.erofs
ARG EROFS_UTILS_VERSION=1.9.4
RUN mkfs.erofs --version | grep -qx "mkfs.erofs (erofs-utils) ${EROFS_UTILS_VERSION}"

# xfsprogs backs the loopback XFS of the Cubelet reflink tests
# (Cubelet/hack/reflink-xfs-test.sh); the org.cubesandbox.xfsprogs label
# below lets builder-image notice an older image without it.
RUN mkfs.xfs -V

ARG S3LVOL_SPDK_STAMP=unknown
ARG S3LVOL_AWS_STAMP=unknown
LABEL org.cubesandbox.s3lvol.spdk-stamp="${S3LVOL_SPDK_STAMP}" \
      org.cubesandbox.s3lvol.aws-stamp="${S3LVOL_AWS_STAMP}" \
      org.cubesandbox.erofs-utils.version="${EROFS_UTILS_VERSION}" \
      org.cubesandbox.xfsprogs="1"

WORKDIR /workspace

CMD ["/bin/bash"]
