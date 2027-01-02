# Cube Sandbox One-Click

本目录用于构建并交付 `cube-sandbox` 的单机一键发布包。

## 目录说明

- `build-release-bundle-builder.sh`：推荐入口；先在 builder 镜像中编译 one-click 需要的组件，再在宿主机继续执行发布包打包。
- `build-vm-assets.sh`：构建 `containerd-shim-cube-rs`、`cube-runtime`、含 `cube-init` 的 guest image，以及独立的 `cube-agent.ext4`；并收集 guest kernel。
- `build-guest-image.sh`：构建仅含轻量 `cube-init`（作为 `/sbin/init`）的 guest OS 镜像。
- `build-agent-ext4.sh`：构建独立 `cube-agent/cube-agent.ext4`（+ `version`），供 virtio-pmem1 注入。
- `build-release-bundle.sh`：底层打包入口；消费源码树或 `ONE_CLICK_*_BIN` 预编译产物，组装 `sandbox-package` 并生成最终发布包。
- `config-cube.toml`：one-click 默认 runtime 配置模板。
- `support/`：MySQL/Redis/MinIO 的 `docker compose` 模板，安装后落到 `/usr/local/services/cubetoolbox/support/`；`support/bin/mkcert` 为内置的 mkcert 二进制。
- `cubeproxy/`：`cube proxy` 的 compose 模板、`global.conf` 模板与 CoreDNS 模板。
- `webui/`：Dashboard 的 Nginx 运行时文件，安装后落到 `/usr/local/services/cubetoolbox/webui/`。
- `install.sh`：目标机控制节点安装与启动入口（默认 all-in-one）。
- `install-compute.sh`：目标机计算节点安装入口。
- `down.sh`：停止 one-click 安装的服务与依赖。
- `smoke.sh`：执行基础健康检查。
- `env.example`：目标机环境变量模板。
- `build.env.example`：构建机环境变量模板，用于组装发布包。
- `lib/common.sh`：公共 shell 函数。
- `scripts/one-click/`：systemd 托管部署安装后使用的校验与维护辅助脚本。

## 生命周期安装前提（控制和计算节点）

CubeMaster 管理生命周期变更，Cubelet 观察节点流量，Proxy 直接向 Master 申请唤醒；没有模式开关。控制节点默认按 `MIRROR` 自动选择与当前版本匹配的 Proxy 镜像；如需覆盖（如私仓或严格固定版本），可在控制主机的 `.env` 中设置 `CUBE_SANDBOX_CUBE_PROXY_IMAGE`（建议用镜像摘要）。首次安装或升级前，请按下表配置凭据。systemd 与 pidfile 启动均使用这些文件，安装器不会生成用于兜底的共享令牌。

保留 Proxy 的服务注册和可达的 `CUBE_PROXY_ADMIN_URL`：Master 恢复后仍调用 `/admin/backend_cache/delete` 清理路由。在 `cubemaster.env` 和 `cube-proxy.env` 中配置**同一 `CUBE_PROXY_ADMIN_TOKEN`**。升级时把原有 `CUBE_ADMIN_TOKEN` 迁入这两个角色文件（或在排空期间同时轮换），从共享环境中删除。仅向可信控制面开放管理监听。

先用密钥管理工具在控制主机预置 `/etc/cubesandbox/lifecycle`（root 所有，`0700`），下表中的文件为 root 所有、`0400` 或 `0600` 的普通文件。每行一条字面 `KEY=VALUE`，值外不加引号、无变量展开。令牌用高熵随机值（32–256 位 `[A-Za-z0-9_-]`；建议 32 字节随机数的十六进制表示）。不要将这些文件加入发布包、日志或共享 `.env`，不要输出 `docker compose config` 或容器环境。纯计算节点无需配置生命周期凭据文件。

| 文件 | 放置位置及内容 |
|---|---|
| `cubemaster.env` | 仅控制节点：`CUBE_PROXY_ADMIN_TOKEN=<清缓存令牌>`。 |
| `cube-proxy.env` | 仅控制节点：`CUBE_PROXY_ADMIN_TOKEN=<同一清缓存令牌>`；`CUBE_IDLE_MASTER_ADDR=<固定且可达的 Master 内网 host:port>`，按实际安装的 `CubeMaster/conf.yaml` 中的 `common.http_bind`、`common.http_port` 选择可达地址；同机默认端口示例为 `127.0.0.1:8089`，不带 `http://` 或路径。 |

**切换须停写并排空，不能让两套执行方重叠。** 升级前备份当前配置、沙箱状态和超时策略；阻止新建及对生命周期的写入和数据面唤醒，暂停所有旧 CLM 的新动作，等待已受理的暂停、恢复和删除收尾。核实所有副本、重启策略和进行中操作；未能证明排空就中止。保留原有数据，核对策略已导入、暂停快照和节点绑定一致；未知状态不得启用自动回收。排空后停止并禁用旧单元，移除所有旧容器（含已停止的副本），确认所有副本排空后，升级旧版时仅对本次安装进程传入 `ONE_CLICK_CONFIRM_LIFECYCLE_DRAINED=1`。安装器仅检查本机进程、容器及 systemd；其他主机和编排器需人工核实。确认没有旧执行方重启，验证显式暂停/恢复、已授权的 Proxy 冷唤醒、未授权拒绝及不会误删后，再恢复写流量。

**验证映射端口的入站流量后再开启回收。** 在安静的测试节点上，确认同节点及跨节点访问映射 TCP 端口会推进活动时间，未映射流量和已识别的出站回包不会。宿主机探针若访问映射 TCP 端口也会续期；不需要保活的探针应走其他路径。无需额外打标或安装防火墙规则。

同节点 Proxy 仍可转发到未映射的端口，但只有映射到沙箱端口的 TCP 入站流量会续期。

内部 HTTP 只应允许可信控制/节点网络访问，禁止从沙箱及公网直连；跨不可信网络需加密保护 bearer 凭据。

**回滚：** 再次冻结写入及 Proxy 流量，先禁节点候选、停止新 Wake 和 Master 暂停态扫描，排空此前已受理的操作。核对暂停快照、绑定、超时策略及路由，对切换时最后活动不明的对象保留保守窗口。回退需要在所有节点恢复兼容的上一版程序和配置。仅在新执行方全停且核对成功后，方可恢复旧执行方并放开流量，不支持用环境变量或部分节点重启来回滚。

## 根目录 Makefile Target（Agent 独立 pmem）

在仓库根目录通过统一 builder 镜像构建（如缺少镜像先执行 `make builder-image`）：

```bash
make cube-init          # guest PID1 → _output/bin/cube-init（别名 guest-init）
make agent-ext4         # 独立平面文件 → _output/cube-agent/{cube-agent.ext4,version}
                        # （别名 cube-agent-ext4）
make pmem-assets        # 一次产出 cube-init + agent-ext4
make help               # 查看全部根 target
```

完整 runtime 布局（shim + guest image + agent.ext4 + kernel）请使用 `./build-vm-assets.sh` 或下方的发布包入口。

## 支持的操作系统

- 构建 / 部署执行机：推荐使用 Linux。
- Windows：不支持原生 `cmd.exe` / PowerShell 直接执行。Windows 用户请通过 WSL2（Ubuntu 或其他 Linux 发行版）运行这些 shell 脚本。
- 目标机：one-click 运行时要求 Linux，并依赖 systemd 与 Docker/containerd 能力。

## 构建输入

必须准备的固定 kernel 制品是普通 guest kernel `vmlinux`，也可以额外打包 PVM guest kernel `vmlinux-pvm`：

- `vmlinux`
- `vmlinux-pvm`（可选）

默认放在 `assets/kernel-artifacts/`，也可以通过环境变量覆盖：

```bash
export ONE_CLICK_CUBE_KERNEL_VMLINUX=/abs/path/to/vmlinux
export ONE_CLICK_CUBE_KERNEL_PVM_VMLINUX=/abs/path/to/vmlinux-pvm
```

内核多版本库存（内容寻址）：

