---
title: "AdataClaw 沙箱演进：从进程级 Sandbox 到 CubeSandbox 私有化落地实战"
date: 2026-12-18
author: 于鹏
description: "腾讯广告 AData 平台的 AdataClaw 沙箱从进程级软隔离切换到 CubeSandbox MicroVM 硬件级隔离：一周 8,094 次命令拦截归零，被拦截卡 3 分钟的同类任务 16 秒完成。架构原则是“执行环境无状态，状态由宿主 VFS 承载”；本文完整记录了迁移收益量化、私有化部署 9 个关键问题的解法。目前系统工作日每天创建 6-7 万实例，连续运行 4 个月无沙箱自身故障。"
featured: false
---

# AdataClaw 沙箱演进：从进程级 Sandbox 到 CubeSandbox 私有化落地实战

**作者**｜腾讯广告 AData 平台高级工程师 于鹏

**编者按**｜此前，腾讯广告 AData 平台的 AdataClaw 沙箱基于进程级软隔离建设，依赖命令白名单拦截危险操作。这类拦截的代价长期被低估：线上统计显示，一周内有 8,094 次执行被拦截，被禁清单里包括 date、cd 这样的普通命令；模型拿到报错后不断换方式重试，以 for 命令为例，会话耗时 3 分钟仍未解决。

今年起 AdataClaw 切换至 CubeSandbox 的 MicroVM 硬件级隔离，命令全部放开，同类任务 16 秒完成。本文完整记录了这次迁移：迁移收益的量化、“执行环境无状态，状态由宿主 VFS 承载”的架构原则、私有化部署中遇到的问题。目前系统工作日每天创建 6-7 万实例。对评估沙箱迁移与准备私有化部署的团队，本文具有直接参考价值。

### 背景：为什么要切换

AdataClaw 沙箱是腾讯广告 AData 平台为大模型 Agent、数据分析任务提供的安全代码执行后端，需同时满足强隔离、会话连续性、可观测可治理、多租户共享四个需求。

原有 v1 进程级沙箱基于 FastAPI + multiprocessing.Pool 构建：Python 通道走 IPython InteractiveShell，Bash 通道走 asyncio.subprocess，两个通道共享同一 session 文件目录。隔离主要依托三种手段：命令白名单、危险代码扫描、用户降权。

![原进程级沙箱架构](./assets/2026-12-18-adataclaw/01-process-sandbox.jpg)

*图 1：原进程级沙箱架构*

该方案在三个维度同时触顶。一是隔离强度：软隔离可拦截常规误操作，却无法阻止容器逃逸与内核漏洞利用；内核共享意味着一次逃逸即波及宿主机上全部用户。二是爆炸半径：单个用户耗尽内存或 CPU，整个共享容器同时受影响。三是运维复杂度：白名单需要维护，用户池需要管理，权限修补需要持续开发，每一项都是长期投入。

因此我们 v2 中，将沙箱方案切换至 CubeSandbox + 宿主机 host-mount 的架构。

![切换至 CubeSandbox 后的架构](./assets/2026-12-18-adataclaw/02-cubesandbox-architecture.jpg)

*图 2：切换至 CubeSandbox 后的架构*

下图展示了从 Agent 发起调用，到宿主下载制品、创建沙箱并挂载、执行、对比并上传制品的完整流程。

![Agent 调用沙箱执行流水线](./assets/2026-12-18-adataclaw/03-agent-pipeline.jpg)

*图 3：Agent 调用沙箱执行流水线*

### 一、切换后核心收益——隔离从软变硬之后，工程的形状变了

#### 1.1 安全边界：从审计逻辑到硬件隔离

| 维度 | 进程级 Sandbox（共享容器+软隔离） | CubeSandbox（MicroVM 级硬件级隔离） |
|:---|:---|:---|
| 隔离机制 | 同容器多用户，靠 setuid/setgid 降权 + sandbox 用户池 | 每会话独立 MicroVM，硬件级隔离 |
| 内核 | 内核共享，容器逃逸/内核漏洞直接打穿宿主所有用户 | 内核独立，逃逸只影响自己那台 MicroVM |
| 文件系统 | 共享，靠 mode 0700 + chown 防互看 | 文件系统私有，物理隔离 |
| namespace | 共享 PID/IPC/network namespace | 全部独立 |

