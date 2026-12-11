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
| 模板构建报错 `build aborted because TemplateCenter stopped it` | 构建进行期间 TemplateCenter 收到优雅关闭信号（例如滚动升级或服务重启），主动取消构建并立即上报 `FAILED`，避免任务长时间卡在 `RUNNING`。待 TemplateCenter 恢复后重新提交或执行 `tpl redo` 即可。 | [#2517](https://github.com/TencentCloud/CubeSandbox/issues/2517) |
