---
title: "Apache ShenYu：用沙箱维护代理复活停滞的社区 PR"
author: ycf-76
date: 2026-12-10
tags:
  - agent
  - ci
  - e2b-compat
  - snapshot
lang: zh-CN
---

# Apache ShenYu：用沙箱维护代理复活停滞的社区 PR

## 业务背景

[Apache ShenYu](https://github.com/apache/shenyu) 是一个 Java API 网关。和许多 Apache 项目一样，它的开发速度超过了维护者的评审带宽。刚参与维护时，我见到一个熟悉的模式：一些 PR 在技术上已经获得批准，却因为后续 master 上的提交而停滞数月——评审意见没人跟进、评审之后合并的其他 PR 引入了 CI 回归、或者要 rebase 半年来堆积的新代码。

每复活一个停滞的 PR 都要走完一整套流程：rebase 到最新 master、重跑受影响的测试套件、把改动与其他已合并 PR 固定的行为对齐、推送、再等一轮 CI。在笔记本上串行地做这些事——一次只切一个分支——根本撑不起来；而让代理直接在宿主机上跑，就意味着允许自动化在日常工作环境里执行 `mvn`、`git rebase` 和任意测试命令。

本文介绍我们运行这套复活流程的执行层：每个 PR 一个隔离的 microVM，通过 [Cube Sandbox](https://github.com/TencentCloud/CubeSandbox) SDK 编排。

## 核心痛点

- **环境污染**：一台机器上多个 PR 分支，意味着 worktree 反复切换、Maven 配置漂移、上一次测试遗留的进程污染下一次运行。
- **漫长且串行的反馈回路**：跑完一个 PR 的受影响测试要几分钟；四个 PR 排队跑完一晚上就没了。
- **信任边界**：代理需要自主安装依赖、执行任意构建命令、推送分支。放在宿主机上，这些自动化就紧挨着个人文件、SSH 密钥和浏览器会话。
- **可复现性**：最难排查的是只在 CI 上出现的失败——例如 [apache/shenyu#8737](https://github.com/apache/shenyu/pull/8737) 新增的集成测试固定了旧的跨命名空间删除行为，导致我们对 [#6826](https://github.com/apache/shenyu/issues/6826) 的修复本地通过、GitHub CI 失败，直到弄清了被固定的契约。复现它需要一个与 CI 一致的干净环境，而不是"这台笔记本当前恰好装了什么"。
- **工作被打断**：CI 一跑就是一个小时以上，维护会话经常中途搁置，恢复时不应该重头装一遍工具链。

## 基于 CubeSandbox 的方案

编排层就是对着 [`cubesandbox` SDK](https://pypi.org/project/cubesandbox/)（与 E2B SDK 兼容）写的普通 Python 代码，分三层：

```mermaid
flowchart LR
    subgraph host ["宿主机（编排器）"]
        O[维护编排器] --> Q{任务队列}
        Q -->|PR #8920| S1
        Q -->|PR #7450| S2
        Q -->|下一个停滞 PR| S3
    end
    subgraph cubenode ["Cube 节点"]
        S1[Sandbox：克隆、rebase、mvn test]
        S2[Sandbox：克隆、rebase、mvn test]
        S3[Sandbox：克隆、rebase、mvn test]
    end
    S1 -->|surefire 日志、补丁、push| O
    S2 --> O
    S3 --> O
```

- **每个 PR 一个沙箱**：每轮复活流程都从一份快照创建自己的 microVM，里面已经装好工具链——"干净环境"是每次运行的固有属性，而不是靠自觉。
- **快照即基线**：工具链镜像准备一次（JDK 17、Maven、git、GitHub CLI），用 `create_snapshot()` 固化成可复用镜像。每个任务都从同一份快照启动——等价于 CI 的 runner 镜像，但只隔一次 `Sandbox.create()` 调用。
- **用出口策略代替信任**：`allow_internet_access=False` 加上 Maven Central 和 GitHub 的显式白名单，沙箱能拉依赖、能推 fork 分支，仅此而已。
- **把并行用在刀刃上**：相互独立的 PR 在各自的沙箱里同时跑；`clone(n=N)` 还能把一个任务扇出成 N 个变体（比如在不同依赖版本上跑同一套测试）。

执行器的核心：

```python
from cubesandbox import Sandbox

TOOLCHAIN_SNAPSHOT = "snap-java-maven-ci"  # JDK 17 + Maven + git，固化一次

def revive_pr(pr_branch: str, test_targets: str) -> str:
    sandbox = Sandbox.create(
        template=TOOLCHAIN_SNAPSHOT,      # 从固化的工具链快照启动
        timeout=900,                      # CI 等待漫长：空闲超时给足
        metadata={"repo": "apache/shenyu", "pr": pr_branch},
        allow_internet_access=False,
        network={"allow_out": [           # 只放行任务所需的目标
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
        sandbox.kill()  # 或 sandbox.pause()，稍后接着排查
```

长时间的调查用暂停/恢复代替销毁：`sandbox.pause()` 保存完整 VM 状态并释放 CPU 和内存，`Sandbox.connect(sandbox.sandbox_id)` 在维护者回来时原样恢复——第二天再回头看一个偶发测试时正好用得上。

## 效果与收益

- **并行复活**：停滞 PR 并发处理而不是排队；一个沙箱等 Maven 构建时，编排器立刻启动下一个 PR 的流程。在 ShenYu 维护记录里，这把一整晚的串行作业压缩成了一小时内的批次（[PR #8920](https://github.com/apache/shenyu/pull/8920) 和它的后续验证就是并行跑完的）。
- **净室复现 CI 问题**：上文提到的固定语义失败是在一次性沙箱里复现并定位到根因后才推送的，省掉了在 GitHub 上"推送—等待—失败"的循环。
- **宿主机零污染**：测试运行、依赖下载、分支推送全部发生在 microVM 里；宿主机上找不到任何 Maven 仓库或检出的分支。
- **秒级、一致的启动**：每个任务都从同一份工具链快照秒级启动，"本地好好的、CI 上挂了"这类环境原因的意外就此消失。
- **代价**：相比本地 worktree，沙箱启动多花几秒；工具链快照也要随项目构建要求的演进偶尔刷新。对"大量短且相互隔离的任务"型维护负载来说，这点开销相对 Maven 构建本身可以忽略。

## 参考资料

- 本工作流对应的维护实践：[apache/shenyu#8920](https://github.com/apache/shenyu/pull/8920)（命名空间隔离的 selector 删除，接续自 [#7001](https://github.com/apache/shenyu/pull/7001)）
- 推动"净室复现"的固定行为发现：[apache/shenyu#8737](https://github.com/apache/shenyu/pull/8737)
- Cube Sandbox SDK 生命周期与快照 API：[生命周期](../lifecycle.md)、[快照、回滚与克隆](../snapshot-rollback-clone.md)、[E2B 兼容性](../e2b-compatibility.md)
- Cube 节点开通指南：[快速开始](../quickstart.md)