资源边界与故障爆炸半径也一并收敛：内存/CPU 达到上限后 OOM-kill 的是整个 VM，不影响相邻实例；--writable-layer-size 1G 是 VM 级限制，磁盘写满仅影响该 VM 自身；内核 panic 的影响面从“整个节点宕机”收敛为“单 VM 宕，其他用户无感”。

#### 1.2 防御性代码移除：约省去原 bash.py 的一半

VM 级隔离后，那部分“为了在共享容器里活下去”的防御性代码可整体移除，约占原 bash.py 的一半。主要包括：BashCommandAuditor 命令白名单审计、DangerousCodeDetector 危险代码扫描、sandbox_user_manager 用户池、SceneCapture/ResourceSampler、全局并发闸门 asyncio.Semaphore(6)，以及各类 chown/chmod 权限修补等。

重构后，bash.py 从 12 步降到 7 步，bash_executor.py 从 339 行降到约 135 行。同时，沙箱放开了全部 Linux 操作命令，用户可自由安装应用程序与组件。这在进程级沙箱下无法实现，因为所有用户共享同一个 Python 执行环境，任何用户的装包操作都会影响他人。

#### 1.3 实测数据：拦截放开带来真实效率提升

拦截的代价有多大？我们统计了线上进程级沙箱一周的数据：被拦截的执行合计 8,094 次，其中 Forbidden operation 5,210 次、Command not allowed 2,884 次。

Forbidden operation 明细 Top：绝对路径访问 3,667 次（70.4%）、heredoc 注入 752 次（14.4%）、进程替换 391 次（7.5%）。Command not allowed 中被禁最多的是 date 2,243 次（77.8%）、cd 144 次（5.0%）、sleep 126 次（4.4%）、pwd 117 次（4.1%）。

这些拦截真正的代价是模型的反复重试。以 for 命令为例，进程级沙箱因命令被拦截会让模型反复重试各种方式，最终会话耗时 3 分钟未解决；CubeSandbox 放开后会话整体仅 16s。这些拦截会让模型反复重试，增加会话轮次、整体任务耗时与 token 消耗。

#### 1.4 架构关键设计：VFS 与执行环境彻底分离

我们将架构核心原则定为：执行环境无状态、一次性；状态完全由宿主机的 session VFS 承载，并由此获得四个连锁收益：

- **状态与算力解耦**：沙箱崩溃、超时或被销毁，数据仍完整保留。
- **凭证最小化获得物理前提**：ARTIFACT_PRIVATE_KEY 等敏感 secret 永不进入沙箱。
- **沙箱模板可复用**：模板无业务逻辑、密钥、用户数据，一份模板服务全部租户。
- **降权链路被消灭**：宿主侧预先 chown 1000:1000，不再依赖 sidecar/sudo/setuid。

敏感数据防泄露方案沿该原则展开：文件先下载至宿主机指定目录；沙箱创建后，工作目录挂载至该目录执行任务；结束后由宿主机对比文件变化并上传。沙箱只负责执行，不承担制品的下载与上传，JWT 密钥等敏感信息不落地。API Key 等凭证由 CubeEgress 托管，在出站请求时注入。

### 二、私有化部署实践中的关键问题与解法

以下是我们私有化部署 CubeSandbox 过程中所踩到的一些“坑”，按部署推进顺序整理，每个问题都按「现象 → 根因 → 解法」组织，供后续私有化部署参考。

#### 问题 1：glibc 版本不满足，只能重装操作系统

- **现象**：当时内核 PVM 化已全部完成，运行 install.sh 时，安装预检才报出 glibc 版本不满足（CubeSandbox v0.5.1 要求 ≥ 2.31）。此时内核已经改完，只能重装 OS。
- **经验**：内核与磁盘准备之前，开工第一条命令先执行 ldd --version，仅此一条即可省去整轮返工。

#### 问题 2：/data/cubelet 必须是 XFS 文件系统

