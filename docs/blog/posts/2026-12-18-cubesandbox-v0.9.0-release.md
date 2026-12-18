---
title: "CubeSandbox v0.9.0 Release: A New Storage Engine, Cross-Machine Failure Recovery, and Dynamic Resource Adjustment"
date: 2026-12-18
author: Cube Sandbox Team
description: "This release contains 221 PRs from 59 contributors and delivers 10 core features for production operation: the new self-developed storage engine Cubestor gives sandboxes near-local-disk IO performance; sandboxes can recover across nodes after a node failure; per-sandbox CPU and memory specs can be adjusted at creation; the Kubernetes compute-node canary upgrade flow is rebuilt; and OpenTelemetry traces the whole lifecycle end to end. Note: the CubeS3lvol storage backend and the Tencent Cloud Terraform deployer are deprecated as of this release and planned for removal in v1.0.0."
featured: true
weight: 1
---

# CubeSandbox v0.9.0 Release: A New Storage Engine, Cross-Machine Failure Recovery, and Dynamic Resource Adjustment

Today, CubeSandbox v0.9.0 is officially released. This release contains 221 PRs from 59 contributors and delivers 10 core features around production operation: **a brand-new storage engine, Cubestor; cross-node recovery of sandboxes after node failures; per-sandbox specs configurable at creation; a rebuilt canary upgrade flow for Kubernetes compute nodes; and full-chain tracing built on OpenTelemetry.**

### I. Core Features at a Glance

#### 1. The new self-developed storage engine, Cubestor, goes live

v0.9.0 ships Cubestor, Cube's new self-developed storage backend, built to solve both local IO performance and cross-machine restore speed. While a sandbox is running, Cubestor keeps steady-state reads and writes on the local disk and pulls baseline data from remote on demand, caching it locally — shared storage never sits in the regular IO path — so **sandboxes get near-local-disk latency and throughput.**

For cross-node pause/resume, snapshots and failure migration, Cubestor combines copy-on-write (CoW) with block-level incremental sync. In storage format, Cubestor replaces sparse files with a compact block map, reducing space usage on shared and object storage. Cubestor also splits the storage protocol, volume backends and the shared-storage layer into independent modules that can each be extended or replaced.

#### 2. Cross-node recovery of sandboxes when a node fails or restarts

When a compute node fails or needs maintenance, users can mark the node offline via CubeOps and migrate affected sandboxes onto other healthy nodes in the cluster for restart; this capability currently supports templates using the Cubestor and JuiceFS backends. If the node simply reboots in place, Cubelet automatically brings local sandboxes back up after the node recovers. The data-plane routing now resolves compute-node IPs dynamically by NodeID, so after an IP change the control plane can still identify the node and inbound sandbox traffic recovers automatically.

#### 3. Adjusting specs at sandbox creation

Previously, a sandbox's CPU, memory and disk size were fixed in the template; changing specs meant rebuilding the template. v0.9.0 lets users **specify per-sandbox CPU and memory at creation** (x86_64 only), and also **grow the RootFS disk online at creation** via the rootfs_size parameter. Different spec needs on the same image can now share one template.

#### 4. Volume upgrades: dynamic mount at runtime, direct S3 reads, and an NFS plugin

Previously, volumes could only be mounted at sandbox creation. v0.9.0 lets users **dynamically mount plugin volumes while the sandbox is running, via the API and the Python / Go / Node SDKs**; the implementation is based on virtiofs hot-plug, requires no sandbox restart, and mount relationships persist across pause/resume and snapshot-based starts. On the read side, the multi-language SDKs support **reading volume files directly from object storage via S3 presigned URLs** — file traffic no longer transits the control plane, large-file reads are faster, and control-plane load drops. In addition, v0.9.0 adds an NFS volume plugin, so sandboxes on different nodes can mount and share the same NFSv3 directory on demand.

#### 5. Simplified lifecycle architecture: CLM removed; Webhooks, hooks and snapshot TTL added

v0.9.0 pushes idle-timeout detection down to the compute nodes — each Cubelet handles it locally — so the standalone centralized lifecycle-management component (CLM) is no longer deployed, the cluster layout is simpler, and large-scale clusters are more stable.

On top of that, lifecycle management gains three capabilities. First, the system can **push sandbox create/pause/resume/destroy events to external business systems via async Webhooks**, **easing integration with audit and automation pipelines**. Second, users can configure postStart and preStop hook commands in templates to **run initialization checks before the sandbox is ready or cleanup before it stops**. Third, users can set a TTL on snapshots, and **the system reclaims them automatically once they expire and are no longer referenced by any sandbox**.

#### 6. cube-envd, a Rust sandbox daemon

v0.9.0 adds cube-envd, a Rust daemon developed and maintained by Cube (optional). cube-envd is fully E2B-protocol compatible, handles health checks, command execution, PTY terminals, file operations and other data-plane services inside the sandbox, and supports opt-in REST request tracing. We have integrated cube-envd into the base image and the template build pipeline; choose it as you need.

#### 7. Kubernetes compute-node deployment rebuilt

