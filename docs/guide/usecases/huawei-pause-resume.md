---
title: "Huawei: Latency Optimization for CubeSandbox Pause/Resume"
author: Lou Zhihao
date: 2026-12-18
tags:
  - pause-resume
  - performance
  - snapshot
  - aarch64
lang: en-US
---

# Huawei: Latency Optimization for CubeSandbox Pause/Resume

## Business Background

Pause and resume are among the most frequently triggered lifecycle operations in an agent sandbox; a per-operation latency of ~200ms/93ms accumulates into significant total time under pause/resume-heavy workloads. The author (Lou Zhihao) and his team ran a systematic optimization of CubeSandbox's same-node pause/resume path on v0.7.2/v0.7.3, aiming to squeeze latency item by item while never compromising state correctness.

## Pain Points

- **VM teardown sat on pause's critical path**: for a 2 GiB sandbox, unmapping guest memory and closing the KVM fd alone cost about 60ms.
- **A 50ms empirical wait when handling connections at pause**: the wait window raced the freeze timing, so snapshots could capture half-torn-down connections.
- **Tail latency**: after PR #1771 merged, resume's median was unchanged but a 3-second-plus tail appeared with 10%–25% probability (root cause: zombie sockets colliding with port reuse).
- **Degradation on repeatedly paused sandboxes**: the snapshot chain deepens every round while reflink clone cost scales with the extent count — the 8th-round pause reached 1948.7ms.

## Solution on CubeSandbox

- **Move VM teardown off the critical path** (PR #1731, merged): unmap and KVM fd close go to a background thread; single-shot pause for a 2 GiB sandbox dropped from 149.8ms to 88.4ms.
- **Keep agent connections across pause + crash-consistency fix** (PR #1771/PR #1925, merged): connections freeze into the snapshot and vsock sends RST after resume; #1925 has the sandbox hold monitor_conn itself, eliminating the port-reuse collision — un-fixed, resume's mean dragged to 2–10× baseline; fixed, 110 resumes with zero failures.
- **Skip the CreateContainer RPC** (PR #1773, in review): the container is already running after restore, so the wasted round trip is skipped, saving ~7ms.
- **Skip no-op ioctls on aarch64** (PR #1865, merged): skip the zero-value writes among the ~1,330 KVM ioctls of a restore.
- **rename(2) volume promotion** (PR #1961, in review): clone → fsync → rename → write catalog; the pause path keeps only an O(1) rename — 8th-round pause 1948.7ms → 578.9ms (−70%).

## Results

- pause went from ~200ms to 30ms (−80%), resume from ~93ms to 86ms (−5–10%), both single-concurrency averages.
- A dozen-plus controlled runs with no retries and no failures; the one revert along the way became a reusable process (return to a known-good state, resubmit with validation).
- Four distilled tips for peers: watch the tail before the median, validate peers' approaches in your own environment (Firecracker's transport-reset approach did worse on Cube), revert first when fix time is unpredictable, and state the scope of every optimization.

## References

- Full case article: [Cutting pause Latency by 80%: Connection State, Teardown Ordering, and Snapshot-Volume Optimization in CubeSandbox Pause/Resume](/blog/posts/2026-12-18-huawei-pause-resume)
- Cube Sandbox source: [TencentCloud/CubeSandbox](https://github.com/TencentCloud/CubeSandbox)