- **现象**：install.sh 报 ERROR: The filesystem that will host /data/cubelet is on '/data/cubelet' (type: ext4), which is not XFS。
- **解法**（建议在 PVM 化之前、重装系统之后就处理）：格式化数据盘为 XFS 并挂载，mkfs.xfs -f -m reflink=1,crc=1 /dev/vdb1，再通过 blkid 取 UUID 写入 /etc/fstab 持久化，然后 mount -a。

实操中有一个细节：mkfs 可能报 /dev/vdb contains a mounted filesystem。需先用 fuser -mv /data 定位占用进程（常见为 dockerd），停止 docker 后 umount /data；仍被占用则使用 umount -l，再格式化挂载，最后 systemctl start docker。

若系统盘空间充足且默认即为 XFS，另有备选方案：停 cube 服务 → 在 XFS 上建目录 → rsync 迁移现有数据 → mount --bind → 验证 reflink=1 → 写入 fstab 持久化 → 重新安装。

#### 问题 3：默认网络 CIDR 与既有主机路由冲突

- **现象**：install.sh 报 ERROR: default CubeSandbox network CIDR '192.168.0.0/18' conflicts with existing host network（route 192.168.0.0/16）。
- **解法**：修改 .env 中 CUBE_SANDBOX_NETWORK_CIDR=172.18.0.0/18。实际部署中，调整该 CIDR 后冲突消除。官方排障文档 docs/guide/troubleshooting/local-network-cidr-conflict.md 还说明了：修改网段之前，需要先清理残留的 cube-dev 网卡。

#### 问题 4：DNS 无法解析内网域名

- **背景**：CubeSandbox 默认 DNS 解析无法解析内网域名，需替换 DNS server 保证内外网都能解析。
- **解法**：修改 /usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml 中 default_dns_servers 为内网 DNS，随后 systemctl restart cube-sandbox-cubelet.service，并重新创建 tpl。除修改 Cubelet 全局配置外，也可以在建模板时单独指定 DNS：cubemastercli template create-from-image --dns，或用 SDK 的 Template.build（#485 加入），这样不会影响其他模板。
- **关键点**：创建模板（tpl）时会把 default_dns_servers 一并打包。仅修改宿主机配置，新创建的 sandbox 无法生效，修改后必须重建 tpl。

另外 /etc/resolv.conf 会被 NetworkManager/reboot 反复重置为公有云 nameserver，导致安装时网络不通；安装前改成内外网均可访问的 nameserver，全部完成后执行 chattr +i /etc/resolv.conf 加锁。注意，加锁会让 NetworkManager 和 DHCP 后续的更新失败，更稳妥的做法是在 NetworkManager 里配置 dns=none。

#### 问题 5：host-mount 提示不在允许的挂载前缀内

- **现象**：sandbox 创建失败，报错 ApiError: CubeMaster returned error code 130400: "host-mount" entry[0]: hostPath "/data/sandbox/sessions/..." is not within an allowed mount prefix。
- **解法**：编辑控制节点 /usr/local/services/cubetoolbox/CubeMaster/conf.yaml，在 extra_conf 下添加 allowed_host_mount_prefixes: - /data/sandbox/ 等前缀，然后 systemctl restart cube-sandbox-cubemaster.service。
- **实战提醒**：升级 CubeSandbox 0.5.1 后曾就该问题反复排查，要点是该配置位于 CubeMaster 而非 Cubelet 的配置文件。

#### 问题 6：WEBUI 端口调整

install 之后端口已按 env 写入 compose 与健康检查地址。若要改端口，需停 cube-sandbox-webui.service → 清理残留容器与网络 → sed 修改 /usr/local/services/cubetoolbox/webui/docker-compose.yaml 端口 → 同步改 .one-click.env 的 WEB_UI_HOST_PORT → 重启。更快的做法是更新 env 后重新安装、提示选择 N 不保留已部署配置。

#### 问题 7：Python 启动耗时偏长——自定义镜像 PYTHONPATH 影响