v0.9.0 reworks how compute nodes are deployed and upgraded under Kubernetes. Users can install, upgrade and roll back compute nodes with the standard Helm flow, or wire these operations into an existing release system; **an upgrade can touch the control plane only, or roll out node by node in canary batches**. On the network side, compute-node components now run in the Pod Network instead of occupying host ports, avoiding conflicts with other host services and cluster CNIs. During upgrade, a node waits for pending pause snapshots to finish uploading before swapping storage components, and automatically restores sandbox volume mounts after the upgrade; a fresh Helm install now defaults the control plane and CubeProxy to multi-replica high availability and enables S3 artifact storage by default.

#### 8. OpenTelemetry end-to-end observability

v0.9.0 integrates OpenTelemetry, enabling distributed tracing across components over the full sandbox lifecycle — **the trace extends all the way to cube-agent inside the sandbox, and sandbox deletion now has cross-service tracing too**. For logs and metrics, the cluster collects them from core components uniformly through the OTel Collector — users can view them in Grafana without touching component configs — and CubeProxy adds request-level metrics.

#### 9. Idle-memory reclaim and full-memory snapshot optimization

The guest kernel gains active memory reclaim based on Linux DAMON and the page-reporting mechanism, enabled per template. Once on, the guest kernel returns memory that stays idle long after the sandbox's peak usage back to the host, **raising per-node density in memory-oversubscription scenarios**. On the snapshot side, full-memory snapshots automatically skip unmapped and zero pages, **shrinking snapshot size and speeding both save and restore**.

#### 10. Template build-cache and distribution optimizations

v0.9.0 speeds up the template build and distribution pipeline in several places.

- Build side: the artifact fingerprint scope is narrowed to fields that actually change rootfs bytes; when users only tweak environment variables, startup commands or resource specs, the existing rootfs artifact is reused with no rebuild. TemplateCenter now computes the hash only once when uploading ext4 artifacts and reports build progress live during the BUILDING_EXT4 phase.

- Distribution side: Cubelet can download rootfs artifacts straight from object storage via S3 presigned URLs instead of CubeMaster relaying node by node, falling back to the original path automatically if direct download fails; Cubelet's sparseCopy of ext4 artifacts also drops the byte-by-byte zero scanning overhead.

***⚠️ Important change:** as of v0.9.0, the CubeS3lvol (backend=s3) storage backend and the Tencent Cloud Terraform deployer are deprecated. **They still work in this release, but are planned for removal in v1.0.0. Please migrate gradually to the Cubestor storage backend and Kubernetes / hybrid deployment.***

### Other Enhancements Worth Mentioning

- **Scheduling and resource management:** users can create machine types via CubeOps and bind machine types and custom labels to compute nodes; grouping nodes with the same CPU model but different host-kernel versions into one machine type lets sandboxes resume across nodes within that type instead of being blocked by kernel minor-version differences. v0.9.0 also supports adjusting host oversubscription ratios, adds the enable_numa_affinity switch (off by default), and now has Cubelet auto-size the cgroup pool and TAP device pool from the host's actual capacity.

- **Network and security:** CubeEgress allowOut rules gain "IP / domain + protocol + port" combinations beyond plain IP/domain granularity; CubeAPI supports separate read and write rate-limit thresholds; a new CUBE_API_ALLOW_GET_HOST_PORT switch controls whether the host-port endpoint query API is exposed.

- **SDK and E2B compatibility:** sandbox list and detail response fields align further with the E2B protocol; the Go SDK supports streaming file upload and fixes real-time output retrieval during command runs.

- **Deployment and operations:** Cubelet persists its state data to disk instead of tmpfs (existing environments migrate automatically), so host reboots no longer lose paused sandboxes and storage state; one-click deployment and template building support custom CA certificates; the default PVM kernel is upgraded to kernel-release-20261208-1.

- **Bug fixes:** v0.9.0 fixes more than 60 issues; the production-stability highlights include: node resource counters drifting out of sync under high-concurrency creation, causing quota overshoot; sporadic status-check timeouts misjudging healthy sandboxes as crashed and triggering restarts; OnFailure sandboxes not auto-recovering after host reboots; hostnames not refreshing after restore from a memory snapshot; Cubelet reporting root-partition capacity for disk accounting and scheduling; VMM thread livelock on abnormal vCPU exit; CubeMaster route-cache desync under multi-replica deployments; and CubeNet mistakenly freeing SNAT port ranges held by other sandboxes under concurrency *(see the full Changelog for details)*.

### Coming Soon……

**CubeSandbox v1.0.0 (GA), the first stable release, is planned for early January 2027.** With v0.9.0 out, the key architecture and core capabilities for v1.0.0 are in place; next we will focus on production-hardening, performance tuning and fixes.

**Event preview: Cube Talk Beijing takes place on December 26 — the sessions will center on real-world feedback on v0.9.0 and the direction of v1.0.0. Cubers are welcome to join us, share your experience, and raise your problems or requests in person.**

Everyone is welcome to upgrade to and test v0.9.0, report issues via Issues or PRs, and join the roadmap discussions.

Full Changelog: [CubeSandbox/docs/zh/changelog/v0.9.0.md at master · TencentCloud/CubeSandbox · GitHub](https://github.com/TencentCloud/CubeSandbox/blob/master/docs/zh/changelog/v0.9.0.md)

Cube Sandbox open-source repository: [GitHub - TencentCloud/CubeSandbox: Instant, Concurrent, Secure & Lightweight Sandbox for AI Agents.](https://github.com/TencentCloud/CubeSandbox)
