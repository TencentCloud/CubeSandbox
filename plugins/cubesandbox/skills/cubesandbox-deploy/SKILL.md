---
name: cubesandbox-deploy
description: >
  Install and bootstrap a CubeSandbox cluster (PVM quick start, bare-metal
  one-click install, template creation, first sandbox). Use when deploying
  CubeSandbox on a host, creating sandbox-code templates, or uninstalling a
  one-click install.
---

# Deploying CubeSandbox

Sources of truth: `docs/guide/quickstart.md`, `docs/guide/bare-metal-deploy.md`,
and `deploy/one-click/online-install.sh`. Harden production installs with
`docs/guide/network-hardening.md` before exposing services.

## Choose a path

| Host | Guide |
|---|---|
| Ordinary **x86_64** cloud VM without `/dev/kvm` | Quick Start + PVM (`CUBE_PVM_ENABLE=1`) |
| **x86_64** or **aarch64** machine with `/dev/kvm` | Bare-metal / one-click without PVM |
| **aarch64** without native KVM | Not supported via PVM (PVM host kernel is x86_64-only) |

Requirements shared by both paths: Linux kernel ≥ 5.4, root, glibc ≥ 2.31
(binaries built on Ubuntu 20.04), Docker for bare-metal, ≥ 8 GB RAM, and
**≥ 50 GB** free on an **XFS** mount at `/data/cubelet` (reflink CoW). Preferred
distros: OpenCloudOS 9 or TencentOS 4.

## Quick Start (cloud VM + PVM)

Run every step as root (`sudo su root`).

1. Install a `kernel-release-*` PVM host kernel from
   [GitHub Releases](https://github.com/TencentCloud/CubeSandbox/releases?q=kernel-release-&expanded=true)
   (or the [CNB mirror](https://cnb.cool/CubeSandbox/CubeSandbox/-/releases)),
   set it as the default boot entry (`grubby` / equivalent), apply
   `deploy/pvm/grub/host_grub_config.sh`, reboot, then load `kvm_pvm`.
2. Install CubeSandbox:

```bash
curl -sL https://github.com/tencentcloud/CubeSandbox/raw/master/deploy/one-click/online-install.sh | CUBE_PVM_ENABLE=1 bash
```

Skip early prechecks only when intentional:

```bash
curl -sL https://github.com/tencentcloud/CubeSandbox/raw/master/deploy/one-click/online-install.sh | ONE_CLICK_SKIP_PRECHECK=1 CUBE_PVM_ENABLE=1 bash
# or: ... | CUBE_PVM_ENABLE=1 bash -s -- --skip-precheck
```

## Bare-metal (KVM already present)

```bash
# x86_64 — mainland China mirror
curl -sL https://cnb.cool/CubeSandbox/CubeSandbox/-/git/raw/master/deploy/one-click/online-install.sh | MIRROR=cn bash

# x86_64 — GitHub
curl -sL https://github.com/tencentcloud/CubeSandbox/raw/master/deploy/one-click/online-install.sh | bash
```

ARM64: `online-install.sh` currently auto-discovers x86_64 packages only.
Download `cube-sandbox-one-click-*-arm64.tar.gz` from the release page, extract,
and run `./install.sh`.

What the one-click stack starts: CubeAPI on **:3000**, CubeMaster / Cubelet /
CubeShim, MySQL + Redis via Docker Compose, and CubeProxy (mkcert TLS +
CoreDNS for `cube.app`).

## Create a `sandbox-code` template

```bash
cubemastercli tpl create-from-image \
  --image cube-sandbox-int.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
  --writable-layer-size 1G \
  --expose-port 49999 \
  --expose-port 49983 \
  --probe 49999

cubemastercli tpl watch --job-id <job_id>
```

In mainland China prefer
`cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest`.
Only `sandbox-code:latest` is published as multi-arch today. Wait until the
template is `READY` and record the `template_id`.

## Smoke-test with a client

Official SDK (`CUBE_*` env vars) — see the `cubesandbox-sdk` skill:

```bash
pip install cubesandbox
export CUBE_API_URL=http://127.0.0.1:3000
export CUBE_TEMPLATE_ID=<template-id>
```

E2B SDK against the same API (as in the Quick Start guide):

```bash
pip install e2b-code-interpreter
export E2B_API_URL=http://127.0.0.1:3000
export E2B_API_KEY=e2b_000000
export CUBE_TEMPLATE_ID=<template-id>
export SSL_CERT_FILE=/root/.local/share/mkcert/rootCA.pem
```

## Uninstall

```bash
sudo /usr/local/services/cubetoolbox/scripts/one-click/uninstall.sh
sudo /usr/local/services/cubetoolbox/scripts/one-click/uninstall.sh check
```

Uninstall removes services, containers, volumes, runtime data, templates,
sandboxes, and snapshots — back up first.
