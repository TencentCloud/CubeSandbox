---
name: run-dev
description: >
  Build, test, format, and develop CubeSandbox components. Use when asked to
  build, compile, run tests, format code, or do development work in this monorepo.
---

# CubeSandbox Development Skill

CubeSandbox is a monorepo (Go + Rust + Web). Component builds run **inside a
Docker builder container** via root `Makefile` targets. The builder image is
`cube-sandbox-builder:ubuntu2004` (`docker/Dockerfile.builder`: Go **1.25.7**,
default Rust **1.89**, plus component-specific Rust toolchains).

Paths below are relative to the repo root. Sources of truth: root `Makefile`
and `docker/Dockerfile.builder`.

## Prerequisites

```bash
docker info > /dev/null 2>&1 || { echo "Docker is not running"; exit 1; }
make builder-image
```

Set `MIRROR=cn` on `make builder-image` when building from mainland China so apt
and rustup use reachable mirrors. Rebuild with `BUILDER_FORCE_REBUILD=1` when
toolchains change.

## Build

Binaries land in `_output/bin/` (agent ext4 under `_output/cube-agent/`).

```bash
make all
```

`make all` builds: `agent`, `cube-init`, `cube-volume-s3`, `cubeapi`, `cubelet`,
`cubemaster`, `cubeops`, `cubevsmapdump`, `shim`.

| Command | Component |
|---|---|
| `make cubemaster` | Master scheduler + `cubemastercli` (Go) |
| `make cubelet` | Per-node agent + CLI; builds `cubecow-sdk` first (Go + Rust) |
| `make agent` | In-guest agent daemon (Rust) |
| `make cubeapi` / `make cube-api` | E2B-compatible REST API (Rust/musl) |
| `make shim` | containerd shim + `cube-runtime` (Rust) |
| `make cubeops` | Ops control plane (Go) |
| `make cubevsmapdump` | eBPF map dump tool (Go) |
| `make cube-volume-s3` | S3-compatible volume plugin (Go) |
| `make cube-init` / `make guest-init` | Guest PID1 (Rust/musl) |
| `make agent-ext4` / `make cube-agent-ext4` | Independent `cube-agent.ext4` |
| `make pmem-assets` | `cube-init` + `agent-ext4` |
| `make cubetemplatecenter` | Template center (Go) |
| `make cube-proxy-sidecar` | Proxy sidecar (**dev only**; not in `all`) |
| `make cubecow-smoke` | CubeCoW smoke CLI |

```bash
file _output/bin/cubemaster
```

## Test

Tests run in the builder via `make builder-run` / dedicated `*-test` targets.
Some need Redis or KVM and will fail without them.

```bash
make cubemaster-test
make cubelet-test          # skips api/ and integration/
make cubelet-mount-test    # privileged CAP_SYS_ADMIN lane
make cube-api-test
make agent-test
make shim-test
make cubecow-test-native

# Agent crate tests (no KVM for most unit tests)
make builder-run BUILDER_CMD='cd /workspace/agent && make test'

# Single CubeMaster package (packages default their own config path)
make builder-run BUILDER_CMD='cd /workspace/CubeMaster && CI=true go test -v -run TestSomething ./pkg/service/sandbox/...'

# Single agent test
make builder-run BUILDER_CMD='cd /workspace/agent && cargo test -p cube-agent test_name'
```

## Format and lint

```bash
make fmt          # Go + Rust format across components
make web-lint     # Web UI lint
make web-fmt
make web-install && make web-build && make web-dev   # Vite UI on :5173
make web-api-sync # regenerate OpenAPI types after CubeAPI changes
```

```bash
make builder-run BUILDER_CMD='cd /workspace/CubeMaster && make fmt'
make builder-run BUILDER_CMD='cd /workspace/CubeAPI && cargo fmt --check'
```

## Gotchas

1. **Redis / KVM.** `CubeMaster/pkg/base/wrapredis` panics without Redis. Some
   agent sandbox tests need KVM. Prefer package filters or `-short` while
   iterating.
2. **`CUBE_MASTER_CONFIG_PATH`.** Do not export the tracked
   `/workspace/CubeMaster/conf.yaml` globally before `make cubemaster-test`.
   Packages such as `pkg/service/sandbox` and `pkg/base/wrapredis` default to
   the tracked `conf.yaml`; `pkg/base/config`'s `TestInit` expects a
   `test/conf.yaml` fixture (gitignored; also used by `testlocal`/`testtt`)
   and skips when it is absent.
3. **No `go covdata`.** Builder Go 1.25 removed `covdata`. Prefer plain
   `go test` (no coverage). `-coverprofile` is safe only for single-package
   invocations — `make cubemaster-test` / `cubelet-test` loop one package at
   a time. Multi-package raw `go test -coverprofile=... ./...` still needs
   profile merge and hits `go: no such tool "covdata"`.
4. **Host UID in builder.** `builder-run` uses `--user $(UID):$(GID)`; outputs
   stay owned by the host user.
5. **Sequential builds.** Each `make` target starts one container. Parallelize
   with separate terminals if needed.
6. **CubeCoW before cubelet.** `make cubelet` pulls in `cubecow-sdk`; outside
   make, run `make cubecow-sdk` first.
7. **KVM for running sandboxes.** Builds work without `/dev/kvm`; creating
   sandboxes needs nested virtualization.

## Troubleshooting

| Symptom | Fix |
|---|---|
| `docker: Cannot connect` | Start the Docker daemon |
| `make: *** [builder-image] Error` | Retry `make builder-image BUILDER_FORCE_REBUILD=1`; from China add `MIRROR=cn` |
| `protoc not installed` in builder | Rebuild the builder image |
| `go: no such tool "covdata"` | Don't pass `-coverprofile` to multi-package `go test` (e.g. `./...`). Use single-package invocations, `make cubemaster-test` / `cubelet-test`, or plain `go test` without coverage. |
| `cargo: command not found` on host | Use `make <target>`, not host `cargo` |
| Slow module download | Builder GOPATH persists under `~/.cache/cube-sandbox-builder/go` |
| Redis nil panic in tests | Skip `wrapredis` or run with a reachable Redis |
