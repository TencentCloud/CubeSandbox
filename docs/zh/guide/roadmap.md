# 路线图

各版本的里程碑、计划任务和当前进度统一维护在
[CubeSandbox 版本迭代计划](https://github.com/orgs/TencentCloud/projects/3/views/1) 中。
本页用于概述中长期方向，最新迭代状态请以 GitHub Project 为准。

---

## 即将上线

### 跨机暂停/恢复性能提升

跨机暂停/恢复已在 v0.7.0 落地，v0.9.0 通过 Cubestor 大幅提升了跨节点恢复效率（详见 [Cubestor 性能基准报告](/zh/blog/posts/2026-12-04-cubesandbox-cubestor-perf-benchmark)）。下一步将继续降低暂停/恢复时延、加快快照传输，使跨节点恢复接近本节点速度。

### E2B API 对齐补齐

补齐 CubeSandbox API 与 E2B 规范之间的剩余差距，目标是实现完整的兼容替代——面向 E2B 开发的 SDK 客户端和工作负载，无需修改即可对接自托管的 CubeSandbox 集群。

### GPU 沙箱

把宿主机 GPU 透传到沙箱，让 Agent / 推理负载能在同一套隔离 VM 模型里使用 CUDA 等加速器，调度侧同时感知 GPU 库存与放置。

### 自动故障切换与在线均衡

v0.9.0 已落地运维手动触发的跨节点驱逐重建（`node evacuate`）、节点重启本地恢复及 Kubernetes 分批灰度升级（`nodeRollout`）。下一步将推进全自动化故障检测与切换策略、亲和/反亲和调度规则、优先级类以及集群在线资源均衡。

### Cubestor 生态与存储分层优化

v0.9.0 推出的 Cubestor 已实现本地 XFS 热读写与共享基线增量同步。下一步将丰富 Cubestor 共享后端插件生态，进一步缩短跨节点快照同步耗时，并引入更精细的存储分级以持续优化延迟与成本。

---

## 如何影响路线图

1. **提 Issue** —— 打上 `enhancement` 标签；特性请求在迭代规划时评审
2. **给现有 Issue 点 👍** —— 反映需求优先级
3. **参与讨论** —— 重要设计在开始编码前先在 Issue 中公开讨论
4. **贡献代码** —— PR 随时欢迎；非简单改动建议先在 Issue 中对齐方案

贡献指南请参见 [CONTRIBUTING.md](https://github.com/TencentCloud/CubeSandbox/blob/master/CONTRIBUTING.md)。
