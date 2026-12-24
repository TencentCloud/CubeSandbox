# Content-Rebase 暂停内存档位（P6b）

Pause/Resume 把沙箱的完整客户机内存保存在快照镜像中：`Pause` 把内存卷写出去，下一次
`Resume` 直接从这些字节恢复 VM。反复的 pause/resume 周期会让这条快照链碎片化：每次
resume 都比上一次更慢，而工作负载本身没有任何变化。Content-rebase 暂停内存档位解决的
是碎片化问题；与之互补的完整性机制——内存基线指纹守护——保护被恢复的字节不被篡改或
漂移。

> 该档位作用于 [快照、回滚与克隆](./snapshot-rollback-clone.md) 中描述的 pause/commit
> 内存阶梯，并与 [沙箱内存优化与回收](./memory-reclaim.md) 中的运行期内存机制互补。

---

## 背景

每个 pause/resume 周期都会对上一份内存镜像做 reflink：新的暂停卷是上一个恢复镜像的
写时复制克隆，下一次 resume 映射的正是这个克隆。多个周期之后，克隆的 extent 已严重
碎片化，每次 resume 都要从磁盘冷读越来越多的 extent——第二、第三个周期起，resume
延迟显著增长，而工作负载本身并没有变化。

## 工作原理

暂停内存捕获按阶梯选择基线：

1. 沙箱自己的内存卷（旧版本记录的路径）；
2. **独立的启动祖先**——新档位：开启 content rebase 且后端为 XFS 时，暂停克隆（未
   碎片化的）启动祖先，而不是碎片化的上一个恢复镜像。捕获被标记为
   `content-rebase-v1`：hypervisor 做一次全量内存捕获，把客户机内存与暂存克隆逐页
   对比，只重写有差异的区段；
3. 上一个恢复目录（链路允许时为增量 overlay）。

在线上协议中，暂停配置强制 `snapshot_type=full` 加
`capture_strategy=content-rebase-v1`，因此不理解新字段的旧 shim 仍会覆写每一页——
两种情况下捕获结果都是正确的，区别只在于档位效率是否生效。

## 开启方式

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `CUBE_P6B_PAUSE_REBASE` | 未设置（档位关闭） | 在 Cubelet 节点上设为 `1` 开启 content-rebase 暂停内存档位。仅当存储根位于 XFS **且**钉定的 shim 制品声明了 `update.pause_to_snapshot.content_rebase` 能力时生效；默认 toolbox 路径、旧表与 runtime 覆盖均被拒绝。 |

按节点灰度开启是安全的：该档位只改变暂停从哪个基线克隆；未开启的节点保持原有行为。

## 回退安全

该档位严格尽力而为。任何克隆或校验失败都会像其他不可用基线（卷消失、指纹失配）一样
跳过该档位，阶梯回退到自包含的 sparse-full 目标。`Pause` 本身不会因为 content-rebase
档位而失败。

## 实测效果

在多周期 pause/resume 负载上，每周期 resume 的退化被削减约一半——我们的基准测试中第
2、第 3 周期的 resume 提速 46%–52%，且 resume 延迟不再随周期数累积。
