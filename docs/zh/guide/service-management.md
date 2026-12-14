# 服务管理与日志

本页面面向**已经把 CubeSandbox 装好**、想要在日常运维中管好这套服务的用户。

读完本页你会知道：

- 这台机器上具体跑了哪些 systemd 服务，它们之间的依赖关系
- 改了配置之后，要重启哪几个服务才能让它生效
- 服务跑挂了应该怎么排查
- 业务日志、启动期日志、容器内日志各在哪里，以及它们的边界
- 完整下线 / 重启整机栈的姿势

::: tip 适用范围
本页对应 **systemd 托管的一键安装包**。从含旧生命周期服务的集群升级前，请按[生命周期交接要求](./lifecycle.md)排空已受理操作、阻止旧服务自动拉起，并准备各角色的独立凭据。只重新执行安装器并不能安全完成交接。
:::

## TL;DR 一分钟备忘

```bash
# 1. 看整台机器上 cube 系列服务都还活着吗
sudo systemctl --no-legend list-units 'cube-sandbox-*'

# 2. 改了配置 → 重启对应服务（最常见的几个）
sudo systemctl restart cube-sandbox-cube-api.service
sudo systemctl restart cube-sandbox-cubemaster.service
sudo systemctl restart cube-sandbox-cubelet.service

# 3. 看业务行为日志（请求/统计/审计/VMM）—— 全都在 /data/log/，不在 journal
sudo tail -F /data/log/Cubelet/Cubelet-req.log
sudo tail -F /data/log/CubeMaster/cubemaster-req.log
sudo tail -F /data/log/CubeAPI/cube-api-$(date +%F).log
sudo tail -F /data/log/CubeVmm/vmm.log              # 沙箱 VMM 创建过程
sudo tail -F /data/log/cube-proxy/error.log         # 代理错误

# 4. 看启动失败 / 进程异常退出 → journalctl
sudo journalctl -u cube-sandbox-cube-api.service -n 200 --no-pager

# 5. 一键打包诊断信息（含 /data/log 的 tail + 配置 + dmesg + 进程快照）
sudo /usr/local/services/cubetoolbox/scripts/cube-diag/collect-logs.sh
```

::: warning 业务日志在 `/data/log/`，不在 `journalctl`
这是新用户最容易踩的一点：CubeSandbox 各组件**只把启动期 stdout/stderr 留给 journal**，请求 / 调度 / 统计 / 审计 / VMM 创建过程等业务日志**全部直接写到 `/data/log/<Module>/`**。如果你想看「最近一小时谁创建了沙箱」，要去 `/data/log/`，不要去 `journalctl`。
:::

## 服务总览

新版一键安装会把 20 个 systemd 单元注册到 `/etc/systemd/system/` —— 18 个 `.service` 加 2 个 `.target` —— 并把这些服务按节点角色聚合到两个 target 之下。

### 角色聚合 target

| Target | 作用 | 节点角色 |
|---|---|---|
| `cube-sandbox-control.target` | 控制节点（默认 all-in-one）的全部服务 | `control` |
| `cube-sandbox-compute.target` | 计算节点的最小子集 | `compute` |

::: tip 这是怎么生效的
Target 通过 `Wants=` 列出自己要拉起的 service；service 通过 `PartOf=` 反向声明属于哪个 target。所以 `systemctl stop cube-sandbox-control.target` 会把所有 `PartOf=cube-sandbox-control.target` 的 service 一起停掉，不需要你逐个写名字。
:::

### 服务清单

