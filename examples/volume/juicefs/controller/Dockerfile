# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Multi-stage build for the JuiceFS volume controller (RPC plugin sidecar).
#
# Build context MUST be the repository root:
#   docker build -f examples/volume/juicefs/controller/Dockerfile \
#     --build-arg JUICEFS_IMAGE=cube-sandbox-int.tencentcloudcr.com/cube-sandbox/juicefs:ce-v1.4.2 \
#     -t cube-volume-juicefs:TAG .

ARG JUICEFS_IMAGE=cube-sandbox-int.tencentcloudcr.com/cube-sandbox/juicefs:ce-v1.4.2

# ── Build stage ────────────────────────────────────────────────────────────────
FROM golang:1.25-bookworm AS builder
ARG TARGETARCH=amd64
WORKDIR /workspace

COPY pkgs/proto/ /workspace/pkgs/proto/
COPY examples/volume/juicefs/controller/ /workspace/examples/volume/juicefs/controller/

RUN set -eux; \
    case "${TARGETARCH}" in \
      amd64|arm64) goarch="${TARGETARCH}" ;; \
      *) echo "unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    cd /workspace/examples/volume/juicefs/controller; \
    go mod download; \
    CGO_ENABLED=0 GOOS=linux GOARCH="${goarch}" go build -trimpath -ldflags '-s -w' \
      -o /out/cube-volume-juicefs-controller ./cmd/cube-volume-juicefs-controller

# ── Runtime stage ──────────────────────────────────────────────────────────────
# Derived from the JuiceFS client image so `/usr/local/bin/juicefs` (and its
# webdav subcommand) stay aligned with images.juicefs and already-pulled layers.
FROM ${JUICEFS_IMAGE}
COPY --from=builder /out/cube-volume-juicefs-controller /usr/local/bin/cube-volume-juicefs-controller
ENTRYPOINT ["/usr/local/bin/cube-volume-juicefs-controller"]
