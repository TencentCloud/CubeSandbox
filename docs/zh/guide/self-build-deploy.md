# 本地构建部署

> 如果你希望跳过本地构建，直接开始体验，请参阅[快速开始](./quickstart.md)。

本指南介绍如何从源码构建 Cube Sandbox 发布包并在单台裸金属服务器上完成部署。本地构建部署适用于**评估体验、开发测试**场景，也是需要自定义组件或扩展计算节点时的起点。

部署完成后，你将获得一个完整可用的 Cube Sandbox 实例：

- E2B 兼容 REST API 监听在 `3000` 端口
- CubeMaster、Cubelet、CubeShim 作为宿主机进程运行；network runtime 已内置在 Cubelet 中
- MySQL 和 Redis 通过 Docker Compose 管理
- CubeProxy 提供 TLS（mkcert）和 CoreDNS 域名路由（`cube.app`）

## 前置条件

### 硬件要求

- **物理机或裸金属服务器**（不支持嵌套虚拟化）
- **x86_64** 或 **aarch64**（ARM64）架构
- **已启用 KVM** — 通过 `ls /dev/kvm` 验证
- 推荐配置：8 核以上 CPU、16 GB 以上内存

### 软件要求（目标机）

| 要求 | 说明 |
|------|------|
| Linux | 内核版本 ≥ 5.4（`uname -r`），推荐 OpenCloudOS 9 或 Ubuntu 22.04+ |
| Docker | 已安装并正常运行 |
| root 权限 | `install.sh` 需要 root 执行 |
| DNS 路由 | `systemd-resolved`（推荐）或 `NetworkManager + dnsmasq` |
| `tar`、`ss`、`grep`、`sed`、`awk` | 安装脚本依赖 |

### 软件要求（构建机）

| 要求 | 说明 |
|------|------|
| Docker | 用于运行 builder 容器 |
| `make` | 用于构建 builder 镜像 |
| `tar`、`python3`、`truncate`、`ldd`、`mkfs.ext4` | Guest 镜像生成和打包所需 |

::: tip 架构说明
发布包按构建机的架构**原生构建**，组件不做交叉编译。请在与目标主机**相同架构**的机器上构建（`x86_64` 构建机产出 `x86_64` 发布包，`aarch64` 构建机产出 `aarch64` 发布包）。构建工具链会自动检测宿主机架构（通过 `uname -m`）；仅当需要覆盖检测结果时才设置 `TARGET_ARCH`。
:::

> 构建机和目标机可以是同一台物理机。

### 网络要求

- 需要联网拉取 `mysql:8.0` 和 `redis:7-alpine` Docker 镜像。
- `mkcert` 二进制文件已内置在发布包中，安装时若系统尚未安装 `mkcert`，会自动从包内复制到 `/usr/local/bin/mkcert`，无需联网下载。
- S3 Volume 插件是内置 S3 客户端的静态 Go 二进制，打包时从 `examples/volume/s3` 编译。控制节点无需任何 S3 命令行工具；挂载 Volume 的节点仍需 `s3fs`。可用 `ONE_CLICK_VOLUME_S3_BIN` 指定预编译二进制。
- CubeProxy 镜像构建使用 Alpine 和 PyPI 软件源（可配置）。

## 第一步：构建部署包

以下步骤在**构建机**上执行。

### 1.1 准备内核文件

将编译好的 `vmlinux` 内核文件放入指定目录，两种方式：

**方式 A —— 下载预编译内核（推荐）**

Guest 内核已发布在专属的 `kernel-release-*` Release 上，无需自行编译：

```bash
# 普通（裸金属/KVM）guest 内核 —— 按目标架构选择
wget -O deploy/one-click/assets/kernel-artifacts/vmlinux \
  "https://cnb.cool/CubeSandbox/CubeSandbox/-/releases/download/kernel-release-260812-1/vmlinux-amd64"
# （aarch64 使用 vmlinux-arm64）

# 若目标主机以 PVM 方式部署，另需下载 PVM guest 内核
wget -O deploy/one-click/assets/kernel-artifacts/vmlinux-pvm \
  "https://cnb.cool/CubeSandbox/CubeSandbox/-/releases/download/kernel-release-260812-1/vmlinux-pvm-amd64"
```

