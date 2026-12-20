# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Multi-stage build for the cubestord data-plane daemon image.
#
# Build context MUST be the repository root:
#   docker build -f deploy/one-click/cubestord/Dockerfile -t cubestord:TAG .
#
# Requires BuildKit (deploy/one-click/cubestord/Dockerfile.dockerignore).
# Builder stage defaults to cubesandbox-builder (Rust toolchain on Ubuntu 20.04);
# override with --build-arg CUBE_BUILDER_IMAGE=...
# The runtime stays on Ubuntu 20.04 so glibc matches the builder stage.
#
# See .github/workflows/release-docker-images.yml.

# ── Build stage ────────────────────────────────────────────────────────────────
ARG CUBE_BUILDER_IMAGE=ghcr.io/tencentcloud/cubesandbox-builder:ubuntu2004
FROM ${CUBE_BUILDER_IMAGE} AS builder

WORKDIR /workspace

COPY Cubestor/ /workspace/Cubestor/

ARG CUBE_VERSION=0.0.0-dev
ARG CUBE_COMMIT=unknown
ARG CUBE_BUILD_TIME=unknown
ENV CUBE_VERSION=${CUBE_VERSION} \
    CUBE_COMMIT=${CUBE_COMMIT} \
    CUBE_BUILD_TIME=${CUBE_BUILD_TIME}

RUN set -eux; \
    cd /workspace/Cubestor; \
    cargo build --release --locked --bin cubestord --bin cubestorcli; \
    install -Dm0755 target/release/cubestord /out/cubestord; \
    install -Dm0755 target/release/cubestorcli /out/cubestorcli; \
    /out/cubestord --help >/dev/null 2>&1; \
    /out/cubestord --version; \
    /out/cubestorcli --help >/dev/null 2>&1

# ── Runtime stage ──────────────────────────────────────────────────────────────
FROM ubuntu:20.04

ARG DEBIAN_FRONTEND=noninteractive
ARG CUBE_VERSION=unknown
ARG CUBE_COMMIT=unknown
ARG CUBE_BUILD_TIME=unknown

LABEL org.opencontainers.image.title="cubestord" \
      org.opencontainers.image.version="${CUBE_VERSION}" \
      org.opencontainers.image.revision="${CUBE_COMMIT}" \
      org.opencontainers.image.created="${CUBE_BUILD_TIME}"

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
      ca-certificates \
      curl \
      kmod \
      tzdata \
      util-linux \
      xfsprogs \
    && rm -rf /var/lib/apt/lists/*

COPY --from=builder /out/cubestord /usr/local/bin/cubestord
COPY --from=builder /out/cubestorcli /usr/local/bin/cubestorcli
COPY deploy/one-click/scripts/common/cubestor_quota.sh /usr/local/lib/cubestor_quota.sh
RUN chmod 0644 /usr/local/lib/cubestor_quota.sh

STOPSIGNAL SIGTERM

ENTRYPOINT ["/usr/local/bin/cubestord"]