| 单元 | 进程形态 | 端口 / 监听 | 出现在 | 上游依赖 |
|---|---|---|---|---|
| `cube-sandbox-mysql.service` | Docker 容器 | `3306` | control | docker |
| `cube-sandbox-redis.service` | Docker 容器 | `6379` | control | docker |
| `cube-sandbox-minio.service` | Docker 容器 | `9000`（S3 API）/ `9001` 控制台（127.0.0.1） | control | docker |
| `cube-sandbox-cubemaster.service` | 宿主机进程 | `8089` | control | mysql, redis |
| `cube-sandbox-cube-api.service` | 宿主机进程 | `3000`（E2B 兼容 API） | control | cubemaster |
| `cube-sandbox-cubeops.service` | 宿主机进程 | `3010`（运维/管理 API，0.0.0.0） | control | mysql, redis, minio |
| `cube-sandbox-cube-templatecenter.service` | 宿主机进程 | `8090` | control | mysql, redis, minio, cubemaster |
| `cube-sandbox-cubelet.service` | 宿主机进程 | `9999`（gRPC）、HTTP 诊断接口 | control / compute | 内置 network runtime + `/data/cubelet`（XFS） |
| `cube-sandbox-ops-agent.service` | 宿主机进程 | `8890`（0.0.0.0） | control / compute | cubelet（`After`） |
| `cube-sandbox-cube-proxy.service` | Docker 容器 | `443`（TLS）/ `80` / `9090`（gRPC） | control | docker, redis |
| `cube-sandbox-coredns.service` | Docker 容器 | `127.0.0.54:53` 或 `169.254.254.53:53` | control | docker |
| `cube-sandbox-dns.service` | oneshot（无常驻进程） | — | control | coredns（`BindsTo`）|
| `cube-sandbox-webui.service` | Docker 容器 | `12088` | control | docker, cube-api |
| `cube-sandbox-cube-egress-net.service` | oneshot（无常驻进程） | —（TPROXY + ip rule） | control / compute | cubelet |
| `cube-sandbox-cube-egress.service` | Docker 容器（host network） | `8080` HTTP / `8443` HTTPS / `9091` 管理口（loopback） | control / compute | docker, cubelet, cube-egress-net |
| `cube-sandbox-jfs.service` | Docker 容器（FUSE 挂载） | —（FUSE 挂载，无 TCP） | control / compute（可选，`ONE_CLICK_ENABLE_JFS`） | docker |
| `cube-sandbox-s3lvol.service` | 宿主机进程（SPDK target） | Unix socket `/var/run/s3lvol.sock` | control / compute（可选，`ONE_CLICK_ENABLE_S3LVOL`） | minio |

### 启动依赖关系（控制节点）

```text
docker.service
   ├─ mysql.service ──┐
   ├─ redis.service ──┼─ cubemaster.service ─ cube-api.service ─ webui.service
   │                  ├─ cube-proxy.service
   ├─ minio.service ──┼─ cubeops.service
   │                  └─ cube-templatecenter.service
   └─ coredns.service ─ dns.service（oneshot，BindsTo coredns）

network-online.target
   └─ cubelet.service（内置 network runtime）
      ├─ cube-egress-net.service（oneshot，TPROXY 规则）
      ├─ cube-egress.service（host network，Requires=cubelet）
      └─ ops-agent.service（After=cubelet）

可选 / 门控（不在 target 的 Wants= 中，需显式 enable）：
   ├─ jfs.service（ONE_CLICK_ENABLE_JFS，FUSE 挂载，Before=cubelet）
   └─ s3lvol.service（ONE_CLICK_ENABLE_S3LVOL，After=minio，Unix socket）
```

依赖只通过 `After=` / `Wants=` 表达启动顺序；运行期某个上游挂了**不会**自动把下游也带翻 —— 所以 cubelet 不会因为 cube-api 挂了而被一起重启，反过来也是一样。

## 重启服务

### 场景 A：改了配置，想让单个服务生效

最常见的两种配置入口：

- 顶层环境：`/usr/local/services/cubetoolbox/.one-click.env`
- 组件原生配置：`Cubelet/config/config.toml`、`Cubelet/dynamicconf/conf.yaml`、`CubeMaster/conf.yaml`、`cubeproxy/global.conf`、`coredns/Corefile.template`

改完之后，重启**直接读这份配置的那个服务**：

```bash
# 改了 cubelet 配置
sudo systemctl restart cube-sandbox-cubelet.service

# 改了 cubemaster 配置
sudo systemctl restart cube-sandbox-cubemaster.service

# 改了 .one-click.env 中的 CUBE_API_*
sudo systemctl restart cube-sandbox-cube-api.service

# 改了 cubeproxy/global.conf
sudo systemctl restart cube-sandbox-cube-proxy.service

# 改了 coredns/Corefile.template
sudo systemctl restart cube-sandbox-coredns.service
```

::: warning CoreDNS：改模板，而不是渲染产物 Corefile
`coredns/Corefile` 是渲染产物：`cube-sandbox-coredns.service` 每次启动都会从 `coredns/Corefile.template` 重新渲染（`coredns-prepare.sh` → `coredns-start.sh` → `render_template_atomic`），直接改渲染文件会在下次重启时被静默覆盖。请修改模板文件，再重启服务。
:::

::: warning 改 systemd unit 文件本身的情况
如果你直接动了 `/etc/systemd/system/cube-sandbox-*.service` 文件本身，需要先 reload，systemd 才会读到新内容：

```bash
sudo systemctl daemon-reload
sudo systemctl restart cube-sandbox-<service>.service
```