上面的 tag 仅为示例 —— 最新 tag、CNB 镜像及完整资产列表见[下载与 Release 说明](./downloads.md)。

**方式 B —— 自行编译 `vmlinux`**

```bash
cp /path/to/vmlinux deploy/one-click/assets/kernel-artifacts/
```

默认文件名为 `vmlinux`。可通过环境变量 `ONE_CLICK_CUBE_KERNEL_VMLINUX` 覆盖路径。

> **架构说明 —— `vmlinux` 是通用名称。** 在 **x86_64** 上，客户机内核确实是原始的
> ELF `vmlinux`。在 **aarch64** 上，客户机内核是 `make arch/arm64/boot/Image`
> 产出的 PE/COFF 格式 boot Image——发布资产 `vmlinux-arm64` 就是以历史名称
> `vmlinux` 发布的该 Image，VMM 通过其 PE loader 加载。原始 ELF `vmlinux`
> （内核构建树里未剥离的链接器输出）无法在 aarch64 上启动，会在 VM 启动时
> 被拒绝并报出指明文件与本要求的错误。获取正确产物的最简单方式是使用仓库内
> 的辅助目标，它会为两种架构构建正确的镜像并以 `vmlinux` 名称安装：
>
> ```bash
> # 本机架构构建；交叉构建加 KERNEL_TARGET_ARCH=aarch64
> make guest-kernel KERNEL_SRC=/path/to/linux KERNEL_TARGET_ARCH=aarch64
> ```

### 1.2 执行构建

如需覆盖构建选项，先复制构建环境模板，然后在仓库根目录执行：

```bash
cd CubeSandbox
cp deploy/one-click/build.env.example deploy/one-click/build.env
./deploy/one-click/build-release-bundle-builder.sh
```

该脚本会：

1. 构建或复用 `cube-sandbox-builder` Docker 镜像
2. 在 builder 容器内编译所有组件（CubeMaster、Cubelet、cube-api、cube-agent、CubeShim、cube-runtime）
3. 在宿主机上构建 Guest VM 镜像
4. 将所有产物打包为发布包

### 1.3 获取构建产物

构建成功后，发布包位于：

```
deploy/one-click/dist/cube-sandbox-one-click-<version>.tar.gz
```

其中 `<version>` 取自当前 Git commit ID。

发布包包含：

- 所有编译后的二进制文件（cubemaster、cubelet、cube-api、containerd-shim-cube-rs、cube-runtime）
- Guest VM 镜像（`cube-guest-image-cpu.img`）
- 内核包（`cube-kernel-scf.zip`）
- CubeProxy 和 CoreDNS 的 Docker Compose 模板
- MySQL/Redis 的 Docker Compose 模板
- S3 Volume 插件二进制（`{CubeMaster,Cubelet}/plugin/cube-volume-s3`），供 Volume 创建/销毁与挂载/卸载使用
- 安装脚本（`install.sh`、`install-compute.sh`、`down.sh`、`smoke.sh`）
- 环境变量模板（`env.example`）

## 第二步：部署到目标机

### 2.1 上传并解压

将发布包上传到目标机并解压：

```bash
tar -xzf cube-sandbox-one-click-<version>.tar.gz
cd cube-sandbox-one-click-<version>
```

### 2.2 配置环境变量

```bash
cp env.example .env
```

大多数变量均有适用于单机部署的默认值。安装脚本会自动从 `eth0` 探测节点 IP。如果你的主网卡名称不同，或需要指定特定 IP，可在 `.env` 中显式设置：

```bash
CUBE_SANDBOX_NODE_IP=<你的节点IP>
```

