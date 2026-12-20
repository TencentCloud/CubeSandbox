---
title: "Cutting pause Latency by 80%: Connection State, Teardown Ordering, and Snapshot-Volume Optimization in CubeSandbox Pause/Resume"
date: 2026-12-18
author: Lou Zhihao
description: "Pause and resume are among the most frequently triggered lifecycle operations in an agent sandbox. While investigating CubeSandbox's same-node pause/resume path, the author's team found that repeatedly pausing the same sandbox deepens the snapshot chain each round and makes clones slower and slower. They responded with four optimizations — moving teardown off the critical path, keeping agent connections across pause, skipping redundant calls, and volume promotion — taking pause from ~200ms to 30ms and resume from ~93ms to 86ms."
featured: true
weight: 2
---

# Cutting pause Latency by 80%: Connection State, Teardown Ordering, and Snapshot-Volume Optimization in CubeSandbox Pause/Resume

*Author: Lou Zhihao, independent developer*

**Editor's note:** Pause and resume are among the most frequently triggered lifecycle operations in an agent sandbox — every millisecond of latency accumulates into total task time. While investigating CubeSandbox's same-node pause/resume path, the author's team found that repeatedly pausing the same sandbox deepens the snapshot chain round after round, making clones slower and slower.

In response, they applied four optimizations — moving teardown off the critical path, keeping agent connections alive across pause, skipping redundant calls, and volume promotion — taking pause from ~200ms to 30ms and resume from ~93ms to 86ms. This article records the thinking and the techniques behind them.

## 1. Why Optimize pause/resume

In agent scenarios, sandbox pause and resume happen constantly. A 100ms hit per operation is easy to miss, but the cumulative total is not: every 100ms saved adds up to a lot of time.

A sandbox's state is more than memory: it includes workspace files, running commands and open connections. Lose any of it and the whole task may rerun — or worse, leave a "half-done" state behind: files half-written, connections half-open, the program with no memory of which step it was on, and results that cannot be undone. So the premise of this round of optimization was: **latency can be squeezed item by item, but the correctness of state cannot give way.**

## 2. Four Optimizations

We first measured CubeSandbox's pause and resume latency on our own test machines: pause about 200ms, resume about 93ms. All gains below are measured against that baseline.

The measurement method: alternate between pre- and post-optimization builds on the same machine, across single-shot, 5-way and 10-way concurrency, averaging with p50/p95 as reference. The numbers in the individual PR descriptions come from different machines and versions, so their baselines differ slightly from the above.

Around the pause/resume critical path, we made four main optimizations:

| Optimization | Phase | Time saved | PR | Status |
|:---|:---|:---|:---|:---|
| Move VM teardown off the critical path | pause | ~60ms | [PR #1731](https://github.com/TencentCloud/CubeSandbox/pull/1731) | merged |
| Keep agent connections across pause | pause | ~50ms | [PR #1771](https://github.com/TencentCloud/CubeSandbox/pull/1771), [PR #1925](https://github.com/TencentCloud/CubeSandbox/pull/1925) | merged |
| Skip the CreateContainer RPC | resume | ~7ms | [PR #1773](https://github.com/TencentCloud/CubeSandbox/pull/1773) | in review |
| Skip no-op ioctls on aarch64 | resume | 1–2ms | [PR #1865](https://github.com/TencentCloud/CubeSandbox/pull/1865) | merged |

Table 1: The four optimizations, their phases and time saved

**1) Moving VM teardown off the critical path.** The last step of pause is tearing down the paused VM. Before the optimization, this ran entirely before pause returned. For a 2 GiB sandbox, unmapping guest memory and closing the KVM fd alone cost about 60ms. PR #1731 moved these two steps onto a background thread that runs after pause returns. The remaining teardown still completes before returning — terminating the worker, deleting vsock and vhost-user socket files, closing tap and disk fds — so the host-side resources are mostly released at return. Measured on v0.7.2 with a 2 GiB sandbox: single-shot pause dropped from 149.8ms to 88.4ms, and average request time at concurrency 50 fell from 515.9ms to 411.8ms, with resume unaffected.

**2) Keeping agent connections across pause.** Before, pause first closed the agent's connections, then waited a fixed 50ms for the guest to reclaim the closed sockets. The guest-side cleanup cannot be observed from outside, so the 50ms was an empirical value: if the freeze happened to land inside that window, the snapshot would capture a half-torn-down connection, and the agent channel would deadlock right after resume. PR #1771 removed the wait, letting connections freeze into the snapshot; after resume, the vsock device sends an RST on each connection to tell the guest to clean up. This optimization later triggered the tail-latency problem detailed in Section 3.

**3) Skipping the CreateContainer RPC.** After restoring from a snapshot, the container is already running in the guest and already present in the restored agent's process table. Issuing CreateContainer again is a wasted round trip. PR #1773 lets containers without mount-propagation annotations skip the RPC entirely; annotated containers keep the original behavior.

**4) Skipping no-op ioctls on aarch64.** Restoring a snapshot on aarch64 issues about 1,330 KVM ioctls — roughly 670 KVM_SET_ONE_REG and 660 KVM_SET_DEVICE_ATTR. When the vGIC is freshly created, most of those registers are already 0, and writing 0 is architecturally a no-op. PR #1865 skips those writes. This is the smallest of the four, saving only 1–2ms.