但如果你只是改了 helper 脚本（`/usr/local/services/cubetoolbox/scripts/systemd/*.sh`），不需要 `daemon-reload`，下一次 `restart` 就会重新拉起脚本生效。
:::

### 场景 B：服务挂了 / 反复重启

每个 service 都配了 `Restart=on-failure`，进程崩一次会自动重启。但如果反复 fail，需要先看清楚原因再重启。

#### 1. 先看一眼当前状态

```bash
sudo systemctl status cube-sandbox-cube-proxy.service --no-pager
```

重点看：

- `Active: failed` / `Active: activating (start-post)` 是不是还在尝试
- `Restart Counter` 是否反复增长（卡在重启循环）
- 输出末尾自动带的最近 10 条 journal

#### 2. 看启动期日志

```bash
sudo journalctl -u cube-sandbox-cube-proxy.service -n 200 --no-pager
```

适合定位：脚本写法问题、ExecStart 报错、容器拉不到镜像、`apk` / `apt` 网络问题、ExecStartPost 健康检查超时。

#### 3. 看业务日志

如果服务能起来但行为异常，**业务日志在 `/data/log/`，不在 journal**：

```bash
sudo tail -200 /data/log/Cubelet/Cubelet-req.log
sudo tail -200 /data/log/CubeMaster/cubemaster-req.log
sudo tail -200 /data/log/CubeAPI/cube-api-$(date +%F).log
```

#### 4. 重置 failed 计数后再启

```bash
sudo systemctl reset-failed cube-sandbox-cube-proxy.service
sudo systemctl restart cube-sandbox-cube-proxy.service
```

### 场景 C：整套重启 / 整机维护后复位

```bash
# 控制节点
sudo systemctl restart cube-sandbox-control.target

# 计算节点
sudo systemctl restart cube-sandbox-compute.target
```

或者发布包目录下：

```bash
sudo ./down.sh
sudo systemctl start cube-sandbox-control.target
```

::: tip 重启 target 等于按依赖顺序重启所有 PartOf 服务
target 本身没有进程，restart target 时 systemd 会顺序重启所有 `PartOf=cube-sandbox-control.target` 的 service。这条命令是替代「逐个写一长串 service 名」的快捷方式。
:::

### 场景 D：完整下线（停止整套服务）

```bash
# 推荐：用发布包内的脚本（自动按角色走）
sudo /root/cube-sandbox-one-click-<version>/down.sh

# 等价命令
sudo systemctl stop cube-sandbox-control.target   # 控制节点
sudo systemctl stop cube-sandbox-compute.target   # 计算节点
```

`down.sh` 不会删除任何数据：MySQL / Redis 数据卷、`/data/cubelet`、`/data/log/...` 等都保留，下次 `start` 即可恢复。

## Cubelet 工件路径 {#cubelet-artifact-paths}

Cubelet 会把由 Docker/OCI 镜像构建的模板根文件系统保存为只读 ext4 工件。可以在 `Cubelet/config/config.toml` 的 `[plugins."io.cubelet.internal.v1.images"]` 段中配置工件目录和模板运行时使用的内核源文件：

```toml
[plugins."io.cubelet.internal.v1.images"]
image_base_path = "/usr/local/services/cubetoolbox/cubebox_os_image"
shared_kernel_path = "/usr/local/services/cubetoolbox/cube-kernel-scf/vmlinux"
```

`image_base_path` 是 cubebox 模板工件的最终缓存目录，每个工件位于 `<image_base_path>/<artifact-id>/<artifact-id>.ext4`，并包含对应的 `.vm` 文件。`shared_kernel_path` 是模板工件以及无模板沙箱使用的 `vmlinux` 源文件。两个路径都必须是绝对路径。省略时，Cubelet 保留历史 toolbox 路径；`cubetool_base_dir` 仍作为旧配置的兼容 fallback。设置任一新路径后，该路径以新配置为准，旧配置不会覆盖它。如果旧 cbri 配置自定义了 `base_path`，应显式将 `shared_kernel_path` 设为该安装目录下匹配的内核路径；`base_path` 仍控制无模板沙箱使用的 guest 和 agent 镜像，但不再选择 `vmlinux`。配置的内核路径必须与节点当前选中的 bm/pvm 内核变体和 digest 一致；修改这个路径不会为节点或模板上报选择另一套 kernel identity。

