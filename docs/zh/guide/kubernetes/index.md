# Kubernetes 部署

在已有 Kubernetes 集群上，用 Helm Chart 安装 CubeSandbox（控制面 + 计算面）。

::: tip 和「一键脚本」部署的区别
这是 **K8s 原生路径**：组件跑在集群里，由 Helm 管理。若只有单台物理机、不打算用 K8s，请改看[裸金属 / 物理机部署](../bare-metal-deploy.md)或[快速开始](../quickstart.md)。
:::

::: warning Preview 版本警告
当前版本的 K8s 部署是**预览版本**，已知问题：

1. 计算节点资源紧张时，Pod 可能被 K8s 控制面错误驱逐，导致沙箱中断。该问题正在解决中。
2. 计算节点升级会重建 `cube-node` Big Pod，导致该节点存量沙箱短暂暂停且既有网络连接断开。生产环境升级计算节点**推荐采用分批蓝绿 / 灰度滚动升级**（已有节点分批隔离、升级与验证），详见[升级文档](./upgrade.md)。
3. 如启用 `cubeNode.hostNetwork: true`，宿主机网络可能与您的 CNI / Pod Security Admission（如 Cilium eBPF、`restricted` PSA）冲突。请先在非生产集群测试，详见[安装 · cube-node 网络与 Pod 重建](./install.md#_8-3-cube-node-网络与-pod-重建)。

**上述问题将在后续版本逐步得到解决。欢迎试用 K8s 部署方式，通过 Issue 反馈问题与建议。**
:::

## 文档导航

| 文档 | 内容 |
| --- | --- |
| [Helm 安装](./install.md) | 从集群就绪到验证的完整步骤（推荐主路径） |
| [架构说明](./architecture.md) | Chart 组件分层、计算面 StatefulSet 与节点准备 DaemonSet、启动顺序与数据流 |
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

控制面为原生 Deployment，计算面 `cube-node` 为 Operator 管理的每节点 StatefulSet（节点准备与产物安装为原生 DaemonSet）；安装只需标准 Kubernetes / Helm。

## 已测试环境

当前已在腾讯云 TKE、Kubernetes 与 K3s 上完成验证。其中腾讯云 TKE 使用 VPC-CNI 作为网络插件，另外两个环境使用 Flannel。

| 环境 | 网络插件 |
| --- | --- |
| 腾讯云 TKE | VPC-CNI |
| Kubernetes | Flannel |
| K3s | Flannel |


下一步 → [Helm 安装](./install.md)
