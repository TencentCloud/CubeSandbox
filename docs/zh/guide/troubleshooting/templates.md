---
title: 模板相关排障
lang: zh-CN
---

# 模板相关排障

| 标题 | 描述 | 相关 Issues |
| --- | --- | --- |
| 自定义模板制作 `tpl create-from-image` 总是超时 | 两类主因：① 自定义镜像没有启动 `--probe` / `--probe-path` 配置的 HTTP 服务（使用 `envd` 的镜像通常配置为 `49983/health`）；② 在 AWS EC2 等嵌套虚拟化环境部署，受 XSAVE 等指令集缺失导致 MicroVM panic、嵌套页错误慢启动撞 `VsockServerReady` / probe budget。解法是先在本地验证配置的 HTTP probe；镜像需要 `envd` 时按 [自定义模板镜像](../tutorials/bring-your-own-image.md) 准备；嵌套虚拟化场景切到 PVM。 | [#312](https://github.com/TencentCloud/CubeSandbox/issues/312), [#95](https://github.com/TencentCloud/CubeSandbox/issues/95), [#94](https://github.com/TencentCloud/CubeSandbox/issues/94), [#161](https://github.com/TencentCloud/CubeSandbox/issues/161), [#253](https://github.com/TencentCloud/CubeSandbox/issues/253) |
| 模板制作因 RPC deadline 失败 | 修改 timeout 前先检查 job phase：`DISTRIBUTING` 由 `create_image_timeout_insec` 限制，`CREATING_TEMPLATE` 由 `app_snapshot_timeout_insec` 限制。应先检查节点健康、剩余磁盘空间、网络连通性和 Cubelet 日志，避免单纯调大 timeout 掩盖故障节点；确认只是正常操作较慢后，再修改 CubeMaster `cubelet_conf` 中对应的值并重启 CubeMaster。 | [CubeMaster 配置项](../service-management.md#cubemaster-settings) |
| 磁盘空间不足导致模板制作失败 | 制作模板时需要把 OCI 镜像解压并写入到磁盘文件，会占用大量临时空间。当 `/tmp`、`/data/cubelet` 或 `/usr/local/services/cubetoolbox/` 所在分区空间不足时，模板可能卡在 `UNPACKING` / `BUILDING_EXT4` 阶段，或表现为 mkfs.ext4 校验和不匹配、inode 类型冲突等错误。 | [#240](https://github.com/TencentCloud/CubeSandbox/issues/240), [#251](https://github.com/TencentCloud/CubeSandbox/issues/251) |
| 沙箱网段和局域网冲突导致创建模板超时 | one-click 部署默认沙箱网段是 `192.168.0.0/18`。如果宿主机局域网也使用 `192.168.1.x`，Cube 可能给沙箱分配到和真实局域网重叠的 IP 导致模板创建或端口探测以 `context deadline exceeded` 失败。将 Cubelet CIDR 改成不冲突的网段，并在重启前清理旧 TAP 网卡和 `cube-dev`。 | [指南](./local-network-cidr-conflict.md) |
| 使用仅存在于本地 Docker 的镜像创建模板时报错 `UNAUTHORIZED` / `MANIFEST_UNKNOWN` | 默认情况下，TemplateCenter 仅从远端镜像仓库（native puller 或 `skopeo`）解析模板源镜像，**不会**回退到宿主机本地 Docker daemon。如果希望允许从未推送到仓库、仅本地构建或 `docker load` 的镜像制作模板，可在 TemplateCenter 上设置 `CUBEMASTER_LOCAL_IMAGE_FALLBACK_ENABLED=true`（需同时在 `PATH` 中具备 `docker` 和 `tar`）并重启 `cube-sandbox-cube-templatecenter`。回退仅在仓库明确返回镜像不存在（`NAME_UNKNOWN`/`MANIFEST_UNKNOWN`/`404`）或未提供显式凭证却被拒绝（`UNAUTHORIZED`/`DENIED`/`401`/`403`）时触发；超时、DNS、5xx、429 等临时错误，以及提供了显式仓库凭证却鉴权失败的场景，均不会触发回退。**安全风险：** Docker Hub 对私有仓库和不存在的仓库都会返回 `UNAUTHORIZED`，开启该开关后，任何有权创建模板（如调用 `POST /templates`）的调用方只要猜出宿主机 Docker daemon 中已缓存的镜像名（包括控制面镜像或用其他凭证拉取的私有镜像），就能将其构造成模板并在沙箱中读取内容。请仅在可信的单租户环境或本地开发机上开启。 | [#1906](https://github.com/TencentCloud/CubeSandbox/issues/1906) |
