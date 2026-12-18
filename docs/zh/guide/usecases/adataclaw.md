---
title: "腾讯广告 AdataClaw：从进程级沙箱到 CubeSandbox 私有化落地"
author: 于鹏
date: 2026-12-18
tags:
  - agent
  - private-deployment
  - security
  - production
lang: zh-CN
---

# 腾讯广告 AdataClaw：从进程级沙箱到 CubeSandbox 私有化落地

## 业务背景

AdataClaw 是腾讯广告 AData 平台为大模型 Agent、数据分析任务提供的安全代码执行后端，需同时满足强隔离、会话连续性、可观测可治理、多租户共享。原有 v1 进程级沙箱（FastAPI + multiprocessing.Pool，白名单 + 危险代码扫描 + 用户降权）在隔离强度、爆炸半径、运维复杂度三个维度同时触顶，v2 切换至 CubeSandbox + 宿主机 host-mount。

## 核心痛点

- **软隔离拦截代价长期被低估**：一周被拦截执行 8,094 次，date 被禁 2,243 次；模型反复换方式重试，for 命令会话 3 分钟未解决。
- **私有化部署连环坑**：glibc 预检、/data/cubelet XFS 要求、默认 CIDR 与既有路由冲突、内网 DNS、host-mount 前缀白名单等 9 个问题。
- **敏感数据边界**：JWT 密钥、API Key 不能落入沙箱。

## 基于 CubeSandbox 的方案

- **架构原则「执行环境无状态，状态由宿主 VFS 承载」**：文件先下载至宿主目录、沙箱挂载执行、结束后宿主对比上传；凭证由 CubeEgress 出站注入，敏感信息不落地。
- **防御性代码整体移除**：约占原 bash.py 一半（白名单审计、危险代码扫描、用户池、并发闸门、权限修补），bash_executor.py 从 339 行降到约 135 行，命令全部放开。
- **部署经验固化为清单**：开工先 ldd --version；XFS（reflink=1,crc=1）再 PVM 化；CIDR 避开既有路由；default_dns_servers 改内网 DNS 后必须重建模板；挂载白名单在 CubeMaster 的 extra_conf.allowed_host_mount_prefixes；镜像 PYTHONPATH 瘦身。

## 效果与收益

- 同类任务会话从 3 分钟（拦截反复重试）降到 16 秒；被拦截执行归零。
- 工作日每天创建 6-7 万实例（峰值每分钟 200 个 create），实例 1 核 2G、存活不超过 3 分钟，用完即销毁。
- 连续运行 4 个月无沙箱自身故障，创建成功率接近 100%；历史上仅有的两次故障均为 CFS 挂载引起，切换本地磁盘后未再复现。

## 参考资料

- 完整案例文章：[AdataClaw 沙箱演进：从进程级 Sandbox 到 CubeSandbox 私有化落地实战](/zh/blog/posts/2026-12-18-adataclaw)
- Cube Sandbox 源码：[TencentCloud/CubeSandbox](https://github.com/TencentCloud/CubeSandbox)
