# Roadmap

Release milestones, planned work, and current progress are tracked in the
[CubeSandbox Version Iteration Plan](https://github.com/orgs/TencentCloud/projects/3/views/1).
This page summarizes the longer-term direction; use the GitHub project for the latest iteration status.

---

## Coming Soon

### Cross-Node Pause/Resume Performance

Cross-node pause/resume landed in v0.7.0 and improved significantly with Cubestor in v0.9.0 (see the [Cubestor Benchmark Report](/blog/posts/2026-12-04-cubesandbox-cubestor-perf-benchmark)). Next is cutting pause/resume latency and snapshot transfer further so cross-node restore approaches same-node speed.

### E2B API Compatibility

Close the remaining gaps between CubeSandbox's API surface and the E2B specification. The goal is full drop-in compatibility so that workloads and SDK clients targeting E2B can run against a self-hosted CubeSandbox cluster without modification.

### GPU Sandboxes

Attach host GPUs to sandboxes so Agent and inference workloads can run CUDA (and similar accelerators) inside the same isolated VM model, with the scheduler accounting for GPU inventory and placement.

### Automated Failover & Live Rebalancing

v0.9.0 delivered operator-initiated node evacuation (`node evacuate`), reboot auto-recovery, and Kubernetes batched canary rollouts (`nodeRollout`). Next is full automation: automated node/VM failure detection and failover policies, affinity/anti-affinity placement rules, priority classes, and live cluster rebalancing.

### Cubestor Ecosystem & Storage Tiering

Cubestor (introduced in v0.9.0) brings node-local XFS hot I/O with shared baseline sync. Next is expanding the Cubestor shared backend plugin ecosystem, accelerating cross-node snapshot transfer further, and introducing finer storage tiering to reduce latency and cost.

---

## How to Influence the Roadmap

1. **Open an issue** with the `enhancement` label — feature requests are reviewed during sprint planning
2. **Vote with 👍** on existing issues to signal priority
3. **Start a discussion** — major design decisions happen in GitHub Issues before any code is written
4. **Contribute** — PRs are welcome; for anything non-trivial, discuss in an issue first

See [CONTRIBUTING.md](https://github.com/TencentCloud/CubeSandbox/blob/master/CONTRIBUTING.md) for contribution guidelines.