工件目录和内核路径相互独立。一键安装的环境不要手改 `config.toml`：下一次 `--mode=upgrade` 会用安装包重建它，单纯重启也不会应用 `CUBE_IMAGE_BASE_PATH`。要把模板缓存挪出系统盘，请在安装包的 `.env` 中设置绝对路径，再重新执行 `install.sh --mode=upgrade`：

```bash
CUBE_IMAGE_BASE_PATH=/data/cubebox_os_image
```

在 `.env` 中写成 `CUBE_IMAGE_BASE_PATH=`（空值）才会回到 `<toolbox>/cubebox_os_image`；删掉或注释掉该行会保留上次持久化的路径。一键安装不改写 `shared_kernel_path`。非一键安装布局可直接改 `config.toml` 后重启 Cubelet。Cubelet 不会自动搬迁已有工件；切换到新路径前，需要先让受影响的缓存或内核文件在新路径可用。已有 snapshot 还必须继续让历史工件路径可访问（例如通过部署层软链），或者重建相关 snapshot，因为 snapshot 元数据保存了 kernel 和 ext4 工件的绝对路径。旧 cbri 插件中的 `image_base_path` 和 `kernel_base_path` 不再作为工件路径来源，请改在 images 插件段配置工件路径。如果旧字段中有自定义值，应先把需要保留的值复制到 images 插件段，再删除或更新旧字段。

`cubelet config dump` 和 `cubelet config migrate` 会把解析后的工件路径写成显式的 `image_base_path` 和 `shared_kernel_path`。使用导出的配置文件后，如需调整路径，应修改这两个显式字段；只修改 `cubetool_base_dir` 不会覆盖它们。

## CubeMaster 配置项 {#cubemaster-settings}

路径：`/usr/local/services/cubetoolbox/CubeMaster/conf.yaml`（one-click 包内来自 `configs/single-node/cubemaster.yaml`）。

`cubelet_conf` 段中的主要超时字段：

| 配置项 | 说明 |
|--------|------|
| `default_timeout_insec` | 客户端**不传** `timeout` 时，集群默认的**沙箱空闲 TTL**（秒）。**未配置或 `<= 0` 表示不设集群级空闲超时**（沙箱不会因空闲被自动回收，除非客户端显式传 `timeout`）。仓库默认为 `-1`，即“无集群默认”。生产环境若需自动回收未带 TTL 的沙箱，可改为正数（如 `300`）。 |
| `create_timeout_insec` | 仅限制创建/调度 RPC 的截止时间，**不是**沙箱空闲 TTL。未配置时默认 `600`。 |
| `common_timeout_insec` | CubeMaster 访问 Cubelet 的通用 RPC 超时（非 create 专用）。 |
| `create_image_timeout_insec` | CubeMaster 调用单个计算节点**下载镜像**的超时时间。它包含下载、校验和保存 rootfs artifact 的时间。大镜像、低带宽或磁盘较慢时可适当调大。默认值 `300`（秒）。 |
| `app_snapshot_timeout_insec` | CubeMaster 调用单个计算节点**创建模版**的超时时间。它包含制作模版时启动临时虚拟机、等待 readiness probe、保存内存和磁盘状态、清理临时虚拟机并返回结果的总时间。未配置或配置为非正数时，使用默认值 `300`（秒）。网络较差或模版较大时可适当调大。|

下载镜像和创建模版的 timeout 相互独立，分别从对应 RPC 发起时开始计时。配置示例：

```yaml
cubelet_conf:
  create_image_timeout_insec: 300
  app_snapshot_timeout_insec: 600
```

修改上述任一 CubeMaster 配置后，需要重启 CubeMaster：

```bash
sudo systemctl restart cube-sandbox-cubemaster.service
```