After multiple rounds of optimization, **we re-measured on the same machine: pause 30ms, resume 86ms, both single-concurrency averages.**The two merged pause-side items account for about 110ms; the remaining ~60ms comes from not-yet-merged changes and local pending code. Resume went from 93ms to 86ms — matching the 7ms saved by skipping CreateContainer in PR #1773.

## 3. The 3-Second Tail: Port Reuse and a Revert

After PR #1771 merged, we kept observing resume with the same tests: the median barely moved, but tail latency occasionally spiked past 3 seconds. Per the statistics in PR #1925, the phenomenon occurs with 10%–25% probability, varying with host timing.

We first suspected the retry logic, then read vmm.log and found a common signature of failed resumes: the port assigned to the first reconnect was exactly the one the previous round's monitor connection had held. Retry logic only affects how many times we retry; it cannot make the first reconnect land on a fixed port. The evidence pointed to port reuse, not retry policy.

The full failure chain:

1. At pause, the monitor's watcher is aborted, closing the connections it holds; the muxer releases the ports.
2. The guest usually has not yet processed that close before freezing, so a zombie socket is saved into the snapshot.
3. After resume, port allocation restarts from the beginning of the range; the first reconnect gets exactly the just-released port and collides with the zombie socket.
4. The collision produces one of two outcomes: the new connection is RST immediately, or the first RPC waits out the 3-second timeout. Both shapes appear in the logs.

Community maintainers reproduced the issue in their own environment, more severely: a failure rate around 10%, with single waits of 5 and 10 seconds, exceeding the retry cap. The shapes differ, but the root cause is the same.

With the root cause identified, our first fix direction borrowed from Firecracker: do not persist vsock at all; on restore, have the guest kernel reset the whole connection layer, at the cost of forcing host applications to reconnect. We ran four controlled experiments with this approach — all worse: every restore was guaranteed to fail once and only succeed after retry. The reason: the wholesale reset also kills freshly established connections. The guest executes the reset at a moment that overlaps shim's ~100ms fast-reconnect window, so stale and fresh connections cannot be told apart. Firecracker does not hit this because its guest reconnects on a slow, seconds-scale rhythm and never competes with that window.

So we chose crash-consistency: **a snapshot must not contain half-open connections that are neither alive nor closed.**Concretely, instead of resetting after restore, every connection's fate is decided before the freeze: the main channel and the monitor connection cross the freeze together with their ports; all other connections close cleanly before freezing.

The core change in PR #1925 is making the sandbox hold monitor_conn itself, so abort no longer closes it. Like the main channel, this connection crosses the freeze, receives an RST on restore, and its port stays reserved. The pause path pays nothing extra, and the restore side needs no reset storm.