完整参数说明请参阅下方[配置参考](#配置参考)。

### 2.3 执行安装

#### 控制节点

```bash
sudo ./install.sh
```

安装脚本会依次执行：

1. 可选配置 Docker 镜像加速（如 `ONE_CLICK_ENABLE_TENCENT_DOCKER_MIRROR=1`）
2. 解压沙箱包到固定安装根 `/usr/local/services/cubetoolbox`
3. 创建日志和数据目录
4. 将 CubeShim 二进制文件软链接到 `/usr/local/bin/`
5. 安装内置的 `mkcert`（若系统尚无此命令），为 `cube.app` 域名生成 TLS 证书
6. 通过 Docker Compose 启动 MySQL 和 Redis
7. 构建并启动 CubeProxy 容器
8. 启动 CoreDNS 容器，配置宿主机 DNS 路由（`cube.app`）
9. 启动宿主机进程：cubemaster、cube-api、cubelet
10. 执行健康检查（如 `ONE_CLICK_RUN_QUICKCHECK=1`）

安装完成后，安装器会把 `cubemastercli` 和 `cubecli` 软链接到 `/usr/local/bin`。

#### 添加计算节点（多机集群）

如果需要扩展到多台机器，可以添加计算节点并注册到本控制节点。完整操作请参阅[多机集群部署](./multi-node-deploy.md)指南。

## 验证部署

### 健康检查

```bash
sudo ./smoke.sh
```

该命令运行 `quickcheck.sh`，验证 `cube-api /health` 端点是否正常响应。

计算节点的健康检查请参阅[多机集群部署 — 验证部署](./multi-node-deploy.md#验证部署)。

### 使用 E2B SDK 测试

在客户端机器上设置以下环境变量：

```bash
export CUBE_TEMPLATE_ID=<你的模板ID>
export E2B_API_URL=http://<目标机IP>:3000
export E2B_API_KEY=e2b_000000
export SSL_CERT_FILE=/root/.local/share/mkcert/rootCA.pem
```

| 变量 | 说明 |
|------|------|
| `CUBE_TEMPLATE_ID` | 沙箱模板 ID，所有示例均需要 |
| `E2B_API_URL` | Cube API 地址，不设置会请求 E2B 官方云服务 |
| `E2B_API_KEY` | SDK 强制非空校验，本地部署填任意字符串即可 |
| `SSL_CERT_FILE` | mkcert 签发的 CA 根证书路径，HTTPS 连接需要 |

**执行代码**

```python
import os
from e2b_code_interpreter import Sandbox

template_id = os.environ["CUBE_TEMPLATE_ID"]

with Sandbox.create(template=template_id) as sandbox:
    result = sandbox.run_code("print('Hello from Cube Sandbox!')")
    print(result)
```

**执行 Shell 命令**

```python
import os
from e2b_code_interpreter import Sandbox

template_id = os.environ["CUBE_TEMPLATE_ID"]

with Sandbox.create(template=template_id) as sandbox:
    result = sandbox.commands.run("echo hello cube")
    print(result.stdout)
```

**读取沙箱内文件**

```python
import os
from e2b_code_interpreter import Sandbox

template_id = os.environ["CUBE_TEMPLATE_ID"]

with Sandbox.create(template=template_id) as sandbox:
    content = sandbox.files.read("/etc/hosts")
    print(content)
```

更多示例可查看仓库中的 `CubeAPI/examples/` 目录。

## 常用操作

### 停止所有服务

```bash
sudo ./down.sh
```

该命令会停止所有宿主机进程（cubelet、cubemaster、cube-api）、Docker 容器（CubeProxy、CoreDNS、MySQL、Redis），并回滚 `cube.app` 的 DNS 路由配置。

### 卸载

完整卸载会删除 CubeSandbox 服务、容器、数据卷、网络配置、运行数据和日志，已有模板、沙箱及快照数据也会被删除。执行前请先备份需要保留的数据。

```bash
sudo /usr/local/services/cubetoolbox/scripts/one-click/uninstall.sh
sudo /usr/local/services/cubetoolbox/scripts/one-click/uninstall.sh check
```

确认检查通过且不再需要卸载脚本和安装包后，最后手动删除保留的工具目录：

```bash
sudo rm -rf /usr/local/services/cubetoolbox
```

> 该卸载脚本不会删除 Cube 相关的 Docker 镜像，如果需要删除，可以根据脚本提示手动删除。

### 升级或重新安装

机器上已有 CubeSandbox 时，再次运行 `install.sh` 默认执行**保留配置的升级**，不会
覆盖已有配置。交互式运行会先询问是否升级（默认升级，输入 `n` 则改为整机重装）；
脚本、CI 等非交互运行会直接升级。要丢弃现有配置并整机重装，请显式加上
`--mode=install`。

### 查看日志

| 组件 | 日志路径 |
|------|----------|
| cube-api | `/data/log/CubeAPI/` |
| CubeMaster | `/data/log/CubeMaster/` |
| Cubelet | `/data/log/Cubelet/` |
| CubeShim | `/data/log/CubeShim/` |
| Hypervisor (VMM) | `/data/log/CubeVmm/` |
| CubeProxy | `/data/log/cube-proxy/` |
| 运行时 PID 文件 | `/var/run/cube-sandbox-one-click/` |
| 进程标准输出/错误 | `/var/log/cube-sandbox-one-click/` |

## 配置参考

安装时配置通过从 `env.example` 复制的 `.env` 文件管理。构建时选项位于构建机上的 `build.env`（从 `build.env.example` 复制）。

### 构建时选项

将 `deploy/one-click/build.env.example` 复制为 `deploy/one-click/build.env`，在其中设置覆盖项（也可在 shell 中 export）。

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `BUILDER_IMAGE` | `cube-sandbox-builder:latest` | 编译使用的 Docker 镜像 |
| `ONE_CLICK_CUBEMASTER_BUILD_MODE` | `local` | CubeMaster 构建模式（`local` = 从源码编译） |
| `ONE_CLICK_CUBELET_BUILD_MODE` | `local` | Cubelet 构建模式 |
| `ONE_CLICK_CUBE_API_BUILD_MODE` | `local` | cube-api 构建模式 |
| `ONE_CLICK_CUBE_AGENT_BUILD_MODE` | `local` | cube-agent 构建模式 |
| `ONE_CLICK_CUBE_INIT_BUILD_MODE` | `local` | cube-init 构建模式 |
| `ONE_CLICK_CUBE_SHIM_BUILD_MODE` | `local` | CubeShim 构建模式 |
| `ONE_CLICK_CUBE_KERNEL_VMLINUX` | `assets/kernel-artifacts/vmlinux` | vmlinux 内核文件路径 |

也可以指定预编译二进制文件来跳过编译：

| 变量 | 说明 |
|------|------|
| `ONE_CLICK_CUBEMASTER_BIN` | 预编译 cubemaster 路径 |
| `ONE_CLICK_CUBEMASTERCLI_BIN` | 预编译 cubemastercli 路径 |
| `ONE_CLICK_TEMPLATECENTER_BIN` | 预编译 templatecenter 路径 |
| `ONE_CLICK_CUBELET_BIN` | 预编译 cubelet 路径 |
| `ONE_CLICK_CUBECLI_BIN` | 预编译 cubecli 路径 |
| `ONE_CLICK_CUBE_API_BIN` | 预编译 cube-api 路径 |
| `ONE_CLICK_CUBE_AGENT_BIN` | 预编译 cube-agent 路径（打入 cube-agent.ext4） |
| `ONE_CLICK_CUBE_INIT_BIN` | 预编译 cube-init 路径（注入 guest `/sbin/init`） |
| `ONE_CLICK_CUBESHIM_BIN` | 预编译 containerd-shim-cube-rs 路径 |
| `ONE_CLICK_CUBE_RUNTIME_BIN` | 预编译 cube-runtime 路径 |
| `ONE_CLICK_MKCERT_BIN` | 构建时自定义 mkcert 二进制路径（默认：内置 `assets/bin/mkcert`） |
| `ONE_CLICK_VOLUME_S3_BUILD_MODE` | S3 Volume 插件的构建模式（默认 `local`） |
| `ONE_CLICK_VOLUME_S3_BIN` | 覆盖为预编译的 `cube-volume-s3`；设置后打包阶段不再编译 |

构建性能选项（均为可选）：

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `ONE_CLICK_BUILD_JOBS` | auto | 组件构建并发轨道数上限。auto = CPU 核数与 可用内存/3GiB 取较小值（在容器中构建时，可用内存会考虑 cgroup 限制）。设为 `1` 表示完全串行构建，设为较大值可取消上限。 |
| `ONE_CLICK_DISABLE_PIGZ` | 空 | 设为 `1` 时，打包使用可移植的单线程 `gzip` 而非 `pigz`（并行 gzip），适用于希望使用一致的单一压缩工具、而非 pigz 并行分块格式的场景。 |
| `ONE_CLICK_SEQUENTIAL_WEB_BUILD` | 空 | 设为 `1` 时，串行构建 WebUI，而不与 Guest 镜像构建并行重叠。 |
| `CUBE_BUILD_TIME` | HEAD 提交日期（UTC） | 嵌入二进制并记录到 `release-manifest.json` / `VERSION.txt` 的 `built_at` 的构建时间戳。默认取 HEAD 提交日期，使同一提交上的重复构建字节一致并复用增量缓存；可覆盖为字面时间戳（如 `2026-01-01T00:00:00Z`）以使用真实构建时钟。 |

### 目标机选项

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `ONE_CLICK_DEPLOY_ROLE` | `control` | 部署角色：`control` 为单机部署（默认）。计算节点请参阅[多机集群部署](./multi-node-deploy.md) |
| `ONE_CLICK_CONTROL_PLANE_IP` | 空 | 仅计算节点模式使用。详见[多机集群部署 — 配置环境变量](./multi-node-deploy.md#第二步配置环境变量) |
| `ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR` | 空 | 仅计算节点模式使用。Cubelet 向 CubeOps注册，端口 3010。详见[多机集群部署 — 配置环境变量](./multi-node-deploy.md#第二步配置环境变量) |
| `CUBE_SANDBOX_NODE_IP` | 自动从 `eth0` 探测 | 节点主网卡 IP 地址。未设置时自动探测；若网卡名称不同请显式指定。 |
| `CUBE_SANDBOX_NETWORK_CIDR` | `192.168.0.0/18` | cubevs 本地网络 CIDR，用于沙箱 IP 分配。格式为 IPv4 CIDR（如 `10.100.0.0/18`），掩码范围 /16~/24。若与宿主机网卡、路由或 DNS 解析器地址冲突，安装前置检测会直接中止安装。未设置时使用固定默认值。 |
| `CUBE_SANDBOX_NETWORK_CIDR_SKIP_CONFLICT_CHECK` | `0` | 设为 `1` 可跳过默认或自定义沙箱 CIDR 的冲突检测（不推荐）。 |
| `CUBE_SANDBOX_DNS_SERVERS` | 新安装用安装包默认值，升级保留原配置 | 本节点的沙箱默认 DNS，多个 IP 用逗号分隔，例如 `10.0.0.53,10.0.0.54`。使用默认值时请省略此变量，不要留空。 |
| `CUBELET_GLOBAL_EGRESS_DENY_ENABLED` | `false` | 本计算节点是否执行集群全局黑名单（写入 Cubelet `common.global_egress_deny_enabled`，不影响白名单）。升级时若未显式设置，保留当前 `conf.yaml` 中的运行值。 |
| `CUBE_OPS_GLOBAL_EGRESS_INITIAL_DENY_OUT` | 空 | 留空使用 14 个内置 IPv4 网段，`[]` 表示空列表，逗号分隔的 IPv4 CIDR 列表替换默认值。 |
| `CUBE_OPS_GLOBAL_EGRESS_INITIAL_ALLOW_OUT` | 空 | 额外放行项，用逗号分隔，例如 `10.0.0.123:123:udp,10.0.0.80:443:tcp`。留空表示不额外放行，仍会合并平台 IPv4 DNS（TCP/UDP 53）。 |
| `ONE_CLICK_RUN_QUICKCHECK` | `1` | 安装后是否执行健康检查 |
| `ONE_CLICK_RUNTIME_DIR` | `/var/run/cube-sandbox-one-click` | PID 和运行时文件目录 |
| `ONE_CLICK_LOG_DIR` | `/var/log/cube-sandbox-one-click` | 进程标准输出/错误日志目录 |

两个 `CUBE_OPS_GLOBAL_EGRESS_*` 参数仅供控制节点[首次初始化全局策略](./network-policy.md#首次初始化与升级)使用，不会覆盖数据库中的已有策略；各计算节点的 DNS 不会自动汇总。已有策略请通过 CLI 或 API 更新，[更换平台 DNS](./network-policy.md#更换平台-dns) 前先放行新旧地址。节点黑名单开关由各计算节点的 `CUBELET_GLOBAL_EGRESS_DENY_ENABLED`（或直接热改 `Cubelet/dynamicconf/conf.yaml` 的 `common.global_egress_deny_enabled`）按节点控制。

### 数据库与缓存

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `CUBE_SANDBOX_MYSQL_CONTAINER` | `cube-sandbox-mysql` | MySQL 容器名 |
| `CUBE_SANDBOX_REDIS_CONTAINER` | `cube-sandbox-redis` | Redis 容器名 |
| `CUBE_SANDBOX_MYSQL_PORT` | `3306` | MySQL 端口 |
| `CUBE_SANDBOX_REDIS_PORT` | `6379` | Redis 端口 |
| `CUBE_SANDBOX_MYSQL_ROOT_PASSWORD` | `cube_root` | MySQL root 密码 |
| `CUBE_SANDBOX_MYSQL_DB` | `cube_mvp` | MySQL 数据库名 |
| `CUBE_SANDBOX_MYSQL_USER` | `cube` | MySQL 用户名 |
| `CUBE_SANDBOX_MYSQL_PASSWORD` | `cube_pass` | MySQL 用户密码 |
| `CUBE_SANDBOX_REDIS_PASSWORD` | `ceuhvu123` | Redis 密码 |

### CubeProxy 与 DNS

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `CUBE_PROXY_ENABLE` | `1` | 启用 CubeProxy（一键部署必须为 `1`） |
| `CUBE_PROXY_HTTPS_PORT` | `443` | CubeProxy HTTPS 监听端口 |
| `CUBE_PROXY_HTTP_PORT` | `80` | CubeProxy HTTP 监听端口；systemd 启动后 TCP listener 检查跟随该端口 |
| `CUBE_PROXY_GRPC_PORT` | `9090` | CubeProxy 明文 gRPC（HTTP/2）监听端口 |
| `CUBE_EGRESS_ADMIN_PORT` | `9091` | CubeEgress 本机 admin API 端口（策略推送）；install.sh 会同步改写 Cubelet `cube_egress_admin_url` |
| `CUBE_PROXY_DNS_ENABLE` | `1` | 启用 CoreDNS（一键部署必须为 `1`） |
| `CUBE_PROXY_DNS_ANSWER_IP` | `${CUBE_SANDBOX_NODE_IP}` | CoreDNS 对 `cube.app` 返回的 IP |
| `CUBE_PROXY_COREDNS_BIND_ADDR` | `127.0.0.54` | CoreDNS 绑定地址 |

### 进程监听地址

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `CUBEMASTER_ADDR` | `127.0.0.1:8089` | CubeMaster 监听地址 |
| `CUBE_API_BIND` | `0.0.0.0:3000` | cube-api 监听地址 |
| `CUBE_API_HEALTH_ADDR` | `127.0.0.1:3000` | cube-api 健康检查地址 |
| `CUBE_API_SANDBOX_DOMAIN` | `cube.app` | 沙箱域名，用于 CubeProxy 路由 |

### Docker 镜像加速（可选）

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `ONE_CLICK_ENABLE_TENCENT_DOCKER_MIRROR` | `1` | 启用腾讯云 Docker 镜像加速 |
| `ONE_CLICK_TENCENT_DOCKER_MIRROR_URL` | `https://mirror.ccs.tencentyun.com` | 镜像加速地址 |

## 安装后目录结构

安装完成后，部署目录位于 `/usr/local/services/cubetoolbox/`：

```
/usr/local/services/cubetoolbox/
├── CubeAPI/bin/cube-api                  # E2B 兼容 API 服务
├── CubeMaster/
│   ├── bin/cubemaster                # 调度编排服务
│   ├── bin/cubemastercli             # 命令行工具
│   └── conf.yaml                     # CubeMaster 配置
├── Cubelet/
│   ├── bin/cubelet                   # 节点管理 Agent
│   ├── bin/cubecli                   # 命令行工具
│   ├── config/                       # Cubelet 配置
│   └── dynamicconf/                  # 动态配置
├── cube-shim/bin/
│   ├── containerd-shim-cube-rs       # containerd shim
│   └── cube-runtime                  # 运行时
├── cube-image/
│   └── cube-guest-image-cpu.img      # Guest VM 镜像
├── cube-kernel-scf/                  # 内核制品
├── cubeproxy/                        # CubeProxy Docker Compose 与配置
├── coredns/                          # CoreDNS Docker Compose
├── support/                          # MySQL/Redis Docker Compose + 内置 mkcert
├── sql/                              # 数据库初始化 SQL
├── scripts/one-click/                # 运行时管理脚本
└── .one-click.env                    # 当前生效的环境配置
```

## 故障排查

### Docker 未安装或未运行

```
Error: required command not found: docker
```

请参照 [Docker 官方文档](https://docs.docker.com/engine/install/) 安装 Docker，并确保守护进程正在运行：

```bash
sudo systemctl start docker
sudo systemctl enable docker
```

### KVM 不可用

如果 `/dev/kvm` 不存在，说明 KVM 未启用。请确认：

- 运行环境为物理机（非虚拟机）
- 内核支持 KVM

```bash
# 检查 KVM 支持
lsmod | grep kvm
```

Intel CPU 需要 `kvm_intel` 模块，AMD CPU 需要 `kvm_amd` 模块。

### DNS 路由失败

安装脚本通过 `systemd-resolved` 或 `NetworkManager + dnsmasq` 配置 `cube.app` 域名的 split DNS。如果两者都不可用，安装将失败。

**解决方法**：在 `/etc/hosts` 或你的 DNS 服务器中手动添加 `*.cube.app` 指向 `CUBE_SANDBOX_NODE_IP` 的记录。

### mkcert 异常

`mkcert` 二进制已内置在发布包中，部署时会自动安装到 `/usr/local/bin/mkcert`。如需使用其他版本，可在执行 `install.sh` 前手动将 `mkcert` 安装到系统 PATH，或在构建时通过 `ONE_CLICK_MKCERT_BIN` 环境变量指定自定义二进制路径。

### MySQL/Redis 容器启动失败

查看 Docker 日志：

```bash
docker logs cube-sandbox-mysql
docker logs cube-sandbox-redis
```

常见原因：
- 端口冲突（3306 或 6379 已被占用）
- 磁盘空间不足
- Docker 守护进程异常

## 已知限制

- 如果 `assets/kernel-artifacts/` 下缺少 `vmlinux`，构建会立即失败。
- 如果构建机的 `mkfs.ext4` 不支持 `-d` 参数，Guest 镜像生成会失败。
- `cube-snapshot/spec.json` 在当前一键发布中不是强制产物，缺失时相关功能会退化为告警而不阻塞启动。
- 目标机如果同时缺少 `systemd-resolved` 和 `NetworkManager`，自动 DNS 配置将无法完成。
