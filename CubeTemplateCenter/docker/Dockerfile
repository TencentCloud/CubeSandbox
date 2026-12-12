# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Multi-stage build for cube-templatecenter.
#
# Build context MUST be the repository root:
#   docker build -f CubeTemplateCenter/docker/Dockerfile -t cube-templatecenter:TAG .
#
# See .github/workflows/release-docker-images.yml.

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

# ── Build stage ────────────────────────────────────────────────────────────────
FROM golang:1.25-bookworm AS builder
ARG TARGETARCH
ARG CUBE_VERSION=0.0.0-dev
ARG CUBE_COMMIT=unknown
ARG CUBE_BUILD_TIME=unknown

WORKDIR /src

# go.mod uses local replace; COPY those module roots before go mod download.
COPY CubeTemplateCenter/go.mod CubeTemplateCenter/go.sum ./
COPY CubeMaster/go.mod CubeMaster/go.sum /CubeMaster/
COPY pkgs/CubeLog/go.mod pkgs/CubeLog/go.sum /pkgs/CubeLog/
COPY pkgs/blobstore/go.mod pkgs/blobstore/go.sum /pkgs/blobstore/
COPY pkgs/cubedb/go.mod pkgs/cubedb/go.sum /pkgs/cubedb/
COPY Cubelet/go.mod Cubelet/go.sum /Cubelet/
COPY pkgs/proto/go.mod pkgs/proto/go.sum /pkgs/proto/
COPY pkgs/sandboxrestart/go.mod /pkgs/sandboxrestart/
COPY pkgs/rootfsmanifest/go.mod /pkgs/rootfsmanifest/
COPY pkgs/redisx/go.mod pkgs/redisx/go.sum /pkgs/redisx/
COPY pkgs/snapshotmode/go.mod /pkgs/snapshotmode/
COPY pkgs/kernelcmdline/go.mod /pkgs/kernelcmdline/
RUN go mod download

COPY CubeTemplateCenter/ ./
COPY CubeMaster/ /CubeMaster/
COPY pkgs/CubeLog/ /pkgs/CubeLog/
COPY pkgs/blobstore/ /pkgs/blobstore/
COPY pkgs/cubedb/ /pkgs/cubedb/
COPY Cubelet/ /Cubelet/
COPY pkgs/proto/ /pkgs/proto/
COPY pkgs/sandboxrestart/ /pkgs/sandboxrestart/
COPY pkgs/rootfsmanifest/ /pkgs/rootfsmanifest/
COPY pkgs/redisx/ /pkgs/redisx/
COPY pkgs/snapshotmode/ /pkgs/snapshotmode/
COPY pkgs/kernelcmdline/ /pkgs/kernelcmdline/

ENV CGO_ENABLED=0
RUN set -eux; \
    case "${TARGETARCH}" in \
      amd64) goarch=amd64 ;; \
      arm64) goarch=arm64 ;; \
      *) echo "unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    GOOS=linux GOARCH="${goarch}" go build -o /out/templatecenter \
      -ldflags "-s -w \
        -X 'github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/version.Version=${CUBE_VERSION}' \
        -X 'github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/version.Commit=${CUBE_COMMIT}' \
        -X 'github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/version.BuildTime=${CUBE_BUILD_TIME}'" \
      ./cmd/templatecenter

# ── Runtime stage ──────────────────────────────────────────────────────────────
FROM ubuntu:24.04

# skopeo + umoci are MANDATORY here, not diagnostic conveniences: this process is
# the one that actually pulls the source image and unpacks its layers before
# mkfs. e2fsprogs provides mkfs.ext4, and mount/losetup (util-linux) back the
# loop-device path. A missing tool surfaces late, as a failed build reported over
# the status callback, so they are pinned in the image rather than assumed.
RUN apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
        e2fsprogs \
        file \
        gawk \
        iproute2 \
        iputils-ping \
        netcat-openbsd \
        skopeo \
        tzdata \
        umoci \
        util-linux \
        xz-utils \
    && rm -rf /var/lib/apt/lists/* \
    && cp /usr/share/zoneinfo/Asia/Shanghai /etc/localtime \
    && echo "Asia/Shanghai" > /etc/timezone \
    && update-ca-certificates

# mkfs.erofs builds layered EROFS rootfs artifacts (see the erofs-utils stage);
# fsck.erofs is kept for diagnosing them.
COPY --from=erofs-utils /usr/local/bin/mkfs.erofs /usr/local/bin/fsck.erofs /usr/local/bin/
RUN mkfs.erofs --version

# Layout matches the one-click install prefix:
#   /usr/local/services/cubetoolbox/CubeTemplateCenter/{bin,conf.yaml}
RUN mkdir -p /usr/local/services/cubetoolbox/CubeTemplateCenter/bin
COPY --from=builder --chmod=0755 /out/templatecenter \
    /usr/local/services/cubetoolbox/CubeTemplateCenter/bin/templatecenter

RUN ["/usr/local/services/cubetoolbox/CubeTemplateCenter/bin/templatecenter", "--version"]

WORKDIR /usr/local/services/cubetoolbox/CubeTemplateCenter/

# Config is read from an environment variable, NOT from a -conf flag (the process
# reuses CubeMaster's config loader). Deployments mount conf.yaml here.
#
# Every variable this process reads is spelled CUBE_TEMPLATE_CENTER_*; the
# pre-rename CUBE_TC_* / CUBE_MASTER_* / CUBEMASTER_* spellings still work as a
# fallback and log a deprecation notice. See CubeTemplateCenter/pkg/tcconfig.
ENV CUBE_TEMPLATE_CENTER_CONFIG_PATH=/usr/local/services/cubetoolbox/CubeTemplateCenter/conf.yaml

EXPOSE 8090

STOPSIGNAL SIGTERM

# start-period is generous because the first boot runs schema migration behind a
# DB lock, which waits for CubeMaster when both start together.
HEALTHCHECK --interval=10s --timeout=3s --retries=3 --start-period=60s \
    CMD curl -fsS http://127.0.0.1:8090/health

ENTRYPOINT ["/usr/local/services/cubetoolbox/CubeTemplateCenter/bin/templatecenter"]