The PR compared three builds: baseline, the un-fixed version (PR #1771) and the fixed version, alternating on the same host with only the shim binary differing. The baseline ran twice; the table separates the two runs with a slash:

| Mean request time (ms) | Baseline | Un-fixed | Fixed |
|:---|:---|:---|:---|
| c1 pause | 169.8 / 167.8 | 136.1 | **119.2** |
| c10 pause | 264.1 / 300.5 | 209.0 | **193.8** |
| c1 resume | 83.3 / 85.6 | 894.7 | **89.9** |
| c10 resume | 297.9 / 324.7 | 645.3 | **264.9** |

Table 2: PR #1925's controlled tests (c1/c10 = concurrency)

Without the fix, tail latency dragged resume's average to 2–10× the baseline. With the fix, 110 resumes saw no reconnect failures, and pause ran 19%–30% below baseline.

Handling this issue involved one revert. PR #1771 merged on October 8; in the early hours of October 10, a community maintainer reported resume getting slower. We re-tested that same day, confirmed it was the tail problem above, judged that a fix would take days to validate, and so submitted a revert ([PR #1923](https://github.com/TencentCloud/CubeSandbox/pull/1923)) that merged the same day. The fix, PR #1925, went back in on October 19 after adding batch comparisons and a 52-case lifecycle suite (0 failures).

Two lessons from this episode: **an unchanged median does not mean an unchanged distribution — failures often live only in the tail; and when you cannot estimate the fix time, return to a known-good state first, then resubmit with validation.**

## 4. Pausing the Same Sandbox Repeatedly: The Snapshot Chain Gets Deeper

After solving the connection problem, same-ID loop testing surfaced another regression that only appears under specific usage: pause, resume and write repeatedly on the same sandbox, and the in-memory volume clone inside pause gets slower every round.

On the second pause, the clone segment took only a few milliseconds the first time, rose to tens of milliseconds after one round of writes, and can reach one to two seconds as the snapshot chain deepens. Measured data in the PR: with about 5,000 extents in the filesystem, each pause's clone costs about 70ms; at about 40,000 extents, about 700ms.

Root-cause analysis showed pause needs one reflink clone (FICLONE) of the memory volume, whose cost scales with the extent count — and the snapshot chain deepens every round. Optimizing the clone itself only lowers the constant and cannot suppress the growth; we are exploring that route too, but it is hard to implement.

So in [PR #1961](https://github.com/TencentCloud/CubeSandbox/pull/1961) we instead used an atomic rename(2) for volume promotion: rename the sandbox's own memory volume into the pause snapshot directly, and move the clone work into the background after resume. rename is O(1); the pause path is left with a single rename.

Consistency is guaranteed by the final catalog write, ordered as clone, fsync, rename, then catalog write. A crash before the catalog write leaves the old snapshot intact; after the write, the new volume is complete; any mid-flight failure, restart or rollback falls back to the old path. We verified the guest memory markers after 30 pause/resume rounds — content consistent.

The PR's test environment: an aarch64 server, 2 GiB guest, 1,800 dirty pages per round:

| Scenario | Before | After | Change |
|:---|:---|:---|:---|
| Steady-state rounds, pause median | 429.2ms | 364.2ms | −15% |
| Sustained load growth, 8th round | 1948.7ms | 578.9ms | −70% |
| resume median | 88.9ms | 92.8ms | within noise |

Table 3: PR #1961 measured data (still in review)

This optimization only matters for the second and later pauses of the same sandbox, and only when writes happened in between. A fresh sandbox's first pause costs only a few milliseconds; the gain there is essentially zero.

## 5. Scope and Overall Results

All optimizations above were done for same-node scenarios; cross-machine restore is untouched. By reasoning from the implementation, VM teardown, connection carry-over and dirty-page tracking do not depend on where the disk lives, so they should hold cross-machine; the rename approach depends on the same filesystem and does not hold cross-filesystem. arm64 vs x86 differences are hard to unify — on our machines, arm64's pause/resume is slightly better than x86.

Against the Section 2 baseline, pause dropped about 80% and resume 5%–10%; a dozen-plus controlled runs saw no retries and no failures. This round mainly improved latency — density is still experimental, with no solid numbers yet.

The 30ms figure in Section 2 includes unmerged changes; the published related PRs are PR #1773 (skip CreateContainer), PR #1961 (volume promotion), [PR #1977](https://github.com/TencentCloud/CubeSandbox/pull/1977) (write pause snapshots via KVM dirty log) and [PR #2130](https://github.com/TencentCloud/CubeSandbox/pull/2130) (move all of pause's teardown after return, ~10ms).

## 6. Closing Notes: Words for Peers

**Watch the tail before the median.** In Section 3, resume's median barely moved while all failures sat in the tail.

**Validate peers' approaches in your own environment.** Firecracker's "no persistence + transport reset" works in its world — ported to CubeSandbox it did worse.

**When fix time is unpredictable, revert first.** Return to a known-good state, then resubmit with validation.

**State the scope of every optimization.** The rename-based volume promotion only helps the second-and-later pauses of the same sandbox.

Many judgments here came out of our own test environment; if we missed anything, corrections from the community are welcome.
