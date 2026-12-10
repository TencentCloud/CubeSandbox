---
title: "Apache ShenYu: Reviving Stalled Community PRs with Sandboxed Maintenance Agents"
author: ycf-76
date: 2026-12-10
tags:
  - agent
  - ci
  - e2b-compat
  - snapshot
lang: en-US
---

# Apache ShenYu: Reviving Stalled Community PRs with Sandboxed Maintenance Agents

## Business Context

[Apache ShenYu](https://github.com/apache/shenyu) is a Java API gateway. Like many Apache projects, its development moves faster than the review bandwidth of its maintainers. When I joined the maintenance effort, I found a familiar pattern: pull requests that were technically approved but had stalled for months because a later commit on master invalidated them — a review comment left unanswered, a CI regression from a PR merged after the review, or a rebase conflict with half a year of new code.

Each stalled PR needs its own resurrection cycle: rebase onto latest master, rerun the affected test suites, reconcile the change with any behavior that other merged PRs have pinned down, push, and wait for CI again. Doing this serially on a laptop, one branch checked out at a time, does not scale — and doing it with an agent on the host machine means letting automation run `mvn`, `git rebase`, and arbitrary test commands against your daily-driver environment.

This case study describes the executor workflow we use to run those resurrection cycles: one isolated microVM per pull request, orchestrated through the [Cube Sandbox](https://github.com/TencentCloud/CubeSandbox) SDK.

## Key Challenges

- **Environment pollution**: multiple PR branches on one machine means worktree juggling, Maven settings drift, and leftover processes from the last test run leaking into the next one.
- **Long, serial feedback loops**: running the affected test suites for one PR takes minutes. Doing it for four PRs one after another burns an evening.
- **Trust boundary**: the agent has to install dependencies, run arbitrary build commands, and push branches autonomously. On the host, that automation sits next to personal files, SSH keys, and browser sessions.
- **Reproducibility**: the nastiest failures are the ones that only appear on CI — for example, [apache/shenyu#8737](https://github.com/apache/shenyu/pull/8737) added integration tests that pinned the legacy cross-namespace delete behavior, so our fix for [#6826](https://github.com/apache/shenyu/issues/6826) failed on GitHub while passing locally until we understood the pinned contract. Reproducing that required a clean environment identical to CI, not "whatever the laptop currently has installed".
- **Interrupted work**: CI runs take an hour or more. A maintenance session gets interrupted mid-run and has to resume later without redoing toolchain setup.

## Solution with Cube Sandbox

The orchestration is plain Python against the [`cubesandbox` SDK](https://pypi.org/project/cubesandbox/) (E2B-compatible). Three layers:

```mermaid
flowchart LR
    subgraph host ["Host (orchestrator)"]
        O[Maintenance orchestrator] --> Q{Task queue}
        Q -->|PR #8920| S1
        Q -->|PR #7450| S2
        Q -->|next stalled PR| S3
    end
    subgraph cubenode ["Cube node"]
        S1[Sandbox: clone, rebase, mvn test]
        S2[Sandbox: clone, rebase, mvn test]
        S3[Sandbox: clone, rebase, mvn test]
    end
    S1 -->|surefire logs, patches, push| O
    S2 --> O
    S3 --> O
```

- **One sandbox per PR**: each resurrection cycle gets its own microVM created from a snapshot that already contains the toolchain, so "clean environment" is a property of every run, not a discipline.
- **Snapshot as the team baseline**: once the toolchain image is prepared (JDK 17, Maven, git, GitHub CLI), `create_snapshot()` turns it into a reusable image. Every task starts from the same snapshot — the equivalent of a CI runner image, but a `Sandbox.create()` call away.
- **Egress policy instead of trust**: `allow_internet_access=False` with an explicit allow-list for Maven Central and GitHub means the sandbox can fetch dependencies and push to the fork, and nothing else.
- **Parallelism where it pays off**: independent PRs run in independent sandboxes at the same time; `clone(n=N)` fans out one task into N variants (for example, running the same suite on different dependency versions).

The core of the executor:

```python
from cubesandbox import Sandbox

TOOLCHAIN_SNAPSHOT = "snap-java-maven-ci"  # JDK 17 + Maven + git, captured once

def revive_pr(pr_branch: str, test_targets: str) -> str:
    sandbox = Sandbox.create(
        template=TOOLCHAIN_SNAPSHOT,      # start from the snapshotted toolchain
        timeout=900,                      # long CI waits: generous idle timeout
        metadata={"repo": "apache/shenyu", "pr": pr_branch},
        allow_internet_access=False,
        network={"allow_out": [           # only what the task needs
            "repo.maven.apache.org",
            "api.github.com",
            "github.com",
        ]},
    )
    try:
        setup = sandbox.commands.run(
            f"git clone --depth 50 https://github.com/ycf-76/shenyu.git /repo "
            f"&& cd /repo && git checkout {pr_branch}"
        )
        if setup.exit_code != 0:
            return setup.stderr

        test = sandbox.commands.run(
            f"cd /repo && ./mvnw -pl shenyu-admin -am -Dtest={test_targets} "
            f"-DfailIfNoTests=false test"
        )
        return test.stdout
    finally:
        sandbox.kill()  # or sandbox.pause() to resume the investigation later
```

Long-running investigations use pause/resume instead of kill: `sandbox.pause()` preserves the full VM state while freeing CPU and memory, and `Sandbox.connect(sandbox.sandbox_id)` restores it when the maintainer comes back — useful when a flaky test needs a second look a day later.

## Results and Benefits

- **Parallel resurrection cycles**: stalled PRs are handled concurrently instead of serially; while one sandbox waits for a Maven build, the orchestrator starts the next PR's cycle. In the ShenYu maintenance log this turned an evening-long serial job into a same-hour batch ([PR #8920](https://github.com/apache/shenyu/pull/8920) and its follow-up validation ran alongside each other).
- **Clean-room CI debugging**: the pinned-semantics failure described above was reproduced and root-caused in a disposable sandbox before pushing, instead of spending push-wait-fail cycles on GitHub.
- **Zero host contamination**: test runs, dependency downloads, and branch pushes all happen inside the microVM; the host never sees a Maven repository or a checked-out branch.
- **Fast, identical setups**: every task boots from the same toolchain snapshot in seconds, which removed the "works on my machine, fails on CI" class of surprises for environment reasons.
- **Trade-off**: sandbox boot adds seconds per task compared to a local worktree, and the toolchain snapshot has to be refreshed occasionally as the project's build requirements evolve. For maintenance workloads that run many short, isolated tasks, this overhead is negligible next to the Maven build time itself.

## References

- The maintenance work this workflow runs: [apache/shenyu#8920](https://github.com/apache/shenyu/pull/8920) (namespace-scoped selector delete, revived from [#7001](https://github.com/apache/shenyu/pull/7001))
- The pinned-behavior discovery that motivated clean-room reproduction: [apache/shenyu#8737](https://github.com/apache/shenyu/pull/8737)
- Cube Sandbox SDK lifecycle and snapshot APIs: [Lifecycle](../lifecycle.md), [Snapshot, Rollback & Clone](../snapshot-rollback-clone.md), [E2B compatibility](../e2b-compatibility.md)
- Quick start for provisioning a Cube node: [Quick Start](../quickstart.md)
