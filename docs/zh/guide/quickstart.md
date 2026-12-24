# 快速开始

四步完成 Cube Sandbox 的完整部署，无需本地构建。

下面的流程会引导你在腾讯云购买一台普通云服务器，通过 PVM 启用 KVM，然后在这台服务器上安装并体验 Cube Sandbox。

⚠️请严格按照文档操作，这样能让你在几分钟内快速体验到CubeSandbox！

::: warning 生产环境注意
如果您计划在生产环境中使用 Cube Sandbox，请参阅[网络加固](./network-hardening.md)指南，在将服务暴露到不可信网络之前完成安全加固。
:::

::: tip 已经有支持 KVM 的服务器？
如果你已经有一台开启了 KVM 的 x86_64 或 aarch64（ARM64）Linux 服务器（物理机或裸金属服务器），可以直接参阅[裸金属 / 物理机部署](./bare-metal-deploy.md)，跳过 PVM 安装步骤。
:::

## 前置条件

- **x86_64** 架构的云服务器（普通云服务器即可，无需 `/dev/kvm`）
- **Linux 内核版本 ≥ 5.4**（`uname -r`）
- 有 **root 权限**
- 可访问互联网（用于下载发布包、拉取 Docker 镜像）
- **一键安装的生命周期配置：** 选择与发布包匹配的 CubeProxy 镜像，在控制主机的 `/etc/cubesandbox/lifecycle` 下准备仅 root 可读的 `cubemaster.env` 和 `cube-proxy.env`（全新单机安装未预置时安装器会自动生成）。路由缓存管理凭据仅由 Proxy 和 Master 持有。格式与权限见相应版本的[一键部署说明](https://github.com/tencentcloud/CubeSandbox/blob/master/deploy/one-click/README_zh.md)。

::: warning ARM64（aarch64）主机
本快速开始通过 **PVM** 在普通云服务器上启用 KVM，而 PVM 宿主机内核**仅支持 x86_64**（发布附件为 `*.x86_64.rpm` / `*_amd64.deb`）。PVM **不支持** ARM64。

在 **aarch64（ARM64）** 上，请使用本身已提供原生 KVM 的机器（物理机 / 裸金属 ARM64 服务器），改为参阅[裸金属 / 物理机部署](./bare-metal-deploy.md)或[本地构建部署](./self-build-deploy.md) —— 两者均支持 aarch64。
:::

### 🖥 受支持的系统

CubeSandbox 二进制文件基于 **Ubuntu 20.04（glibc 2.31）** 构建，**系统 glibc 必须 ≥ 2.31**，否则二进制无法运行。

| 系统 | 状态 | 说明 |
|---|---|---|
| 🏆 **OpenCloudOS 9** | ✅ 推荐 | 最佳兼容性，默认 XFS 文件系统，生产就绪 |
| 🏆 **TencentOS 4** | ✅ 推荐 | 最佳兼容性，默认 XFS 文件系统，生产就绪 |
| Ubuntu（20.04 / 22.04 / 24.04） | ✅ 已测试 | glibc 2.31+ — 可用。需手动[配置 XFS →](https://github.com/TencentCloud/CubeSandbox/issues/311) |
| 其他 RPM 系（CentOS、RHEL 等） | ⚠️ 检查 glibc | glibc 必须 ≥ 2.31，且 `/data/cubelet` 需为 XFS |
| Debian / WSL | ⚠️ 检查 glibc | 同上要求；详见 [XFS FAQ →](https://github.com/TencentCloud/CubeSandbox/issues/311) |

> ℹ️ **为什么需要 XFS？** CubeSandbox 依赖 XFS reflink 实现 Copy-on-Write 快照。Ubuntu / Debian / WSL 默认使用 ext4，你需要将 XFS 文件系统挂载到 `/data/cubelet`。逐步操作指南见 [FAQ #311](https://github.com/TencentCloud/CubeSandbox/issues/311)。

::: warning 💾 磁盘空间
**`/data/cubelet` 至少需要 50 GB** 可用磁盘空间，用于存放沙箱镜像和可写层。如需制作多个模板或自定义镜像，**建议 200 GB 及以上**。
:::

## 第一步：购买云服务器并安装 PVM 内核

### 购买云服务器

在腾讯云购买一台 **x86_64** 架构的云服务器，无特殊要求。

**操作系统推荐选择 OpenCloudOS 9**（RPM 系）。Cube Sandbox 的 PVM 宿主机内核基于 OpenCloudOS 内核构建，选用 OpenCloudOS 9 可获得最佳兼容性，且无需处理发行版差异。Ubuntu / Debian / CentOS 等其他主流发行版同样支持。

| 配置 | CPU | 内存 | 磁盘 |
| --- | --- | --- | --- |
| 功能体验 | ≥ 4 核 | ≥ 8 GB | ≥ 50 GB |
| 推荐 | 32 核 | 64 GB | ≥ 200 GB |

::: warning 以 root 身份执行所有操作
本文档中的所有命令均需在 **root** 用户下执行。请先切换到 root：

```bash
sudo su root
```

:::

### 安装 PVM 宿主机内核

#### 下载内核包

PVM 宿主机内核包发布在专属的 `kernel-release-*` Release 上，请到发布页下载最新的内核主包：

1. 打开 [CubeSandbox Releases 页面](https://cnb.cool/CubeSandbox/CubeSandbox/-/releases)，在过滤框输入 `kernel-release`，打开最新的一个
2. 按你的 Linux 发行版下载**内核主包**：
   - RPM 系：`kernel-*`、`kernel-core-*`、`kernel-modules-*`、`kernel-devel-*`、`kernel-headers-*` 五个包（均为 `*.cubesandbox.oc9.x86_64.rpm`）
   - DEB 系：`linux-image-*opencloudos9.cubesandbox.pvm.host*_amd64.deb`

<small>其余调试与工具包（如 `-debuginfo`、`-dbg`、`perf` 等）无需下载。</small>

#### RPM 系（OpenCloudOS、RHEL、CentOS、TencentOS、Fedora）

安装下载好的内核包：

```bash
# 保留旧内核以便回退，仅替换 kernel-headers；
# 若宿主机已有更高版本内核，--oldpackage 跳过版本号检查。
rpm -ivh --oldpackage kernel-[0-9]*.rpm kernel-core-*.rpm kernel-modules-*.rpm kernel-devel-*.rpm
rpm -Uvh --oldpackage kernel-headers-*.rpm
```

设置 PVM 内核为默认启动项：

```bash
# 查看已安装内核列表，找到 PVM 内核对应的序号
grubby --info=ALL | grep -E "^kernel|^index"

# 将 <index> 替换为上面输出中 PVM 内核对应的数字
grubby --set-default-index=<index>

# 确认设置生效
grubby --default-kernel
```

配置内核启动参数：

```bash
curl -sL https://cnb.cool/CubeSandbox/CubeSandbox/-/git/raw/master/deploy/pvm/grub/host_grub_config.sh | bash
```

#### DEB 系（Ubuntu、Debian）

安装下载好的内核包：

```bash
dpkg -i linux-image-*opencloudos9.cubesandbox.pvm.host*.deb
```

设置 PVM 内核为默认启动项：

```bash
# 查看已安装的内核列表，确认 PVM 内核版本字符串
ls /boot/vmlinuz-*

# 将 GRUB 默认启动项指向 PVM 内核（将下面的内核版本替换为上一步看到的实际版本字符串）
KVER="$(ls /boot/vmlinuz-*opencloudos9.cubesandbox.pvm.host* | sed 's|/boot/vmlinuz-||' | tail -1)"
sed -i "s|^GRUB_DEFAULT=.*|GRUB_DEFAULT=\"Advanced options for Ubuntu>Ubuntu, with Linux ${KVER}\"|" \
  /etc/default/grub
```

配置内核启动参数（脚本内部会调用 `update-grub` 使上述设置生效）：

```bash
curl -sL https://cnb.cool/CubeSandbox/CubeSandbox/-/git/raw/master/deploy/pvm/grub/host_grub_config.sh | bash
```

### 重启并验证

```bash
reboot
```

重启后，确认已进入 PVM 内核并加载 KVM 模块：

```bash
# 确认内核版本
uname -r
# 期望输出包含：cubesandbox
# （RPM 例如 6.6.117-45.20.cubesandbox.oc9.x86_64；DEB 为 *-opencloudos9.cubesandbox.pvm.host*）

# 加载 PVM KVM 模块
modprobe kvm_pvm

# 确认模块已加载
lsmod | grep kvm
# 期望输出中包含 kvm_pvm
```

设置开机自动加载 `kvm_pvm` 模块：

```bash
echo 'kvm_pvm' > /etc/modules-load.d/kvm-pvm.conf
```

::: details 什么是 PVM？（技术原理）
PVM（Pagetable-based Virtual Machine）是一种**基于页表的嵌套虚拟化框架**，构建于 KVM 之上。与传统嵌套虚拟化不同，PVM 不依赖宿主 hypervisor 向 guest 暴露 Intel VT-x / AMD-V 等硬件虚拟化扩展，而是在 guest 内核层通过共享内存区域和影子页表（shadow page table）来完成特权级切换与内存虚拟化，对宿主 hypervisor 完全透明。

腾讯云已在生产环境大规模部署 PVM 实例，可靠性经过充分验证，并将改进成果开源至 [OpenCloudOS 内核](https://gitee.com/OpenCloudOS/OpenCloudOS-Kernel.git)。

完整的 PVM 部署说明请参阅 [PVM 部署](./pvm-deploy.md)。
:::

## 第二步：安装

以 root 身份执行：

```bash
curl -sL https://cnb.cool/CubeSandbox/CubeSandbox/-/git/raw/master/deploy/one-click/online-install.sh | CUBE_PVM_ENABLE=1 MIRROR=cn bash
```

::: tip ARM64（aarch64）主机
安装脚本会自动检测主机架构并下载对应的发布包（x86_64 → `amd64`，aarch64 → `arm64`）。在 ARM64 主机上请去掉 `CUBE_PVM_ENABLE`，同时去掉 `MIRROR=cn`（国内镜像 `latest.json` 暂未提供 `arm64` 包，脚本会拒绝该条目）：PVM 仅支持 x86_64，ARM64 主机需要自带原生 KVM（`/dev/kvm`）的裸机，详见[裸机部署](./bare-metal-deploy.md)。
:::

::: tip 跳过下载前环境检测（Precheck）
在线安装脚本默认会在下载庞大的发布包前对系统环境（操作系统、内存、KVM 支持、`/data/cubelet` 文件系统为 XFS 等）进行轻量前置检测，以防下载大包后因环境不满足而安装失败。
如需在特定测试环境跳过该下载前检测，可通过设置环境变量 `ONE_CLICK_SKIP_PRECHECK=1` 或传递参数 `--skip-precheck` 绕过：
```bash
# 方式 A：通过环境变量绕过
curl -sL https://cnb.cool/CubeSandbox/CubeSandbox/-/git/raw/master/deploy/one-click/online-install.sh | ONE_CLICK_SKIP_PRECHECK=1 CUBE_PVM_ENABLE=1 MIRROR=cn bash

# 方式 B：通过脚本传参绕过
curl -sL https://cnb.cool/CubeSandbox/CubeSandbox/-/git/raw/master/deploy/one-click/online-install.sh | CUBE_PVM_ENABLE=1 MIRROR=cn bash -s -- --skip-precheck
```
⚠️ 注意：跳过前置检测仅影响 `online-install.sh` 的包下载拦截。解压后实际执行部署的 `install.sh` 仍会强制执行最权威的系统条件检测，以确保系统稳定运行。
:::

::: details 安装了哪些组件
- E2B 兼容 REST API 监听在 `3000` 端口
- CubeMaster、内置 network runtime 的 Cubelet、CubeShim 作为宿主机进程运行
- MySQL 和 Redis 通过 Docker Compose 管理
- CubeProxy 提供 TLS（mkcert）和 CoreDNS 域名路由（`cube.app`）
:::


## 第三步：制作模板

安装完成后，使用预构建镜像创建代码解释器模板：

```bash
cubemastercli tpl create-from-image \
  --image cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
  --writable-layer-size 1G \
  --expose-port 49999 \
  --expose-port 49983 \
  --probe 49999
```

> **镜像仓库说明：** 国内优先使用 `cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest`；境外访问推荐使用 `cube-sandbox-int.tencentcloudcr.com/cube-sandbox/sandbox-code:latest`。

::: warning Multi-Arch 镜像支持情况
目前仅 `sandbox-code:latest` 已发布为 **Multi-Arch** 镜像（同时支持 x86_64 与 aarch64/ARM64）。其他托管在 `tencentcloudcr.com` 的 cube 官方镜像仍在陆续更新 Multi-Arch 支持中，可能暂时无法在你的架构上运行。如果需要尚未覆盖架构的镜像，可参阅[从 OCI 镜像制作模板](./tutorials/template-from-image.md)并结合 Docker 的 [Multi-platform builds](https://docs.docker.com/build/building/multi-platform/) 自行构建自定义 Multi-Arch 镜像。
:::

然后，执行下面的这行命令，监控构建进度：

```bash
cubemastercli tpl watch --job-id <job_id>
```

⚠️ 注意：由于镜像比较大，下载、解压、模板制作过程可能比较久，请耐心等待。


等待上述命令结束，模板状态变为 `READY`。

记录输出中的**模板 ID** (`template_id`)，下一步会用到。

完整的模板创建流程和更多参数说明，请参阅[从 OCI 镜像制作模板](./tutorials/template-from-image.md)。

## 第四步：运行第一段 Agent 代码

安装 Python SDK：

::: code-group
```bash [yum (RPM)]
yum install -y python3 python3-pip
```
```bash [apt (DEB)]
apt update && apt install -y python3 python3-pip
```
:::

```bash
pip config set global.index-url https://mirrors.ustc.edu.cn/pypi/simple

pip install e2b-code-interpreter
```

设置环境变量：

```bash
export E2B_API_URL="http://127.0.0.1:3000"
export E2B_API_KEY="e2b_000000"
export CUBE_TEMPLATE_ID="<你的模板ID>"
export SSL_CERT_FILE="/root/.local/share/mkcert/rootCA.pem"
```

| 变量 | 说明 |
|------|------|
| `E2B_API_URL` | 将 E2B SDK 请求指向本地 Cube Sandbox，而非 E2B 官方云服务 |
| `E2B_API_KEY` | SDK 强制非空校验，本地部署填任意字符串即可 |
| `CUBE_TEMPLATE_ID` | 第三步获取的模板 ID |
| `SSL_CERT_FILE` | mkcert 签发的 CA 根证书路径，沙箱 HTTPS 连接需要 |

在隔离沙箱中运行代码：

```python
import os
from e2b_code_interpreter import Sandbox  # 直接使用 E2B SDK！

# CubeSandbox 在底层无缝接管了所有的请求
with Sandbox.create(template=os.environ["CUBE_TEMPLATE_ID"]) as sandbox:
    result = sandbox.run_code("print('Hello from Cube Sandbox, safely isolated!')")
    print(result)
```


更多端到端示例，请参阅[示例项目](./tutorials/examples.md)。

## 卸载

one-click 安装提供完整卸载脚本。卸载会停止并删除 CubeSandbox 服务、容器、数据卷、网络配置、运行数据和日志，已有模板、沙箱及快照数据也会被删除。执行前请先备份需要保留的数据。

```bash
sudo /usr/local/services/cubetoolbox/scripts/one-click/uninstall.sh
```

卸载完成后，可以检查是否仍有 CubeSandbox 残留：

```bash
sudo /usr/local/services/cubetoolbox/scripts/one-click/uninstall.sh check
```

确认检查通过且不再需要卸载脚本和安装包后，最后手动删除保留的工具目录：

```bash
sudo rm -rf /usr/local/services/cubetoolbox
```

> 该卸载脚本不会删除 Cube 相关的 Docker 镜像，如果需要删除，可以根据脚本提示手动删除。

## 下一步

- [入门指南](./getting-started.md) — 从运行一段 Python 代码开始，逐步尝试持久化、联网、快照与恢复
- [从 OCI 镜像制作模板](./tutorials/template-from-image.md) — 自定义沙箱运行环境
- [裸金属 / 物理机部署](./bare-metal-deploy.md) — 已有支持 KVM 的机器直接部署
- [多机集群部署](./multi-node-deploy.md) — 扩展到多台机器
- [HTTPS 证书与域名解析](./https-and-domain.md) — TLS 配置选项
- [鉴权](./authentication.md) — 启用 API 鉴权

## 附录：从源码构建

以上步骤使用的是预构建发布包。如果需要自定义组件、使用特定 commit 或参与开发贡献，可以自行构建发布包。完整说明请参阅[本地构建部署](./self-build-deploy.md)。