相关说明见[沙箱生命周期 — 设计与运维要点](lifecycle.md#集群默认空闲超时default_timeout_insec)。

## 查看日志

CubeSandbox 有多种日志来源，其中也包括各组件自己的容器内日志。宿主机侧主要有以下两个入口：

| 来源 | 包含什么 | 在哪里看 |
|---|---|---|
| **业务行为日志（推荐入口）** | 请求、调度决策、stat、audit、VMM 启动过程 | **`/data/log/<Module>/`** |
| 启动期日志 | systemd 拉起 / hook / ExecStartPost / 退出码 / 容器 build 输出 | `journalctl -u <unit>` |

### `/data/log/` 业务日志（重点）

> ⚠️ Cubelet / CubeMaster / CubeAPI / CubeShim / VMM 的「业务请求 + 统计 + 审计 + VMM 创建过程」日志**全部都写到 `/data/log/`**，**不会**进 journalctl，请直接读文件。

| 模块 | 目录 | 主要文件 |
|---|---|---|
| Cubelet | `/data/log/Cubelet/` | `Cubelet-req.log`（请求）<br>`Cubelet-stat.log`（指标/统计）|
| CubeMaster | `/data/log/CubeMaster/` | `cubemaster-req.log` |
| CubeAPI | `/data/log/CubeAPI/` | `cube-api-YYYY-MM-DD.log`（按天滚动） |
| CubeShim | `/data/log/CubeShim/` | `cube-shim-req.log`、`cube-shim-stat.log` |
| Hypervisor (VMM) | `/data/log/CubeVmm/` | `vmm.log`（每次创建沙箱都会写 VMM 日志）|
| cubestord | `/data/log/cubestor/` | `cubestord.log`（Cubestor 存储数据面；小时轮转，见下文）|
| cube-proxy | `/data/log/cube-proxy/` | `error.log`、`access.log`（见下文）|

常用命令：

```bash
# 跟踪 Cubelet 收到的请求
sudo tail -F /data/log/Cubelet/Cubelet-req.log

# 跟踪 CubeAPI（E2B 兼容层）按天滚动的日志
sudo tail -F /data/log/CubeAPI/cube-api-$(date +%F).log

# 沙箱启动慢 / 启动失败：看 VMM 日志
sudo tail -200 /data/log/CubeVmm/vmm.log
```

### CubeShim 和 VMM 日志轮转

CubeShim 和 VMM 运行期间会保持日志文件打开。CubeShim 通过内部每 30 分钟轮转事件 reopen。VMM 控制线程自己持有 monotonic `timerfd`，每小时发出已有的 `LOG_CTRL_REOPEN` 控制记录。reopen 由固定周期驱动：宿主机执行“`rename` + `create`”后，会在下一次计划中的 reopen 时切换到新文件，而不是在任意一次写入时立即检测。该定时器由 VMM 控制线程持有，不依赖延迟 logger 初始化，也不会由 vCPU/API 线程创建。因此宿主机侧仍应按小时执行轮转，并使用“`rename` + `create`”方式，不要使用 `copytruncate`。

一键部署会安装 `/etc/cube-sandbox/logrotate.d/cubesandbox`，并启用每小时的 `cube-sandbox-logrotate.timer`。安装器会先校验新策略，再替换线上文件；校验失败时保留线上策略，并且不启用新的 timer。该文件由安装器管理，每次安装或升级都会覆盖。已有的 `/etc/logrotate.d/cubesandbox` 会被移到 `/etc/cube-sandbox/legacy-cubesandbox.bak.<epoch>`。

Kubernetes / Helm 仍需手工安装：把下面的示例保存为 `/etc/logrotate.d/cubesandbox`，并确保宿主机每小时执行一次 `logrotate`；发行版默认的每日任务只能按天轮转。

```text
/data/log/CubeVmm/vmm.log /data/log/CubeShim/*.log {
    su root root
    hourly
    rotate 24
    missingok
    notifempty
    compress
    delaycompress
    create 0640 root root
}
```

按每小时执行一次计算，`rotate 24` 约保留 24 小时日志，可按实际保留周期调整。`delaycompress` 会将最新的轮转文件延迟一个周期压缩，因为 writer 在下一次计划中的 reopen 之前可能仍使用旧 fd。CubeShim 每 30 分钟触发一次内部事件，VMM 控制线程每小时发送一次 reopen 控制事件。不需要 `postrotate` 信号或重启服务；该策略保证宿主机侧 retention 有界，但不承诺对任意手工轮转立即响应，也不支持 `copytruncate`。

示例使用 `root root`，因为随附的一键部署 systemd 服务以 root 运行。如果 CubeShim 或 VMM 使用其他账号运行，请把 `su` 的 user/group 和 `create` 的 owner/group 都改成对应账号；否则 logrotate 无法切换身份，新建文件也可能无法被 reopen。
示例中的 `0640` 只适用于 `logrotate` 创建的文件；CubeShim 和 VMM writer 本身仍遵循进程的 umask。

`cubestord` 的日志 `/data/log/cubestor/cubestord.log` 使用**同一个**策略文件和定时器（追加在上面的路径列表里），因此轮转周期、保留份数、`rename` + `create` 方式都与 CubeShim/VMM 一致。它虽然也长期持有 append 描述符，但和 VMM 不同，会每秒检查一次路径的 inode：宿主机完成 `rename` + `create` 后，下一次写入即落到新文件，因此不需要信号触发 reopen，同样**不能使用 `copytruncate`**（否则会从截断前的偏移继续写，留下前段空洞）。该路径由 `cubestor.conf` 的 `log-file` 决定；一键部署在 `ONE_CLICK_ENABLE_CUBESTOR=1` 时随其它组件一起创建目录，若手工改动 `log-file`，需要同步修改策略文件里的对应路径。

### S3lvol 日志轮转

当 `ONE_CLICK_ENABLE_S3LVOL=1` 时，同一个安装器会把 `/etc/cube-sandbox/logrotate.d/s3lvol` 加入共享 timer。它在 `RCOW_LOG` 解析结果（默认 `/data/log/rcow/s3lvol_tgt.log`）达到 256 MiB 时轮转，保留 8 个归档，并使用 `copytruncate` 配合延迟压缩。该服务使用私有状态文件 `/var/lib/cube-sandbox-logrotate/status` 读取策略目录；发行版自带的每日任务不会读取这个文件。禁用 S3lvol 并重新执行安装器只会移除它自己的策略。该 timer 是宿主机级别的，跨角色停机 / 升级仍然存在，只有卸载才会移除。

安装器会在替换线上策略前校验每个候选策略。被拒绝的候选会保存在策略目录之外，原有线上策略保持不变。两份策略相互独立：如果存储策略无法渲染（例如 `RCOW_LOG` 是相对路径）或被拒绝，只有它被跳过，CubeShim/VMM 策略和 timer 仍会安装。被拒绝的 CubeShim/VMM 策略则不会动已有的 timer。`ONE_CLICK_LOGROTATE_BIN` 可以指定自定义可执行文件；如果它不存在，查找顺序会回退到 PATH、`/usr/sbin/logrotate`，最后是 `/usr/bin/logrotate`。

存储策略的 `firstaction` 钩子要求有空间容纳完整副本、对上一个归档延迟压缩，并且在使用源文件系统时至少保留 1 GiB、归档在单独文件系统时至少保留 512 MiB。`firstaction` 在 logrotate 重命名或压缩任何归档之前运行，因此空间不足会跳过该条目，使它的日志和已有归档都保持不变。`RCOW_LOG_RESERVE_BYTES` 可以提高保留量，但不能降低下限。这是一项检查，不是针对并发写入的预留。`copytruncate` 可能丢失在活动日志被复制和截断期间写入的日志行 —— 对于繁忙磁盘上的大日志，这可能耗时数秒；它不会修改 WAL 或卷内容。

设置 `RCOW_LOG_ARCHIVE_DIR` 可选择归档根目录。按日志来源分子目录可以让不同日志彼此分开，子目录被删除后会重建。路径和保留设置在安装时写入 `.one-click.env`，因此策略与存储服务对日志路径的认定一致；修改后需重新运行 `install.sh`。`RCOW_LOG_RESTART_RETAIN` 则不同：它由 `rcow_start.sh` 在归档上一次运行的日志时读取，保留最新的 N 个带时间戳的重启日志（一键部署默认 8 个）。每次启动都会写一个，包括每次崩溃重启，所以崩溃循环的目标每隔几秒就会多一个。显式设置为空值会保留全部。周期性轮转从不扫描或删除重启归档。

对于已经过大的日志，请在磁盘 IO 可接受时安排首次复制。停掉共享 timer，等待正在进行的轮转结束，然后用相同的状态和空间守卫只对存储策略强制执行一次：

```bash
sudo systemctl stop cube-sandbox-logrotate.timer
while sudo systemctl is-active --quiet cube-sandbox-logrotate.service; do
    sleep 1
done
sudo install -d -m 0755 /var/lib/cube-sandbox-logrotate
sudo /usr/sbin/logrotate --force \
    --state /var/lib/cube-sandbox-logrotate/status \
    /etc/cube-sandbox/logrotate.d/s3lvol
```

如果 `ONE_CLICK_LOGROTATE_BIN` 指定了其他可执行文件，请使用 `systemctl cat cube-sandbox-logrotate.service` 显示的路径，而不是 `/usr/sbin/logrotate`。重启 timer 前，检查命令的退出状态，并查看策略 `olddir` 目录中新生成的 `.1` 归档。如果因空间不足被拒，请释放空间或选择更大的归档文件系统并重新运行安装器；不要手工截断源文件。复制成功后重启 timer：

```bash
sudo systemctl start cube-sandbox-logrotate.timer
sudo systemctl list-timers cube-sandbox-logrotate.timer
sudo journalctl -u cube-sandbox-logrotate.service -n 30
```

没有「旧日志过大 → 拒绝 → 循环」的机制、bootstrap 确认文件，也没有固定复制超时。不手工做首次轮转时，下一次按大小触发的定时检查会使用同一套带守卫的策略，对过大日志同样生效。整个过程中存储服务一直在运行；共享 timer 仅在运维操作的短暂步骤中暂停。

Kubernetes 宿主机托管部署可以复用一键包中的 `scripts/logrotate/s3lvol` 和 `s3lvol_policy.py`，并传入解析后的宿主机日志路径。它们必须自行安装 helper 和策略，并显式安排宿主机侧调度；本次改动不会为 Kubernetes 添加调度。

### `journalctl` 启动期日志

journalctl 看的是**进程被 systemd 拉起到稳定运行（或失败退出）期间**的 stdout/stderr，主要用于：

- 启动失败的退出码 / 异常信息
- ExecStart / ExecStartPost / ExecStop 各 hook 的输出
- 容器拉镜像、`docker build` / `apk update` 等失败信息
- 服务被自动重启的次数与原因

```bash
# 最近 200 行
sudo journalctl -u cube-sandbox-cubelet.service -n 200 --no-pager

# 实时追踪
sudo journalctl -u cube-sandbox-cubemaster.service -f

# 看「上次启动以来」全部
sudo journalctl -u cube-sandbox-cube-api.service -b
```

::: warning journalctl 里没有业务请求日志
进程跑稳之后的 stdout/stderr 输出非常少，因为各组件都把业务日志直接写到 `/data/log/<Module>/`。如果你想看「最近一小时谁创建了沙箱」，**journalctl 是错的入口**，请去 `/data/log/CubeMaster/cubemaster-req.log` 或 `/data/log/Cubelet/Cubelet-req.log`。
:::

### cube-proxy 宿主机日志

`cube-proxy` 是基于 OpenResty 的 nginx 容器。一键部署会将宿主机目录 `/data/log/cube-proxy/` bind mount 到容器内同一路径，容器重启后日志仍然保留，可以直接从宿主机读取：

```bash
sudo tail -200 /data/log/cube-proxy/error.log
sudo tail -200 /data/log/cube-proxy/access.log
```

容器内仍使用同一个 `/data/log/cube-proxy/` 路径，不需要重新构建镜像。

### 一键打包诊断信息

如果要拿一整套日志去问社区或提 issue，用内置的诊断收集脚本：

```bash
sudo /usr/local/services/cubetoolbox/scripts/cube-diag/collect-logs.sh
```

它会把以下内容统一收集到 `cube-diag-<时间戳>/` 目录下：

- `/data/log/CubeMaster|Cubelet|CubeAPI|CubeShim|CubeVmm/` 的 tail
- `/data/log/cube-proxy/` 下的 access/error 日志
- `dmesg` / 进程列表 / 端口 / 挂载 / cgroup / cpuinfo 等环境快照
- 主要配置文件（敏感信息已脱敏）

打包后整体上传：

```bash
tar czf cube-diag-<ts>.tar.gz cube-diag-<ts>/
```

支持选择性收集，例如只取 cubelet + dmesg：

```bash
sudo /usr/local/services/cubetoolbox/scripts/cube-diag/collect-logs.sh \
  --module cubelet --module dmesg --lines 500
```

完整选项见 `--help`。

## 常用运维动作速查

| 我想干什么 | 命令 |
|---|---|
| 列出当前角色全部 cube 服务 | `systemctl --no-legend list-units 'cube-sandbox-*'` |
| 查看某个服务状态 | `systemctl status cube-sandbox-<service>.service` |
| 查看某个 target 的依赖图 | `systemctl list-dependencies cube-sandbox-control.target` |
| 启动 / 停止 / 重启单个服务 | `systemctl {start\|stop\|restart} cube-sandbox-<service>.service` |
| 启动 / 停止 / 重启整组 | `systemctl {start\|stop\|restart} cube-sandbox-{control,compute}.target` |
| 看启动失败原因 | `journalctl -u cube-sandbox-<service>.service -n 200 --no-pager` |
| 实时跟踪启动期日志 | `journalctl -u cube-sandbox-<service>.service -f` |
| 重置 failed 计数 | `systemctl reset-failed cube-sandbox-<service>.service` |
| 跑一轮健康检查 | `sudo /root/cube-sandbox-one-click-*/smoke.sh`<br>或 `sudo /usr/local/services/cubetoolbox/scripts/one-click/quickcheck.sh` |
| 完整下线 | `sudo /root/cube-sandbox-one-click-*/down.sh` |
| 收集诊断包 | `sudo /usr/local/services/cubetoolbox/scripts/cube-diag/collect-logs.sh` |

## 典型故障排查路径

### 沙箱创建失败 / 超时

按下面的顺序逐层排查：

1. **角色 target 是否 active**

   ```bash
   sudo systemctl status cube-sandbox-control.target
   ```

2. **跑一轮健康检查**

   ```bash
   sudo /root/cube-sandbox-one-click-*/smoke.sh
   ```

3. **CubeAPI 是否收到请求**

   ```bash
   sudo tail -F /data/log/CubeAPI/cube-api-$(date +%F).log
   ```

4. **CubeMaster 调度链路**

   ```bash
   sudo tail -F /data/log/CubeMaster/cubemaster-req.log
   ```

5. **节点（Cubelet）是否在线、是否收到调度**

   ```bash
   curl http://127.0.0.1:3010/internal/v1/nodes
   sudo tail -F /data/log/Cubelet/Cubelet-req.log
   ```

6. **VMM 启动是否报错**

   ```bash
   sudo tail -200 /data/log/CubeVmm/vmm.log
   ```

### 服务一直 `activating (start-post)` 起不来

```bash
sudo systemctl status cube-sandbox-<service>.service
sudo journalctl -u cube-sandbox-<service>.service -n 200 --no-pager
```

常见根因：

- 容器镜像构建依赖外网（如 `cube-proxy` 的 `apk update`）暂时不可达 → 检查网络，或参阅[部署相关排障](./troubleshooting/deployment.md)
- `ExecStartPost` 健康端口超时（端口被占用 / 上游服务还没起来）
- 对 `cube-sandbox-cube-proxy.service`，`CUBE_PROXY_HTTP_PORT` 与 `CUBE_PROXY_GRPC_PORT` 是 systemd 启动后 TCP 检查所关注的 nginx 监听端口。`CUBE_PROXY_HOST_PORT` 已废弃且会被忽略；如果需要改 HTTP 检查端口，请改 `CUBE_PROXY_HTTP_PORT`。
- `/data/log` 或 `/data/cubelet` 目录不存在 / 权限不对 / XFS 挂载错位

### Dashboard / API 无法访问

```bash
# WebUI 容器是否在跑
sudo systemctl status cube-sandbox-webui.service
sudo ss -lntp 'sport = :12088'

# CubeAPI 是否在监听
sudo systemctl status cube-sandbox-cube-api.service
sudo ss -lntp 'sport = :3000'
```

## 附录

### 重要路径速查

| 用途 | 路径 |
|---|---|
| 安装目录 | `/usr/local/services/cubetoolbox/` |
| 运行期环境文件 | `/usr/local/services/cubetoolbox/.one-click.env` |
| systemd unit 安装位置 | `/etc/systemd/system/cube-sandbox-*` |
| systemd helper 脚本 | `/usr/local/services/cubetoolbox/scripts/systemd/*.sh` |
| **业务日志（核心入口）** | **`/data/log/<Module>/`** |
| Cubelet 容器层存储（XFS） | `/data/cubelet/` |
| 沙箱镜像 / 快照 | `/data/cube-shim/disks/`、`/data/snapshot_pack/disks/` |
| systemd PID 文件 | `/run/cube-sandbox-systemd/` |

### 角色与服务对照

| 服务 | `control` 节点 | `compute` 节点 |
|---|:-:|:-:|
| `mysql` / `redis` / `minio` | ✅ | — |
| `cubemaster` | ✅ | — |
| `cube-api` | ✅ | — |
| `cubeops` / `cube-templatecenter` | ✅ | — |
| `webui` | ✅ | — |
| `cube-proxy` / `coredns` / `dns` | ✅ | — |
| `cubelet` | ✅ | ✅ |
| `cube-egress` / `cube-egress-net` | ✅ | ✅ |
| `ops-agent` | ✅ | ✅ |
| `jfs` / `s3lvol`（可选，门控） | ✅ | ✅ |

### 相关文档

- [快速开始](./quickstart.md) — 安装入口
- [多机集群部署](./multi-node-deploy.md) — 计算节点的服务子集
- [CubeMaster 调度器配置参考](./cubemaster-scheduler-config.md) — 节点选择、quota、label、评分和 template redo
- [部署相关排障](./troubleshooting/deployment.md) — XFS / 网段冲突等环境问题
- [模板相关排障](./troubleshooting/templates.md) — 模板创建相关问题