- 安装时对 `vmlinux-bm` / `vmlinux-pvm` **分别**按内容 sha256 入库到 `component_versions/cube-kernel-scf/sha256-<12位>/`
- 每个库存目录内：`vmlinux-bm|pvm`、`vmlinux` 软链、`variant`（`bm`/`pvm`）、`version`（`sha256:<64位>`，供 shim 比对）
- `KERNEL_TAG` / `PVM_KERNEL_TAG` **不作为**库存目录名；`release-manifest` 的 `kernel.version` / `pvm_version` 同样记录内容短哈希
- Ensure 从 Master identity 中的 digest 映射到上述短 key

运行时仍然使用 `cube-kernel-scf/vmlinux`。包内保留 `vmlinux-bm`，`vmlinux` 为软链：默认指向 `vmlinux-bm`；目标机安装时设 `CUBE_PVM_ENABLE=1` 则指向 `vmlinux-pvm`。`CUBE_PVM_ENABLE` 是安装器开关：升级时 `CUBE_PVM_ENABLE=0|1 ./install.sh` 或包内 `.env` 出现该 key 即为显式设置（`0` 默认值同样生效），整份 `cp env.example .env` 会把它重置为 `0`。

guest image 不再依赖本地 zip。默认在构建 one-click 发布包时基于 `deploy/guest-image/Dockerfile` 本地生成。常用覆盖参数如下：

```bash
export ONE_CLICK_GUEST_IMAGE_DOCKERFILE=/abs/path/to/cube-sandbox/deploy/guest-image/Dockerfile
# 可选，默认取 Dockerfile 所在目录
export ONE_CLICK_GUEST_IMAGE_CONTEXT_DIR=/abs/path/to/cube-sandbox/deploy/guest-image
# 可选，默认是 cube-sandbox-guest-image:one-click
export ONE_CLICK_GUEST_IMAGE_REF=cube-sandbox-guest-image:one-click
# 可选，默认跟随当前仓库 revision
export ONE_CLICK_GUEST_IMAGE_VERSION=custom-guest-image-version
# 可选；复用已有的 cube-guest-image-*.tar.gz（与 Release / docker 资产同布局）。
# 设置后会跳过本地 docker/mkfs 重建。
export ONE_CLICK_GUEST_IMAGE_TAR=/abs/path/to/cube-guest-image-amd64.tar.gz
```

## 构建发布包

建议先复制构建环境模板：

```bash
cd deploy/one-click
cp build.env.example build.env
```

推荐在宿主机的仓库根目录执行：

```bash
./deploy/one-click/build-release-bundle-builder.sh
```

如果希望发布包里的 `cubemastercli` 内嵌默认 `envd`，请先在构建机准备好 `envd` 二进制文件，然后在推荐的 builder 入口中传入 `ENVD_LOCAL_PATH`：

```bash
ENVD_LOCAL_PATH=/abs/path/to/envd \
./deploy/one-click/build-release-bundle-builder.sh
```

设置该变量后，宿主机 wrapper 会先把文件复制到 `deploy/one-click/.work/envd`，builder 容器再用这个文件构建内嵌 `envd` 的 `cubemastercli`。如果不设置 `ENVD_LOCAL_PATH`，发布包中的 `cubemastercli` 不包含默认 `envd`；运行时若模板构建启用 envd 注入，需要显式传入 `--envd-path`。

这个入口会先：

- 通过根目录 builder 镜像在容器内编译 `cubemaster`、`cubemastercli`、`templatecenter`、`cubelet`、`cubecli`、`cube-api`、`cube-agent`、`containerd-shim-cube-rs`、`cube-runtime`；network runtime 已内置到 `cubelet`，不再构建独立网络运行时二进制
- 在 builder 内对 `CubeMaster`、`CubeTemplateCenter`、`Cubelet` 执行 `go mod download`，首次构建会在线拉取 Go modules，后续复用 builder HOME 下的模块缓存
- 将预编译产物落到 `deploy/one-click/.work/prebuilt/`
- 回到宿主机调用 `build-release-bundle.sh`，构建 WebUI 静态资源，继续 guest image 和最终打包

如果构建机已经具备完整工具链，或者你想手动指定 `ONE_CLICK_*_BIN`，也可以继续直接执行底层入口：

```bash
./deploy/one-click/build-release-bundle.sh
```

无论走推荐入口还是直接执行底层入口，`CubeMaster` / `Cubelet` 都不再依赖仓库内 `vendor/`，而是在构建时通过 Go modules 实时解析依赖。

WebUI 会在最终打包阶段于构建机执行构建，因此构建机需要具备 `npm`。目标机不会构建 WebUI 镜像，而是把发布包里的 `webui/dist` 挂载到标准 nginx 容器中。如果要复用已经构建好的 Dashboard，可设置：

```bash
export ONE_CLICK_WEB_DIST_DIR=/abs/path/to/web/dist
```

### Go Modules 依赖下载

- 首次构建 `CubeMaster`、`Cubelet` 时会执行 `go mod download`
- 构建机需要能访问对应的模块源；如处于内网环境，请提前配置 `GOPROXY`、`GOPRIVATE` 和私有仓库凭据
- 推荐入口会把 builder HOME 持久化到宿主机缓存目录，因此同一台机器上的后续构建通常不会重复全量下载
- `cubelog` 仍然通过仓库内本地模块 `../pkgs/CubeLog` 引用，不走远端下载

成功后会生成：

```bash
deploy/one-click/dist/cube-sandbox-one-click-<version>.tar.gz
```

发布包中会包含：

- `sandbox-package.tar.gz`
- `CubeAPI/bin/cube-api`
- `containerd-shim-cube-rs`、`cube-runtime`
- 本地构建得到的 `cube-image/cube-guest-image-cpu.img`（含 `cube-init` 作为 `/sbin/init`）
- 独立的 `cube-agent/cube-agent.ext4`（+ `cube-agent/version`）
- `cubeproxy/` 目录（compose 模板、global.conf 模板与 nginx 模板）
- `support/` 目录及其 compose 模板
- `webui/` 目录、compose 模板、nginx 配置和已构建的 `web/dist` 静态资源
- 基于 `vmlinux` 现场打包得到的 `cube-kernel-scf.zip`
- 目标机可直接执行的 `install.sh` / `install-compute.sh` / `down.sh` / `smoke.sh`

## 配置映射

one-click 不会在目标机额外创建一层全局 `configs/`，而是直接落到各组件原生配置入口：

