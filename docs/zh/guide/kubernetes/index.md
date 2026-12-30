# Kubernetes 部署

在已有 Kubernetes 集群上，用 Helm Chart 安装 CubeSandbox（控制面 + 计算面）。

::: tip 和「一键脚本」部署的区别
这是 **K8s 原生路径**：组件跑在集群里，由 Helm 管理。若只有单台物理机、不打算用 K8s，请改看[裸金属 / 物理机部署](../bare-metal-deploy.md)或[快速开始](../quickstart.md)。
:::

::: tip 选型与升级提示
Kubernetes 部署已正式可用。对比全 K8s 与混合部署的取舍，见[生产部署选型指南](../deployment-selection.md)。

- **升级影响**：更新计算节点运行时、Big Pod 模板或存储 Pod 时，默认会暂停并恢复该节点沙箱（既有连接需重连），推荐配合分批灰度升级，见[升级文档](./upgrade.md)。
- **网络模式**：默认推荐使用 Pod 网络（`cubeNode.hostNetwork: false`）；开启 `hostNetwork: true` 前请先在测试集群验证与 CNI / PSA 的兼容性，见[网络与 Pod 重建](./install.md#_8-3-cube-node-网络与-pod-重建)。
:::

## 文档导航

| 文档 | 内容 |
| --- | --- |
| [Helm 安装](./install.md) | 从集群就绪到验证的完整步骤（推荐主路径） |
| [架构说明](./architecture.md) | Chart 组件分层、每节点 StatefulSet、启动顺序与数据流 |
| [升级](./upgrade.md) | 控制面滚动升级；计算节点推荐分批蓝绿 / 灰度滚动升级 |
| [常见问题](./faq.md) | 安装、调度、PVM、Proxy、Egress、升级排障 |

## 安装顺序（必读）

```text
① 集群就绪
    ↓
② 给节点打标签（以及角色污点）
    ↓
③ 准备 values 配置
    ↓
④ helm upgrade --install
    ↓
⑤ 验证
```

控制面使用原生 Deployment。Big Pod 以及启用的节点准备、存储和监控工作负载都由 Operator 按节点管理，每个组件在每个节点上对应一个 StatefulSet。安装只需标准 Kubernetes 和 Helm。

## 已测试环境

当前已在腾讯云 TKE、Kubernetes 与 K3s 上完成验证。其中腾讯云 TKE 使用 VPC-CNI 作为网络插件，另外两个环境使用 Flannel。

| 环境 | 网络插件 |
| --- | --- |
| 腾讯云 TKE | VPC-CNI |
| Kubernetes | Flannel |
| K3s | Flannel |


下一步 → [Helm 安装](./install.md)
