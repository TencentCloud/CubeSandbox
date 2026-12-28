# Production Deployment Selection Guide

CubeSandbox offers two generally available Kubernetes-based topologies for production: **Full Kubernetes** and **Hybrid**.

The choice comes down to one question: **do you prioritize easier setup, or lossless compute-node upgrades?**

- **Easier setup, and brief pauses are acceptable** (label a node to add it, but compute-node upgrades pause/resume sandboxes and reset active connections) → choose **[Full Kubernetes Deployment](#full-kubernetes-deployment)**.
- **Keep running sandboxes untouched during upgrades** (no pause needed and faster upgrades, in exchange for more upfront host and network setup) → choose **[Hybrid Deployment](#hybrid-deployment)**.

::: info Non-Kubernetes or testing setups?
This page only compares the two production Kubernetes topologies. For single-node trials or clusters without Kubernetes, see [Quick Start](./quickstart.md), [PVM Deployment](./pvm-deploy.md), [Bare-Metal Deployment](./bare-metal-deploy.md), or [Multi-Node Cluster Deployment](./multi-node-deploy.md).
:::

## Comparison at a Glance

| Dimension | Full Kubernetes Deployment | Hybrid Deployment |
| --- | --- | --- |
| **Architecture** | Control plane + compute nodes in K8s (Helm) | K8s control plane + bare-metal / VM compute nodes (systemd) |
| **Setup complexity** | **Low**: centralized in Helm `values.yaml` | **Higher**: requires Service exposure, L3 reachability, CA pull, and per-host `.env` |
| **Adding compute nodes** | **Simple**: label a node to auto-deploy | **Manual**: run `install-compute.sh` on each host |
| **Upgrade impact on sandboxes** | Defaults to `pause-resume`: pauses and resumes all sandboxes on the node before Pod recreation (lossy: active connections break) | No need to pause sandboxes: host services restart in place while running sandboxes keep running with state intact |
| **Upgrade duration** | Slower, scaling with sandbox density during pause/resume | Faster, with no full-node pause/resume overhead |
| **Kubernetes coupling** | Account for Pod network overhead or test `hostNetwork` compatibility with CNI / PSA | Data plane is independent of K8s — no CNI / PSA / kubelet eviction conflicts |

## Full Kubernetes Deployment

**Why choose it**: It is the easiest path to deploy and scale. Label a machine with `cube.tencent.com/cube-node=true` and the Operator deploys and manages the node components automatically; configuration and rollouts stay centralized in Helm.

**What to keep in mind**:

- **Compute-node upgrades are lossy and slower**: Updating `cube-node` runtime images, the Big Pod template, or independent storage Pods recreates the Pod, so it defaults to `pause-resume` — pausing all sandboxes on the node, recreating the Pod, and resuming them afterward. Active network connections reset, clients must reconnect, and higher sandbox density lengthens the rollout. Use batched `nodeRollout` upgrades in production.
- **Not every upgrade pauses sandboxes**: Control-plane-only upgrades (`nodeRollout.enabled=false`) and Installer-only toolchain updates (`shim` / `kernel` / `guest`) do not recreate the Big Pod.
- **Networking mode**: Keep the default Pod network (`cubeNode.hostNetwork: false`). If you enable `hostNetwork: true`, validate compatibility with your CNI and Pod Security Admission in a non-production cluster first.

## Hybrid Deployment

**Why choose it**: Compute nodes run directly on Linux hosts via systemd, with no Kubernetes Pod recreation constraint. Upgrading **does not require pausing or stopping running sandboxes** — sandbox state stays intact and upgrades finish faster. It also avoids privileged Pod / `hostNetwork` conflicts with CNIs and Pod Security Admission, as well as kubelet resource-pressure evictions.

**What to keep in mind**:

- **More upfront configuration**: You need to expose `cube-master` and `cube-ops` (for example, via internal LB or NodePort), ensure bidirectional L3 reachability between Pods and compute hosts, pull matching CA certificates, and maintain `.env` and `install-compute.sh` per host.
- **Brief side effects of service restarts**: The upgrade script restarts host services in place (briefly pausing new create/pause/resume/destroy handling). Restarting `cube-egress` briefly drops active L7 outbound connections, and restarting JuiceFS (`jfs`) or Cubestor `nbd` mounts interrupts active I/O (Cubestor `nvme` mode reconnects automatically at the kernel level). If workloads are sensitive even to those brief restarts, stop new scheduling with `cubeopscli node isolate` first (note: `isolate` only blocks new scheduling and does not evict existing sandboxes) and upgrade off-peak or after existing sandboxes finish.

## Next Steps

- [Kubernetes Deployment](./kubernetes/) — Helm install, architecture, batched canary upgrades, and FAQ.
- [Hybrid Deployment](./hybrid-deploy.md) — K8s control plane + bare-metal / VM data plane setup and blue-green upgrades.
- [Node Operations](./node-operations.md) — exact semantics for `node isolate`, host-down recovery, and node removal.