- **现象**：Cube 沙箱执行简单 Python 命令耗时 3-4 秒，但 bash 命令正常。
- **根因**：自定义基础镜像中 PYTHONPATH 配置导致每次启动时尝试 import matplotlib。
- **解法**：移除基础镜像 PYTHONPATH 中的相关配置后问题解决；后续进一步精简 PYTHONPATH 配置，脚本执行耗时显著降低。

#### 问题 8：CFS 挂载导致文件操作性能下降

- **现象**：某任务整体耗时从 25 分钟增加到 114 分钟，其中沙箱耗时从 10 分钟增加到 74 分钟。
- **根因**：CFS 文件操作性能下降。大量小文件读写要经过 virtio-fs，再走网络存储，两层延迟叠加。
- **解法**：取消 CFS 挂载、切换到本地磁盘操作，文件操作性能恢复到进程级沙箱水平；同时部署磁盘扩容和实时清理机制，并新增会话目录清理脚本（/opt/scripts/cleanup_sandbox.py，每日 4:03 日常清理、每 7 分钟自动清理）。

#### 问题 9：环境变量注入与出口网络配置

这里有两个与官方 e2b 的**差异点：**

**其一是环境变量。**通过 e2b SDK 的 envs 参数传入的环境变量，不会注入到容器的 entrypoint 进程，只有经 envd 执行的命令（如 commands.run）能读到，这与 E2B 的语义一致。我们的业务需要 entrypoint 进程也能读到这些变量，因此自行开发了环境变量注入功能，策略为整体替换而非叠加。

**其二是出口网络。**配置链路为：修改 cubelet 的 conf.yaml DNS 配置保证内网 DNS 解析 → 重启 cubelet → 重新创建 tpl → 创建沙箱时设置 allow_internet_access 与 network.allow_out 白名单。

我们对外提供的沙箱默认禁止出网，按白名单放行（allow_internet_access=False 加 allow_out）。另外有两点对上游的反馈：CubeEgress 做 HTTPS 凭证注入，需要启用 CubeEgress，并且模板要带上 Cube 根证书（默认 --with-cube-ca 会打进模板）。

### 三、经验沉淀总结

- **开工第一条命令执行 ldd --version**：glibc 决定 OS 选型，不匹配就得整轮重装。
- **重装后先规划磁盘**：/data 格式化为 XFS（reflink=1,crc=1）再 PVM 化，顺序反了要回退重来。
- **网络三件套提前配**：CIDR 避开既有路由、cubelet 的 default_dns_servers 改内网 DNS 并重建 tpl；/etc/resolv.conf 用 chattr +i 加锁。
- **挂载白名单改在 CubeMaster：**extra_conf.allowed_host_mount_prefixes 位于 CubeMaster 的配置文件，不在 Cubelet。
- **敏感数据不外泄靠架构**：凭证留守 API 进程 + CubeEgress 出站注入，沙箱内物理不可获取。
- **自定义镜像要瘦身**：PYTHONPATH 里多余的 import 会拖慢每次启动。
- **对外沙箱默认禁止出网，按白名单放行**。

### 四、落地规模和实测数据

7 月，我们在 IDC 环境正式灰度上线，次日进入灰度观察阶段，将已有的 Agent 生成代码在 Cube 沙箱运行。灰度覆盖 400 余用户期间，累计创建 9k+ 次实例，最高每分钟并发 70+ 次 create。

8 月初全量后，峰值达每分钟创建 200 个实例，日均创建 4-5 万。实例规格 1 核 2G，存活一般不超过 3 分钟。

至 9 月，工作日每天创建 6-7 万个沙箱实例，采用用完立即销毁策略。

在资源成本上，虽与原进程级沙箱相比，机器资源成本有所上升，但这是 MicroVM 硬件级隔离的固有开销。而资源消耗由生命周期策略控制，即沙箱执行完命令后立即销毁，会话状态由宿主机 VFS 承载，不随实例留存。

生产可用性上，系统至今已连续运行 4 个月，期间未出现由沙箱自身导致的故障。历史上仅有的两次故障均由 CFS 挂载引起，即问题 8 所述场景；切换到本地磁盘后，该问题未再复现。沙箱创建成功率也接近 100%。
