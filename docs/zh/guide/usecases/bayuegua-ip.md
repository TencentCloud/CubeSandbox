---
title: "八月瓜：Pi Agent 沙箱化的首包延迟优化实践"
author: 郭学士、邱天
date: 2026-12-18
tags:
  - agent
  - first-token-latency
  - template
  - pause-resume
lang: zh-CN
---

# 八月瓜：Pi Agent 沙箱化的首包延迟优化实践

## 业务背景

Workmate 是北京八月瓜科技面向企业内部研发与知识工作者的 AI 工作助手（约 500 注册用户、日会话约 1000 次），AI 在隔离沙箱内执行 bash、生成 PPT/PDF、经 MCP 调用企业内网工具。平台把整轮 ReAct 循环委托给沙箱内的 pi --mode rpc 进程，会话历史以 session.jsonl 为唯一事实源，选择 CubeSandbox 提供安全执行边界、快速冷启动与有状态复用。

## 核心痛点

- **新任务首次提问要停顿 20 秒**：分段计时定位后确认 15~20 秒花在沙箱内 Node/pi 冷启动，而非控制面（create 仅 1~2 秒）或 COS 挂载冷读。
- **出网白名单下运行时装依赖不存在**：后端加扩展忘换模板导致 pi 现场 npm install 无限重试的线上事故。
- **多副本、强状态运行时的自愈**：COS 挂载假空窗口、跨副本 stdin、同步 SDK 阻塞事件循环等七个生产坑。

## 基于 CubeSandbox 的方案

- **探针闸门 + 初始化后快照**：模板 --probe 参数作快照时机闸门，ENTRYPOINT 先预热 pi（跑完整启动路径落 V8 编译缓存）再拉起 envd，快照捕获"热"状态。
- **pi RPC 进程常驻**：回合间 detach/attach 标准流，配置指纹（provider 参数/平台 prompt/models.json）变化才冷启动。
- **每轮固定动作指纹短路**：配置同步取 sha256 指纹、marker 存 COS，2139~2509ms 压到 35~42ms；thinking level 会话内粘滞不再重发。
- **调度哲学"常驻的是快照，不是 VM"**：回合结束 pause（wait=True），空闲 1800s 回收，数据全在 COS 三卷，沙箱是可弃算力。

## 效果与收益

- 热路径首包从 9.0~9.9 秒压到 7.3 秒（-22%），相对最初 20 秒累计下降 63%。
- 剩余 7.3 秒构成清晰：e2b connect 约 1.8s、模型网关 TTFT 5~6.6s（不在沙箱侧）、编排余量约 2s——判断"沙箱侧收益已吃完"。
- "沙箱没了"类故障全部降级为"慢一轮"；七个生产坑形成可复用自愈清单（假空窗口下推校验、跨副本信箱表、同步调用收口线程池等）。

## 参考资料

- 完整案例文章：[从冷启动20s到热路径7.3s：Pi × CubeSandbox 的首包延迟优化实践](/zh/blog/posts/2026-12-18-bayuegua-ip)
- Cube Sandbox 源码：[TencentCloud/CubeSandbox](https://github.com/TencentCloud/CubeSandbox)
