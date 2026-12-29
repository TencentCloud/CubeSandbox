# 生产部署选型指南

CubeSandbox 生产环境主要有两种基于 Kubernetes 的部署方案：**全 K8s 部署**和**混合部署**，二者均已正式可用。

**我们更推荐的生产部署方式是混合部署。**

- **大规模生产部署**建议使用 **[混合部署](#混合部署)**。
- **小集群部署**用 **[全 K8s 部署](#全-k8s-部署)** 比较方便运维。

::: info 非 K8s 或测试环境？
本页只对比上述两种生产 K8s 方案。单机体验或不使用 K8s，请直接查看[快速开始](./quickstart.md)、[PVM 部署](./pvm-deploy.md)、[裸金属部署](./bare-metal-deploy.md)或[多机集群部署](./multi-node-deploy.md)。
:::

## 核心差异对比

| 对比维度 | 全 K8s 部署 | 混合部署 |
| --- | --- | --- |
| **推荐场景** | 小集群部署，运维更方便 | **更推荐的生产部署方式**；大规模生产部署建议使用 |
| **部署架构** | 控制面 + 计算面均在 K8s（Helm） | K8s 控制面 + 物理机 / 虚拟机数据面（systemd） |
| **配置复杂度** | **低**：集中在 Helm `values.yaml` | **较高**：需配置 Service 暴露、网络互通、CA 拉取及宿主机 `.env` |
| **扩容新节点** | **简单**：打标签自动部署 | **繁琐**：逐台执行 `install-compute.sh` 接入 |
| **升级对沙箱的影响** | 默认触发 `pause-resume`：重建 Pod 前**暂停并恢复**节点上全部沙箱（有损：既有连接断开） | 无需暂停沙箱：直接原地重启服务，存量沙箱继续运行、状态无损 |
| **升级速度** | 较慢，受沙箱密度与 pause/resume 耗时影响 | 快，没有全量 pause/resume 开销 |
| **K8s 耦合度** | 需关注 Pod 网络开销或 `hostNetwork` 与 CNI / PSA 兼容性 | 数据面独立于 K8s，无 CNI / PSA / kubelet 驱逐冲突 |

## 全 K8s 部署

**优点**：小集群部署时运维更方便。给机器打上 `cube.tencent.com/cube-node=true` 标签，Operator 就会自动部署并纳管计算节点组件，配置和发布都集中在 Helm 里。

**需要注意的限制**：

- **计算节点升级有损且偏慢**：更新 `cube-node` 运行时镜像、Big Pod 模板或独立存储 Pod 时，会重建 Pod，因此默认触发 `pause-resume`——先暂停该节点上的所有沙箱，重建完成后再恢复。期间既有网络连接会断开、客户端需要重连，沙箱越密耗时越长。生产环境建议用 `nodeRollout` 分批灰度升级。
- **不是每次升级都会暂停沙箱**：只升级控制面（`nodeRollout.enabled=false`）或只升级工具链产物（`shim` / `kernel` / `guest`）不会重建 Big Pod，也不会暂停沙箱。
- **网络模式**：默认保持 Pod 网络（`cubeNode.hostNetwork: false`）。若需开启 `hostNetwork: true`，先在测试集群确认不与 CNI 或 Pod Security Admission 冲突。

## 混合部署

**优点**：这是我们更推荐的生产部署方式，大规模生产部署建议使用混合部署。计算节点直接跑在宿主机（systemd）上，没有 K8s Pod 重建的限制。升级时**不需要暂停或关停存量沙箱**，存量沙箱状态无损、升级速度更快，也彻底避开了特权 Pod、`hostNetwork` 与 CNI / PSA 冲突，以及 kubelet 资源压力驱逐。

**需要注意的限制**：

- **配置项多**：需要自行打通 K8s 控制面 Service 暴露（如内网 LB / NodePort）、Pod 与计算节点间的三层双向互通、CA 证书拉取，以及每台宿主机的 `.env` 与安装脚本。
- **注意服务短暂重启的影响**：升级脚本会原地重启节点服务（重启期间不响应新建/暂停/恢复/销毁请求），其中 `cube-egress` 重启会短暂打断正在进行的 L7 出站连接；若使用 JuiceFS（`jfs`）或 Cubestor `nbd` 模式，存储挂载重启会影响活跃 IO（Cubestor `nvme` 模式内核会自动重连）。如果业务对这些瞬断也敏感，升级前可先用 `cubeopscli node isolate` 停止新调度（注：`isolate` 只拦新调度、不会驱逐已有沙箱），避开高峰期或等存量结束后再升级。

## 下一步

- [Kubernetes 部署](./kubernetes/) — Helm 安装、架构说明、分批灰度升级与 FAQ
- [混合部署](./hybrid-deploy.md) — K8s 控制面 + 物理机 / 虚拟机数据面部署与蓝绿升级
- [节点相关操作](./node-operations.md) — `node isolate`、宕机处置与节点下线的具体语义
