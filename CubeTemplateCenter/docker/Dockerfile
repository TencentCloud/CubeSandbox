# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Multi-stage build for cube-templatecenter.
#
# Build context MUST be the repository root:
#   docker build -f CubeTemplateCenter/docker/Dockerfile -t cube-templatecenter:TAG .
#
# See .github/workflows/release-docker-images.yml.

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
COPY pkgs/redisx/go.mod pkgs/redisx/go.sum /pkgs/redisx/
COPY pkgs/snapshotmode/go.mod /pkgs/snapshotmode/
COPY pkgs/kernelcmdline/go.mod /pkgs/kernelcmdline/
COPY pkgs/telemetry/go.mod pkgs/telemetry/go.sum /pkgs/telemetry/
RUN go mod download

COPY CubeTemplateCenter/ ./
COPY CubeMaster/ /CubeMaster/
COPY pkgs/CubeLog/ /pkgs/CubeLog/
COPY pkgs/blobstore/ /pkgs/blobstore/
COPY pkgs/cubedb/ /pkgs/cubedb/
COPY Cubelet/ /Cubelet/
COPY pkgs/proto/ /pkgs/proto/
COPY pkgs/sandboxrestart/ /pkgs/sandboxrestart/
COPY pkgs/redisx/ /pkgs/redisx/
COPY pkgs/snapshotmode/ /pkgs/snapshotmode/
COPY pkgs/kernelcmdline/ /pkgs/kernelcmdline/
COPY pkgs/telemetry/ /pkgs/telemetry/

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
FROM ubuntu:26.04

# skopeo + umoci are MANDATORY for the dockerless path. e2fsprogs >= 1.47.1
# (built with libarchive) lets the unprivileged build feed a tar stream to
# `mke2fs -d -`; util-linux provides mount/losetup for the loop path. A missing
# tool surfaces late as a failed build, so they are pinned and smoke-tested here.
RUN apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
        e2fsprogs \
        file \
        gawk \
        iproute2 \
        iputils-ping \
        libarchive13t64 \
        netcat-openbsd \
        skopeo \
        tzdata \
        umoci \
        util-linux \
        xz-utils \
    && rm -rf /var/lib/apt/lists/* \
    && cp /usr/share/zoneinfo/Asia/Shanghai /etc/localtime \
    && echo "Asia/Shanghai" > /etc/timezone \
    && update-ca-certificates \
    && mke2fs -V && skopeo --version && umoci --version \
    && truncate -s 2M /tmp/mke2fs-smoke.ext4 \
    && dd if=/dev/zero bs=512 count=2 2>/dev/null | mke2fs -q -t ext4 -F -b 4096 -O ^has_journal,^flex_bg -d - /tmp/mke2fs-smoke.ext4 \
    && rm -f /tmp/mke2fs-smoke.ext4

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