- `configs/single-node/cubemaster.yaml` -> `CubeMaster/conf.yaml`
  - `cubelet_conf.default_timeout_insec`: cluster default sandbox idle TTL when the client omits `timeout`; unset or `<= 0` means **no cluster-wide idle timeout** (shipped default `-1`). See [lifecycle — 设计与运维要点](../../docs/zh/guide/lifecycle.md#集群默认空闲超时default_timeout_insec)。
  - `cubelet_conf.default_restart_policy`：客户端未传 `restartPolicy` 时的集群默认重启策略（`OnFailure` / `Never` / `Always`），未配置时默认为 **`OnFailure`**。详见[生命周期 — 进程退出后的自动重启](../../docs/zh/guide/lifecycle.md#四、进程退出后的自动重启)。
- `Cubelet/config/` -> `Cubelet/config/`
- `Cubelet/dynamicconf/` -> `Cubelet/dynamicconf/`
- `CUBE_L7_MARK_{HTTP,HTTPS,MASK}`（环境变量） -> `/etc/cubeegress/l7-marks.conf` —— L7 egress 的 skb->mark 值，由 Cubelet 内置 network runtime 的 eBPF 数据面（负责打标）与 `cube-egress-iptables-init` 的 TPROXY 规则（负责匹配）共用。两侧读取同一文件并各自校验（`HTTP != HTTPS`、取值只能落在 mask 位内）。默认值与覆盖方式见 `env.example`。
- `CubeAPI/bin/cube-api` -> `/usr/local/services/cubetoolbox/CubeAPI/bin/cube-api`
- `support/` -> `/usr/local/services/cubetoolbox/support/`
- `cubeproxy/` -> `/usr/local/services/cubetoolbox/cubeproxy/`
- `webui/` -> `/usr/local/services/cubetoolbox/webui/`

其中 `Cubelet` 从 `dynamicconf/conf.yaml` 读取安装时选定的沙箱 DNS，其内置 network runtime 直接读取 `Cubelet/config/config.toml` 中的网络插件配置；`cube-api` 和 `cubeops` 都从 `.one-click.env` 读环境变量。CubeOps 仓库相关项是 `CUBE_OPS_WAREHOUSE_*`（超时、GitHub/CNB 白名单和 token）以及 `CUBE_OPS_S3_*`；默认复用 Volume 的 MinIO/S3 连接、用独立的 `cube-ops` 桶，不需要额外配置。`CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO` 用于控制全新安装时初始化的集群默认 `paused_resource_release_ratio`（留空为自动模式：开启 `ONE_CLICK_ENABLE_CUBESTOR=1` 或 `ONE_CLICK_ENABLE_JFS=1` 时为 `1`，否则为 `0`；旧版升级默认保持 `0`，可通过 `.env` 或进程环境变量显式覆盖）。一键安装不写 CubeOps YAML。`cube-api` 默认监听 `0.0.0.0:3000` 并转发到本机 `cubemaster`。MySQL/Redis 固定部署到 `/usr/local/services/cubetoolbox/support`，以 Docker 容器运行并由专用 systemd service 管理；`cube proxy` 固定部署到 `/usr/local/services/cubetoolbox/cubeproxy`，运行时拉取预发布的 cube-proxy 镜像，并由 systemd 管理。WebUI 固定部署到 `/usr/local/services/cubetoolbox/webui`，默认监听 `12088`，通过标准 nginx 容器托管发布包里的 `webui/dist`，并通过 Docker `host-gateway` 把 `/cubeapi` 反代到宿主机 CubeAPI；其生命周期同样由 systemd 托管。

若 COS/OBS 端点要求虚拟主机寻址，在 `.env` 中设置
`CUBE_S3_ADDRESSING_STYLE=virtual`。CubeMaster 和 CubeTemplateCenter 使用此共享配置。
若 `CUBE_OPS_S3_ADDRESSING_STYLE` 去掉首尾空白后为空，CubeOps 会继承共享值。
`virtual` 需要支持存储桶子域名的外部 DNS 端点；安装器会在停服务前拒绝内置 MinIO 和 IP 端点。

两个配置项均接受 `auto`、`path` 或 `virtual`，默认不设置。请直接填写模式，
每行写一条 `KEY=VALUE`，可以加 `export`。安装器将已设置的键写入 `.one-click.env`。升级时，
`.env` 优先于安装器进程环境，显式空值会清除旧配置，省略的键保留旧值。
`CUBE_OPS_S3_ADDRESSING_STYLE` 为空时继承共享值。
原有升级合并流程需要 `python3`。仓库仍使用独立的 `cube-ops` 存储桶，
新的寻址方式不作用于 S3 Volume 插件；其连接信息仍来自 `CUBE_S3_*`。

### OpenTelemetry 链路追踪（可选）

链路追踪默认关闭。在 `install.sh` 同级 `.env` 中随可观测栈一并开启，再（重新）执行 `sudo ./install.sh`：

```dotenv
ONE_CLICK_ENABLE_OBSERVABILITY=1
CUBE_TRACES_ENABLED=1
# 可选：对之后新建的沙箱同时采集 cube-agent span
# CUBE_TRACES_GUEST_ENABLED=1
# 可选：按 10% 对新根请求采样，同时保持跨服务父级采样决策一致
# OTEL_TRACES_SAMPLER=parentbased_traceidratio
# OTEL_TRACES_SAMPLER_ARG=0.1
```

- **开箱即用**：自动部署本机 Collector、首节点内置 Tempo 与 Grafana `cubesandbox-traces` 看板。仅在转发外部 OTLP/gRPC 接收端时才需设置 `CUBE_TRACES_OTLP_ENDPOINT`（设置后将跳过部署内置 Tempo）。
- **重启影响**：切换追踪开关会重启一次 CubeAPI、CubeMaster、CubeTemplateCenter、CubeProxy 和 Cubelet。运行中的沙箱不受影响（存量 `CubeShim` 保持旧配置，新建沙箱自动生效）。显式设置的 `OTEL_EXPORTER_OTLP_*` 或 `CUBE_PROXY_OTEL_ENDPOINT` 直连地址不会被覆盖。
- **关闭方式**：在 `.env` 中设置 `CUBE_TRACES_ENABLED=0` 并重跑 `sudo ./install.sh`（请勿用 `cp env.example .env` 覆盖现有 `.env`，否则会重置所有可选开关）。

采样策略、外部后端鉴权、直连导出及 Grafana / TraceQL 检索见[分布式链路追踪](../../docs/zh/guide/tracing.md)；端口与完整环境变量见[可观测性部署指南](../../docs/zh/guide/observability.md)。

## 目标机安装

把 `cube-sandbox-one-click-<version>.tar.gz` 拷到目标机后：

```bash
tar -xzf cube-sandbox-one-click-<version>.tar.gz
cd cube-sandbox-one-click-<version>
cp env.example .env
sudo ./install.sh
```

### 升级与组件配置文件

在已有环境上执行升级（`--mode=upgrade`，或检测到已有安装时的默认 `auto` 模式）时，配置文件分两类处理：

- **自动保留**：`.one-click.env`（与包内 `.env` 合并）、`Cubelet/dynamicconf/conf.yaml`（网络与宿主机配置）以及 Volume 插件配置。
- **用新包替换**：`CubeMaster/conf.yaml`、`CubeTemplateCenter/conf.yaml`、`Cubelet/config/config.toml`，以及 `coredns/Corefile.template` 等其他静态模板。这些文件中的手工修改不会自动合并（`CubeMaster/conf.yaml` 中的 `extra_conf.enable_host_mount` 除外）。

替换前，安装器会自动把旧文件备份到 `/usr/local/services/cubetoolbox/.backup/upgrade-<时间戳>/`。

针对三个主要组件配置（`CubeMaster/conf.yaml`、`CubeTemplateCenter/conf.yaml`、`Cubelet/config/config.toml`），安装器会在停服前检查是否相对上次安装有过改动：

- **检测到本地修改时**：升级会默认暂停，避免静默覆盖。可先按错误提示中的 `diff` 命令查看具体改动，确认可以覆盖后再传入 `ONE_CLICK_CONFIRM_CONFIG_RESET=1` 继续执行：

  ```bash
  sudo env ONE_CLICK_CONFIRM_CONFIG_RESET=1 ./install.sh --mode=upgrade
  ```

  升级完成后，可对照备份目录中的 `config-changes.diff` 重新应用改动（或从备份拷回原文件），再重启对应服务。

- **从旧版本首次升级**：由于还没有历史配置快照，安装器会提示无法判断是否做过手工修改，但仍会先备份旧文件再继续升级。

其他静态模板（如 `coredns/Corefile.template`）目前不会在升级前拦截检测；如曾手工修改，升级后请自行重新应用。

### 在线安装与可选组件开关

`online-install.sh` 只是 one-click 发布包的下载入口：完成下载、解压后仍会执行包内同一份
`install.sh`，因此它不是独立的部署形态。管道安装时推荐通过进程环境传递可选组件开关，
与内置 MinIO 的方式保持一致：

```bash
# 控制节点：MinIO 保持默认开启，同时开启完整可观测性栈
curl -fsSL https://raw.githubusercontent.com/tencentcloud/CubeSandbox/master/deploy/one-click/online-install.sh \
  | sudo env \
      CUBE_SANDBOX_MINIO_ENABLED=1 \
      ONE_CLICK_ENABLE_OBSERVABILITY=1 \
      bash

# 计算节点：不会安装 MinIO；仅安装 OTel Collector 并推送到控制面
curl -fsSL https://raw.githubusercontent.com/tencentcloud/CubeSandbox/master/deploy/one-click/online-install.sh \
  | sudo env \
      ONE_CLICK_DEPLOY_ROLE=compute \
      ONE_CLICK_CONTROL_PLANE_IP=10.0.0.10 \
      ONE_CLICK_ENABLE_OBSERVABILITY=1 \
      bash
```

`CUBE_SANDBOX_MINIO_ENABLED` 与 `ONE_CLICK_ENABLE_OBSERVABILITY` 都是期望状态开关，
会写入 `.one-click.env` 并在升级时继续生效。监控后端地址
`CUBE_METRICS_OTLP_HTTP_ENDPOINT` / `CUBE_LOGS_OTLP_HTTP_ENDPOINT` /
`CUBE_LOGS_ES_ENDPOINT` 只配置数据去向，不会独立
开启监控。本地解压安装请直接修改 `.env` 中的开关；在线管道安装则按上例通过
`sudo env` 传入。开启 `ONE_CLICK_ENABLE_OBSERVABILITY=1` 后默认仅启用指标栈（含沙箱资源与网络指标、Cubelet `/v1/metrics`、宿主机指标、组件 `/metrics`：CubeMaster `:8089`、CubeTemplateCenter `:8090`、CubeAPI `:13000`、CubeOps `:3010`、CubeProxy `:18082`、CubeEgress `:9091`，以及启用时的 Cubestor `:19092`；另含 Prometheus 与 Grafana）；Prometheus 在控制面节点 `CUBE_SANDBOX_NODE_IP` 为私网 IPv4 时默认监听 `<CUBE_SANDBOX_NODE_IP>:9092`（方便计算节点通过内网推送指标），否则回退到 `127.0.0.1:9092`（可通过 `CUBE_PROMETHEUS_LISTEN_ADDRESS` 显式覆盖）。

日志采集与内置日志后端默认关闭，按需通过 `CUBE_LOGS_ENABLED=1` 开启（额外加 `CUBE_LOGS_COMPONENTS_ENABLED=1` 开启组件日志）。日志后端支持 `CUBE_LOGS_BACKEND=loki|elasticsearch`，默认和后续建议均为 Loki；
已有 ES 平台或需要复杂全文检索时可选择 Elasticsearch。安装器一次只启用一个日志
后端，不默认双写。
组件版本、Collector 配置、外部后端和运维命令见
[可观测性部署指南](../../docs/zh/guide/observability.md)。

one-click 固定安装到 `/usr/local/services/cubetoolbox`。

新的 one-click 安装统一只使用 systemd 托管：

- 控制节点：`cube-sandbox-control.target`
- 计算节点：`cube-sandbox-compute.target`

安装脚本会自动把单元文件安装到 `/etc/systemd/system/`，并按角色执行 `enable --now`。旧的 shell 启停脚本只作为 pre-systemd 历史版本升级时的短期过渡能力保留，不属于新安装的运行接口。

常用命令：

```bash
sudo ./smoke.sh
sudo ./down.sh
```

### Cubestor

全新安装默认开启 Cubestor，安装器会自动初始化共享卷并启动 `cube-sandbox-cubestor.service`（如需关闭可在 `.env` 中设置 `ONE_CLICK_ENABLE_CUBESTOR=0`）。

从 v0.8 升级不会自动开启；如需启用，先在控制节点、再在每台计算节点执行：

```bash
sudo /usr/local/services/cubetoolbox/scripts/cubestor/enable.sh
```

<details>
<summary>从 v0.9.x 升级（旧版 CubeS3lvol 后端已移除）</summary>

`CubeS3lvol`（`ONE_CLICK_ENABLE_S3LVOL=1`、`backend=s3`）已在 v1.0.0 移除。原有 `s3` 模板、快照与暂停沙箱无法恢复，也不支持原地迁移，请删除后改用 `cubestor`（`ONE_CLICK_ENABLE_CUBESTOR=1`）或 `jfs`（`ONE_CLICK_ENABLE_JFS=1`）重新创建。

安装器不会停止或杀死正在运行的旧版 CubeS3lvol 数据面。如果它仍然存在，安装器会退出并打印本机要执行的命令；执行后重新运行安装器。

unit 还存在时先停 unit。旧程序目录还在时，按提示执行 `rcow_stop.sh` 是更干净的停机方式；之后再断开残留控制器、停掉仍存活的进程。确认没有残留进程：

```bash
pgrep -af '(^|/)s3lvol_tgt([[:space:]]|$)'   # 必须没有输出
```

使用 `-f`：只按进程名检查可能漏掉正在运行的目标。

确认只剩数据（数据库记录或旧本地数据文件）后，输入 `yes` 或设置 `ONE_CLICK_CONFIRM_S3LVOL_REMOVAL=1`。确认开关不能绕过仍在运行的数据面。已停止但仍 enabled 的旧 unit 会被直接移除，不再要求确认。

数据面停止后，安装器会移除旧程序目录、unit 与日志轮转配置；本地数据文件与对象桶保留，供手工清理。确认不再需要后删除：

```bash
sudo rm -f /data/cubelet/s3.cfg /data/cubelet/rcow/wal_bdev.img
sudo rm -rf /data/cubelet/storage/s3
mc rb --force <ALIAS>/cube-s3lvol     # MinIO 客户端
aws s3 rb s3://cube-s3lvol --force    # 或 AWS CLI
```

</details>

控制节点安装完成后，可以打开 Dashboard：

```bash
http://<target-host>:12088
```

### 平台全局出网黑名单与全局白名单

新版本在新节点部署时默认开启全局黑名单。全局黑名单只在各计算节点的 `Cubelet/dynamicconf/conf.yaml` 中修改。`install.sh` 和 `install-compute.sh` 均不接受黑名单参数。`--mode=install` 重置为安装包默认值（`deny_enabled: true`，预填 14 条 IPv4 网段）。已有配置文件时，`--mode=upgrade` 完整保留 `common.global_egress_policy`，不补齐缺失字段。整个块缺失或为 `null` 时保持关闭且无列表。省略 `deny_out`、设为 `null` 或 `[]` 均不拦截任何网段。要关闭黑名单但保留列表，只将 `deny_enabled` 改为 `false`。升级也保留 `common.default_dns_servers`、全局白名单 `common.operator_allow_out`、`common.dns_learn_server_ip_check_enabled`（缺键写入 `false`）以及节点本地 `host` 配置（调度标签、配额与 GC）。

沙箱需要访问黑名单网段内的服务时，把该服务的网段、单 IP（写成 `IP/32`），或 `IP+协议+端口` 写入全局白名单 `common.operator_allow_out`。计算节点或管控服务使用公网 IP 时，把这些公网 IP（写成 `IP/32`）或网段加入黑名单。预填的 14 条网段不含普通公网地址。

升级请使用 `--mode=upgrade`。安装脚本在停服前使用新包中的 `cubecli` 校验暂存的 `common.global_egress_policy`、`common.operator_allow_out` 与 `common.dns_learn_server_ip_check_enabled`（包括继承的配置），配置无效或原 `conf.yaml` 文件丢失时会中止升级。旧配置在覆盖前备份到 `<安装目录>/.backup/upgrade-<时间戳>/Cubelet/dynamicconf/conf.yaml`。

允许调度前用 `sudo cubevsmapdump --map global_egress` 核对宿主机、云元数据与管控服务是否受保护。原已开启拒绝的节点升级前要核对重叠规则：更具体的全局白名单和节点显式配置的 IPv4 DNS（TCP/UDP 53）例外现在交给沙箱策略（含 L7）判断。回退到旧版仅含拒绝规则的实现后，拒绝重新优先，可能中断访问。

Cubelet 用同一份快照热加载全局策略、全局白名单和节点 DNS。Map 更新不是原子操作，生效后下一个出站包即按新规则判定。仅更新策略或重建沙箱才会刷新存量沙箱的放行项，更新策略沿用已保存的解析器。DNS 学习校验同样支持热加载，全新安装默认为 `true`。

DNS 学习语义、完整配置示例和回滚步骤见[平台全局出网策略](../../docs/zh/guide/network-policy.md#平台全局出网策略)。从 `v0.9.0` 及之前版本升级前，请核对[存量沙箱的 DNS 放行和 HostPort 会话超时后的重连要求](../../docs/zh/guide/network-policy.md#升级兼容性)。

安装前可以在 `.env` 里显式设置当前节点内网 IP；如果不设置，`install.sh` 会尝试自动探测 `eth0` 的 IPv4：

```bash
# CUBE_SANDBOX_NODE_IP=10.0.0.10
```

如果显式设置了 `CUBE_SANDBOX_NODE_IP`，安装脚本会优先使用该值；否则会把自动探测到的节点 IP 写入运行时环境，并用于 `cube proxy` / DNS 的地址渲染。

### 数字助手环境变量

数字助手（AgentHub）需要 CubeOps 连接 MySQL 保存助手实例、存档、模板和操作流水。one-click 默认会根据 `CUBE_SANDBOX_MYSQL_HOST`、`CUBE_SANDBOX_MYSQL_PORT`、`CUBE_SANDBOX_MYSQL_USER`、`CUBE_SANDBOX_MYSQL_PASSWORD`、`CUBE_SANDBOX_MYSQL_DB` 生成 `DATABASE_URL`（经百分号编码写入 `.one-click.env`；启动脚本回退时直接导出拆分字段，由 CubeOps 直接映射），指向随 one-click 启动的 MySQL：

```bash
# 可选；未设置时由 CUBE_SANDBOX_MYSQL_* 生成。
DATABASE_URL=mysql://cube:cube_pass@127.0.0.1:3306/cube_mvp
```

创建或重新配置 OpenClaw 数字助手前，请在 WebUI 的 **AgentHub 设置** 中填写 LLM API Key（以及 provider、Base URL、模型）。

### 计算节点安装

如果第一台机器已经按默认方式部署为控制+计算节点，第二台机器可复用同一个发布包作为计算节点：

```bash
tar -xzf cube-sandbox-one-click-<version>.tar.gz
cd cube-sandbox-one-click-<version>
cp env.example .env
```

在 `.env` 里至少设置：

```bash
ONE_CLICK_DEPLOY_ROLE=compute
ONE_CLICK_CONTROL_PLANE_IP=10.0.0.10
```

若控制节点用了内置 MinIO（或任何 S3 后端），建议把该节点回填的 `CUBE_S3_*` 拷过来：

```bash
# 在控制节点执行，把输出拷贝到计算节点 .env
grep '^CUBE_S3_' /usr/local/services/cubetoolbox/.one-click.env
```

计算节点不部署 MinIO，只消费 `CUBE_S3_*`。该项可选但强烈建议——缺失时仅打印黄色警告并继续安装，S3 卷插件在补上配置并重装前不可用。用内置 MinIO 时还需放行计算节点到控制面的 TCP 9000。

如需显式指定计算节点 IP，或目标机默认网卡不是 `eth0`，再额外设置：

```bash
CUBE_SANDBOX_NODE_IP=10.0.0.12
```

然后执行：

```bash
sudo ./install-compute.sh
```

计算节点模式会：

- 安装内置 network runtime 的 `Cubelet`、`cube-shim`、`cube-image`、`cube-kernel-scf`、`cube-egress` 和运行所需脚本，并安装 `docker`
- 启动 `cubelet`，并通过 `cube-sandbox-compute.target` 拉起 `cube-egress`（透明出网 MITM 代理，以 docker 容器运行，用于强制执行沙箱出网策略）
- `cube-egress` 启动前会通过主节点的 `/cube/ca/<file>` 接口拉取与模板一致的 MITM 根 CA（含私钥），保证模板信任 compute 节点上 `cube-egress` 签发的叶子证书
- 将 `Cubelet` 的 `meta_server_endpoint` 指向 `ONE_CLICK_CONTROL_PLANE_IP:3010`（CubeOps node-agent）
- 通过主节点的 `/internal/v1/node-agent` 接口自动注册节点

注意事项：

- 所有计算节点都需要让 `Cubelet` 监听和主节点配置一致的 gRPC 端口，默认是 `9999`
- `CUBE_SANDBOX_NODE_IP` 会同时作为 one-click 配置值和 `Cubelet` 节点注册 IP
- 主节点必须能访问计算节点的 `9999/tcp`，计算节点必须能访问主节点的 `8089/tcp`（使用内置 MinIO 作 S3 Volume 后端时还需 `9000/tcp`）

MySQL/Redis 依赖默认会部署到：

```bash
/usr/local/services/cubetoolbox/support
```

安装时会在这个目录下准备运行期文件，并由 systemd 分别管理：

- `mysql:8.0`
- `redis:7-alpine`
- `minio`（S3 兼容 Volume 后端；由 `CUBE_SANDBOX_MINIO_ENABLED` 显式开关，默认开启）

### 使用外部原生 Redis Cluster

将 `CUBE_EXTERNAL_REDIS_CLUSTER_NODES` 设置为以逗号分隔的 `host:port` 种子节点列表，将 `CUBE_EXTERNAL_REDIS_DB` 设置为 `0`，并清空固定的单机 Redis 地址和 Sentinel 配置。部署脚本连接已有的 Cluster，不负责创建 Redis 集群。各组件配置、一致性限制和迁移检查见 [配置与迁移指南](../../docs/zh/guide/redis-cluster.md)。

### 使用外部 MySQL / PostgreSQL / Redis

如果希望使用已有的 MySQL、PostgreSQL 或 Redis 服务器，而不是内置的本地容器，
可在执行 `install.sh` 之前在 `.env` 中设置以下变量（参见 `env.example`）。
`CUBE_DATABASE_DRIVER` 对齐 Helm 的 `database.driver`：`mysql`（默认）或
`postgres`（始终外置，one-click 从不自带本地 PostgreSQL）。

```bash
# 外部 MySQL（默认驱动；凭据字段可按需覆盖）
# CUBE_DATABASE_DRIVER=mysql
CUBE_EXTERNAL_MYSQL_HOST=10.0.0.20
CUBE_EXTERNAL_MYSQL_PORT=3306
CUBE_EXTERNAL_MYSQL_USER=cube
CUBE_EXTERNAL_MYSQL_PASSWORD=cube_pass
CUBE_EXTERNAL_MYSQL_DB=cube_mvp

# 外部 PostgreSQL
# CUBE_DATABASE_DRIVER=postgres
# CUBE_EXTERNAL_POSTGRES_HOST=10.0.0.20
# CUBE_EXTERNAL_POSTGRES_PORT=5432
# CUBE_EXTERNAL_POSTGRES_USER=cube
# CUBE_EXTERNAL_POSTGRES_PASSWORD=cube_pass
# CUBE_EXTERNAL_POSTGRES_DB=cube_mvp

# 外部 Redis
CUBE_EXTERNAL_REDIS_HOST=10.0.0.21
CUBE_EXTERNAL_REDIS_PORT=6379
CUBE_EXTERNAL_REDIS_PASSWORD=ceuhvu123
```

当设置了 `CUBE_EXTERNAL_MYSQL_HOST`、`CUBE_EXTERNAL_POSTGRES_HOST`（且
`CUBE_DATABASE_DRIVER=postgres`）和/或 `CUBE_EXTERNAL_REDIS_HOST` 时，`install.sh` 会：

- 用外部地址改写 `CubeMaster/conf.yaml` 和 `CubeTemplateCenter/conf.yaml` 的 `instance_db_config`（驱动、地址、用户、密码、库名）；
- 将 `DATABASE_URL`（`mysql://` 或 `postgresql://`）和 `CUBE_PROXY_REDIS_*` 写入 `.one-click.env`，让各服务都连接外部地址；
- mask 对应的 `cube-sandbox-mysql.service` / `cube-sandbox-redis.service`，本地容器不会再被启动；
- 让 `quickcheck.sh` 和 `up-support.sh` 跳过对已外置依赖的本地生命周期管理（`down-support.sh` 未感知外部依赖，仍会执行 `docker compose down`，但由于本地容器从未被启动，这是无害的空操作）。

外部数据库需要预先授予所配置用户对目标库的访问权限。CubeMaster 和 CubeTemplateCenter 都会打开这个库，并在首次启动时执行内置 schema 迁移。

### 内置 MinIO 与 S3 Volume 插件

`CUBE_SANDBOX_MINIO_*` **只负责部署 MinIO 容器**。S3 Volume 插件始终读取
`CUBE_S3_*`，并用它写入 `volume-s3.conf`。

MinIO 容器在宿主机上占用两个端口（均可通过环境变量覆盖）：

| 用途 | 容器内端口 | 宿主机映射 | 绑定地址 |
| ---- | ---------- | ---------- | -------- |
| S3 API | `9000` | `CUBE_SANDBOX_MINIO_API_PORT`（默认 `9000`） | `CUBE_SANDBOX_MINIO_API_BIND`，默认 `CUBE_SANDBOX_NODE_IP`（未探测到时回退 `127.0.0.1`） |
| Web 控制台 | `9001` | `CUBE_SANDBOX_MINIO_CONSOLE_PORT`（默认 `9001`） | 固定 `127.0.0.1`，仅本机可访问 |

S3 API 默认发布在节点 IP 上，目的是让计算节点的 Cubelet 能直连；若希望 S3 只对
本机开放，设 `CUBE_SANDBOX_MINIO_API_BIND=127.0.0.1`——代价是计算节点将无法访问
内置 MinIO，需改用外部 S3。控制台端口始终只绑定 `127.0.0.1`，不会对外暴露。

控制节点默认 `CUBE_SANDBOX_MINIO_ENABLED=1`：`install.sh` 启动 MinIO，密码留空
则生成 24 位随机密码，然后**用这套 MinIO 填好 `CUBE_S3_*`**（`http://<节点IP>:9000`、用户/
密码、path-style），两套都写入 `.one-click.env`。MinIO 开启时不要自己再设
`CUBE_S3_ENDPOINT`。后续升级会从 `.one-click.env` 读回这份本机地址，这是合法
的；只有另配外部桶时才需要 `CUBE_SANDBOX_MINIO_ENABLED=0`。

其它 MinIO 部署参数：默认用户 `cubeminio`（`CUBE_SANDBOX_MINIO_ROOT_USER`，密码
至少 8 位，否则 MinIO 拒绝启动）、桶名 `cube-volumes`（`CUBE_SANDBOX_MINIO_BUCKET`）、
数据卷 `cube-sandbox-minio-data`（`CUBE_SANDBOX_MINIO_VOLUME`，容器内挂载到
`/data`）、容器名 `cube-sandbox-minio`（`CUBE_SANDBOX_MINIO_CONTAINER`）、镜像
`CUBE_SANDBOX_MINIO_IMAGE`（默认按 `MIRROR=cn|int` 选择）。MinIO 运行态由
`cube-sandbox-minio.service` 托管，启动后校验通过
`curl http://<节点IP>:9000/minio/health/live`（返回 `200` 即正常）。

模板产物与 CubeOps 组件仓库可用 `CUBE_ARTIFACT_STORE_BACKEND=fs`、`CUBE_OPS_STORE_BACKEND=fs` 替代 MinIO（S3 Volume 仍需要 MinIO 或外部 S3）。

改用已有 S3 时，设 `CUBE_SANDBOX_MINIO_ENABLED=0` 并填写 `CUBE_S3_*`：

```bash
CUBE_SANDBOX_MINIO_ENABLED=0
CUBE_S3_ENDPOINT=https://s3.example.com
CUBE_S3_ACCESS_KEY_ID=...
CUBE_S3_SECRET_ACCESS_KEY=...
CUBE_S3_BUCKET=cube-volumes
# CUBE_S3_REGION=us-east-1
# CUBE_S3_S3FS_EXTRA_OPTS=-ouse_path_request_style
```

计算节点从不部署 MinIO。建议把控制节点回填的 `CUBE_S3_*` 拷到计算节点 `.env`：

```bash
# 在控制节点执行，把输出拷贝到计算节点 .env
grep '^CUBE_S3_' /usr/local/services/cubetoolbox/.one-click.env
```

该项可选但强烈建议——缺失时仅打印黄色警告并继续安装，S3 卷插件在补上配置并重装前不可用。用内置 MinIO 时还需放行控制面 TCP 9000。

```bash
ONE_CLICK_DEPLOY_ROLE=compute
ONE_CLICK_CONTROL_PLANE_IP=10.0.0.10
CUBE_S3_ENDPOINT=http://10.0.0.10:9000
CUBE_S3_ACCESS_KEY_ID=cubeminio
CUBE_S3_SECRET_ACCESS_KEY=<控制面 .one-click.env 里的值>
CUBE_S3_BUCKET=cube-volumes
CUBE_S3_S3FS_EXTRA_OPTS=-ouse_path_request_style
```

模板分发也会用到这个地址：模板制品存放在 S3 时，CubeMaster 会把基于控制节点 `CUBE_S3_ENDPOINT` 签名的预签名 URL 下发给 Cubelet，由 Cubelet 直接下载。计算节点需要能访问该地址；使用 HTTPS 时还需信任其证书，Cubelet 环境中的代理设置同样生效。访问不到时，Cubelet 会在短暂超时后改为通过 CubeMaster 下载。若希望始终通过 CubeMaster 下载，在控制节点 `.one-click.env` 中设置 `CUBE_MASTER_ARTIFACT_DIRECT_DOWNLOAD_DISABLED=true` 并重启 `cube-sandbox-cubemaster`。

### JuiceFS Volume 插件

一键包已内置并注册 JuiceFS 插件（驱动名 `juicefs`）与客户端。首次使用前，请在 `volume-juicefs.conf` 中配置元数据库（文件系统初始化与配置项说明见 [`examples/volume/juicefs/README.zh.md`](../../examples/volume/juicefs/README.zh.md)）；把 `META_URL` 和 `META_PASSWORD` 写在该文件中，无需修改 `.env`。

单机 all-in-one 部署需要配置下面两处；控制面与计算面分开部署时，在对应节点配置各自路径：

```bash
# 计算节点
sudo install -m 600 /usr/local/services/cubetoolbox/Cubelet/plugin/volume-juicefs.conf.example \
  /usr/local/services/cubetoolbox/Cubelet/plugin/volume-juicefs.conf
sudo vi /usr/local/services/cubetoolbox/Cubelet/plugin/volume-juicefs.conf

# 控制节点
sudo install -m 600 /usr/local/services/cubetoolbox/CubeMaster/plugin/volume-juicefs.conf.example \
  /usr/local/services/cubetoolbox/CubeMaster/plugin/volume-juicefs.conf
sudo vi /usr/local/services/cubetoolbox/CubeMaster/plugin/volume-juicefs.conf
```

- 控制节点和计算节点均需具备宿主机 `/dev/fuse`。
- 升级时会保留 `volume-juicefs.conf`。若此前按文档手工安装过，将原 `volume-juicefs.conf` 复制到上面对应路径即可（单机部署两处都需要）。

`cube proxy` 和它的 DNS 解析在 one-click 里是必选能力，`.env` 中这两个值必须保持为 `1`：

```bash
CUBE_PROXY_ENABLE=1
CUBE_PROXY_DNS_ENABLE=1
```

其它常用参数如下：

```bash
CUBE_PROXY_HTTPS_PORT=443
CUBE_PROXY_HTTP_PORT=80
CUBE_PROXY_GRPC_PORT=9090
CUBE_EGRESS_ADMIN_PORT=9091
# 已废弃：CUBE_PROXY_HOST_PORT 会被忽略；如需调整启动后检查端口，请配置 CUBE_PROXY_HTTP_PORT。
CUBE_PROXY_CERT_DIR=/usr/local/services/cubetoolbox/cubeproxy/certs
CUBE_PROXY_DNS_ANSWER_IP="${CUBE_SANDBOX_NODE_IP}"
WEB_UI_ENABLE=1
WEB_UI_IMAGE=cube-sandbox-image.tencentcloudcr.com/opensource/openresty:1.21.4.1-6-alpine-fat
WEB_UI_HOST_PORT=12088
WEB_UI_UPSTREAM=http://host.docker.internal:3010
CUBE_API_BIND=0.0.0.0:3000
CUBE_API_HEALTH_ADDR=127.0.0.1:3000
CUBE_API_SANDBOX_DOMAIN=cube.app
# CUBE_API_ALLOW_GET_HOST_PORT=false
```

`CUBE_API_ALLOW_GET_HOST_PORT` 控制 CubeAPI 是否返回沙箱的 `nodeIP:hostPort`
（`GET /sandboxes/{id}/exposed-ports/{port}`，SDK `get_exposed_port_endpoint`），
通过母机端口映射做沙箱互访时需要它。默认关闭，此时查询返回 403。它只隐藏地址，
不是安全边界：能访问节点 IP 的任何人仍可访问 hostPort。详见
[沙箱间互访](../../docs/zh/guide/sandbox-to-sandbox.md)。模板中该行是注释状态，
升级时直接复制 `env.example` 不会关闭已开启的部署；在 `.env` 中取消注释写
`=false` 才会关闭。

安装过程中会做这些事：

- 若系统尚未安装 `mkcert`，从安装包内置的 `support/bin/mkcert` 复制到 `/usr/local/bin/mkcert`，再在宿主机 `CUBE_PROXY_CERT_DIR`（默认 `/usr/local/services/cubetoolbox/cubeproxy/certs/`）下执行 `mkcert -install` 并生成 `cube.app+3.pem`、`cube.app+3-key.pem`
- 在 `/usr/local/services/cubetoolbox/support/`、`cubeproxy/`、`coredns/`、`webui/` 下生成运行期配置与渲染文件
- 用 `CUBE_SANDBOX_NODE_IP` 渲染 `cubeproxy/global.conf`
- 安装 `/etc/systemd/system/cube-sandbox-*.service|target|timer`，并把宿主机进程与容器统一交给 systemd 管理
- MySQL、Redis、cube proxy、WebUI、CoreDNS 仍使用 Docker 运行，但生命周期改由各自的 systemd service 直接管理，而不是运行期依赖 `docker compose up -d`
- 若目标机有 `resolvectl`，则创建专用 dummy link（默认 `cube-dns0`）并分配本地地址，`CoreDNS` 默认绑定到该链路地址 `169.254.254.53`，再把 `cube.app` 域名通过该链路路由到本地 DNS；若目标机没有 `resolvectl`，则回退到 `NetworkManager + dnsmasq`：同样会创建该 dummy link，并让 `dnsmasq` 在 `169.254.254.53` 上额外监听，安装器同时把 `/etc/resolv.conf` 从 NetworkManager 手里接管（`rc-manager=unmanaged`）并改写为指向该非 loopback IP。这样宿主与 `systemd-resolved` 路径保持对称，避免 Docker 在 `/etc/resolv.conf` 只剩 loopback nameserver 时默默回退到内置公网 DNS（`8.8.8.8`）——一旦回退，宿主上所有依赖域名解析的容器（典型如 `docker build` 跑 `apk update`）都会因为公网 DNS 在内网不可达而失败。若目标机上 NetworkManager 会初始化其 `dnsmasq` 插件但从不真正拉起子进程（例如通过 `ifcfg` + `assume` 管理的 bond 网卡），可设置 `CUBE_PROXY_DNSMASQ_MODE=standalone`，让 DNS 脚本直接拉起并管理 `dnsmasq`，而不再依赖 NetworkManager 插件；面向客户端的解析器布局（dummy link、监听地址、入口 IP）在其它方面完全一致。
- 启动宿主机进程 `cubemaster`、`cube-api`、`cubelet`，并在 `quickcheck.sh` 中校验 systemd 状态与业务健康检查
- 在 `/usr/local/services/cubetoolbox/webui/` 下运行标准 WebUI nginx 容器。该容器只读挂载 `webui/dist` 静态资源，发布 `WEB_UI_HOST_PORT`（默认 `12088`），把 `host.docker.internal` 映射到 Docker `host-gateway`，并通过 nginx 反代校验 `/health`（由 CubeOps 提供）

停止 one-click 时会同时停止 `/usr/local/services/cubetoolbox/support` 下的 MySQL/Redis、WebUI、`cube proxy` / `CoreDNS`、宿主机进程 `cubemaster` / `cube-api` / `cubelet`，并回滚 `cube.app` 的宿主机 DNS 路由配置。

部署完成后，如需让 E2B 官方 SDK 指向 one-click 节点，可以在客户端侧设置：

```bash
export E2B_API_URL=http://<target-host>:3000
export E2B_API_KEY=e2b_000000
```

## 安装脚本启动前预检清单

`install.sh` / `install-compute.sh` 会在启动早期执行一次性 preflight 检查，确保依赖尽早失败，不会跑到中途才报错。

### compute 角色（`install-compute.sh`）

必需命令：

- `docker`（cube-egress 以 docker 容器运行，安装器会自动安装；docker 是硬性前置依赖，离线/无法自动安装的环境请提前装好 Docker。不支持 snap Docker，读不到 `/usr/local/services`：`sudo snap remove docker`，再安装 docker-ce）
- `tar`
- `ss`
- `bash`
- `curl`
- `grep`
- `sed`
- `pgrep`
- `date`
- `openssl`（cube-egress-prepare.sh 生成 CubeEgress 根 CA 的硬依赖；精简/云镜像可能未预装，如 OpenCloudOS 9 minimal，需 `dnf install -y openssl` 或 `apt-get install -y openssl`）

条件命令：

- 若启用 `ONE_CLICK_ENABLE_TENCENT_DOCKER_MIRROR=1` 且 `/etc/docker/daemon.json` 已存在，需要 `python3`
- 若打包内 `Cubelet/config/config.toml` 启用了 `storage_backend = "cubecow"`，还会额外检查：
  `mkfs.ext4`、`mount`、`umount`、`losetup`

推荐安装包（覆盖上述 `cubecow` 依赖）：

- Debian / Ubuntu：`e2fsprogs`、`util-linux`
- OpenCloudOS / RHEL / CentOS：`e2fsprogs`、`util-linux`
可直接执行的安装示例：

```bash
# Debian / Ubuntu
sudo apt-get update
sudo apt-get install -y e2fsprogs util-linux

# OpenCloudOS / RHEL / CentOS
sudo dnf install -y e2fsprogs util-linux || \
sudo yum install -y e2fsprogs util-linux
```

### control 角色（`install.sh`，默认）

必需命令：

- `docker`（不支持 snap Docker，请安装 docker-ce / docker.io）
- `tar`
- `ss`
- `bash`
- `curl`
- `grep`
- `sed`
- `pgrep`
- `date`
- `ip`
- `awk`
- `openssl`（cube-egress-prepare.sh 生成 CubeEgress 根 CA 的硬依赖；精简/云镜像可能未预装，如 OpenCloudOS 9 minimal，需 `dnf install -y openssl` 或 `apt-get install -y openssl`）

二选一命令：

- 证书准备阶段：`mkcert`（已内置在安装包中，若系统无此命令会自动从包内安装）
- DNS 分流阶段：`resolvectl`，或（默认的 `networkmanager` dnsmasq 回退路径需要）`systemctl + NetworkManager`。`standalone` dnsmasq 模式（`CUBE_PROXY_DNSMASQ_MODE=standalone`）不要求已加载/可重启的 `NetworkManager`
- 若缺少 `dnsmasq` 且走任一 dnsmasq 回退路径（`networkmanager` 或 `standalone`），还需包管理器之一：`dnf` / `yum` / `apt-get`

条件命令：

- 说明（无需用户操作）：当 `mke2fs` 支持 tar 输入（带 libarchive 的 `e2fsprogs >= 1.47.1`）时，CubeTemplateCenter 会自动启用无特权层流式 ext4 构建（可通过 `CUBE_TEMPLATE_CENTER_LAYER_STREAM_EXT4_ENABLED=false` 关闭）；更老的宿主机自动回退到 rootfs 目录构建（若启用了 loop-mount 则优先 loop-mount）。
- 若启用 `ONE_CLICK_ENABLE_TENCENT_DOCKER_MIRROR=1` 且 `/etc/docker/daemon.json` 已存在，需要 `python3`
- 若打包内 `Cubelet/config/config.toml` 启用了 `storage_backend = "cubecow"`，还会额外检查：
  `mkfs.ext4`、`mount`、`umount`、`losetup`

推荐安装包（覆盖上述 `cubecow` 依赖）：

- Debian / Ubuntu：`e2fsprogs`、`util-linux`
- OpenCloudOS / RHEL / CentOS：`e2fsprogs`、`util-linux`
可直接执行的安装示例：

```bash
# Debian / Ubuntu
sudo apt-get update
sudo apt-get install -y e2fsprogs util-linux

# OpenCloudOS / RHEL / CentOS
sudo dnf install -y e2fsprogs util-linux || \
sudo yum install -y e2fsprogs util-linux
```

## 前置条件

> **安全提示**：所有核心服务默认绑定 `0.0.0.0`。在将部署放到可被不可信网络访问的
> 机器上之前，请参阅[网络加固指南](../../docs/zh/guide/network-hardening.md)，了解绑定地址
> 配置、防火墙规则与凭据轮换。

- 目标机需要 `root` 权限。
- 目标机优先使用 `systemd-resolved` / `resolvectl` 做 `cube.app` 的 split DNS；当前实现会创建专用 dummy link（默认 `cube-dns0`）并为其添加本地 `/32` 地址，`CoreDNS` 默认绑定到 `169.254.254.53`，再把该地址和 `~cube.app` 绑定到该链路。若该能力不可用，则安装脚本会回退到 `NetworkManager + dnsmasq`：同样创建该 dummy link，并通过 `listen-address` / `bind-interfaces` 让 `dnsmasq` 同时绑定 `127.0.0.1` 和 `169.254.254.53`；随后安装器自己写 `/etc/resolv.conf`（NetworkManager 切到 `rc-manager=unmanaged`），把 nameserver 指向 `169.254.254.53`，让宿主应用和 Docker 容器看到同一个非 loopback 解析器。当 NetworkManager 会加载其 `dnsmasq` 插件但从不拉起子进程（例如通过 `ifcfg` + `assume` 管理的 bond 网卡）时，可在 `.one-click.env` 中设置 `CUBE_PROXY_DNSMASQ_MODE=standalone`，让 DNS 脚本直接拉起并管理 `dnsmasq`。
- 目标机默认联网拉取 `mysql:8.0` 和 `redis:7-alpine`。
- `mkcert` 二进制已内置在发布包中（`support/bin/mkcert`），安装时若系统未预装 `mkcert`，会自动从包内复制到 `/usr/local/bin/mkcert`，无需联网下载。
- S3 Volume 插件（`{CubeMaster,Cubelet}/plugin/cube-volume-s3`）是内置 S3 客户端的静态 Go 二进制，打包时从 `examples/volume/s3` 编译。控制节点无需任何 S3 命令行工具；挂载 Volume 的节点仍需 `s3fs`。可用 `ONE_CLICK_VOLUME_S3_BIN` 指定预编译二进制。
- `cube proxy` 的 TLS 证书和私钥保存在宿主机 `CUBE_PROXY_CERT_DIR`，并通过 `docker compose` 以只读方式挂载进容器；更新证书后无需重建镜像，只需重启 `cube-proxy` 或在容器内 reload nginx。
- 推荐入口 `build-release-bundle-builder.sh` 需要宿主机具备 `docker` / `make` / `tar` / `python3` / `truncate` / `ldd` / `mkfs.ext4` 等工具。
- 推荐入口只把组件编译放进 builder；guest image 与最终打包仍在宿主机执行。
- 若直接执行底层入口 `build-release-bundle.sh`，构建机还需要根据 build mode 自行准备 `go` / `cargo` / `make` 等本地工具链。
- 若直接执行底层入口或首次使用推荐入口，构建机还需要能联网下载 Go modules；受限网络环境建议预先配置可用的 `GOPROXY`。
- 若启用 VM 路径，目标机仍需满足 `Cubelet` 内置 network runtime、tap、路由等运行权限要求。

## 已知限制

- 如果 `assets/kernel-artifacts/` 下缺少 `vmlinux`，`build-vm-assets.sh` 和 `build-release-bundle.sh` 会立即失败；`vmlinux-pvm` 在构建时是可选制品，但安装时若设置 `CUBE_PVM_ENABLE=1`，发布包内必须包含它；发布包里的 `cube-kernel-scf.zip` 会在打包阶段自动生成。
- 如果 `deploy/guest-image/Dockerfile` 构建失败，或构建机的 `mkfs.ext4` 不支持 `-d`，guest image 生成会立即失败。
- `cube-snapshot/spec.json` 在当前 one-click 首版中不是强制产物；缺失时相关插件会退化为告警，而不是阻塞基础启动。
- 默认的 `NetworkManager + dnsmasq` 回退路径依赖 NetworkManager 拉起 `dnsmasq` 子进程。在 NetworkManager 会初始化插件但从不真正拉起它的目标机上（例如通过 `ifcfg` + `assume` 管理的 bond 网卡），可设置 `CUBE_PROXY_DNSMASQ_MODE=standalone`，让 DNS 脚本自己拉起并管理 `dnsmasq`。standalone 模式不需要可重启的 `NetworkManager`，但在完全没有任何解析器管理器的目标机上，你必须确保之后没有其它组件覆盖 `/etc/resolv.conf`。该模式下 `dnsmasq` 作为一个不受 systemd 托管的裸子进程运行，若之后崩溃不会自动重启；可通过 `systemctl restart cube-sandbox-dns` 恢复。
- **不支持 snap Docker。** Ubuntu Server 安装器（Subiquity）在装系统时会将 Docker 列为 "Featured Snap" 可勾选项；勾选后或后续执行 `snap install docker` 装的都是带 AppArmor 沙箱限制的 snap 版 Docker daemon，无法访问 `/usr/local/services` 等受限路径。安装脚本会自动检测并中止，同时给出修复步骤。修复：`sudo snap remove docker`，再按 <https://docs.docker.com/engine/install/ubuntu/> 安装 docker-ce。
- **宿主机 SELinux enforcing 模式默认会拦截安装。** `online-install.sh`、`install.sh` 和 `install-compute.sh` 检测到宿主机 SELinux 处于 `enforcing` 模式时会提前中止，避免后续容器 bind-mount 或服务因权限被拒失败。部署前请切换为 permissive 模式（执行 `sudo setenforce 0` 并将 `/etc/selinux/config` 中改为 `SELINUX=permissive`）；若已配置兼容的 SELinux 策略，可通过设置 `ONE_CLICK_SKIP_SELINUX_CHECK=1`（在 `.env` 或环境变量中）跳过该检查。
- **宿主机 AppArmor（Ubuntu / Debian）。** 使用官方 `docker-ce` 部署时无需禁用宿主机 AppArmor。当 Docker 启用 `name=apparmor` 时，Cubestor / JuiceFS 挂载脚本会自动且仅对 JuiceFS FUSE 挂载容器追加 `--security-opt apparmor=unconfined`（绕过 `docker-default` 对 `mount(2)` 的限制），其余容器保持默认安全隔离。

## DNS 排障

- 查看当前 split DNS 状态：`resolvectl status`
- 验证宿主机 stub 是否正常：`dig +tcp +timeout=3 docker.cnb.cool @127.0.0.53`
- 验证本地 DNS 入口是否正常：在 `systemd-resolved` 路径以及两条 `dnsmasq` 回退路径（`NetworkManager` 托管或 `standalone`）下，客户端入口都是同一个 dummy link IP，统一执行 `dig +tcp +timeout=3 foo.cube.app @169.254.254.53`。CoreDNS 内部仍然绑在 `127.0.0.54`，但只有 `systemd-resolved` 路径直连 CoreDNS，回退路径先到 `dnsmasq` 再转发到 CoreDNS。
- 验证宿主 `/etc/resolv.conf` 是否走该入口：`cat /etc/resolv.conf` 应能看到 `nameserver 169.254.254.53`（两条路径均如此）。
- 验证容器视角：`docker run --rm alpine cat /etc/resolv.conf` 也应是 `nameserver 169.254.254.53`。如果看到 `nameserver 8.8.8.8`，说明宿主 `/etc/resolv.conf` 退化到了 loopback nameserver，导致 Docker 回退到内置公网 DNS。
- 若使用 `systemd-resolved` 路径，正常情况下默认网卡不应承载本地 CoreDNS 地址；该地址应只出现在专用 dummy link 上。
