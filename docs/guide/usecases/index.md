# Use Cases

::: warning Bilingual PR Required
Every contribution in this section must include both an English file under `docs/guide/usecases/` and a Chinese file under `docs/zh/guide/usecases/`. PRs that update only one language will not be merged.
:::

This section collects real-world Cube Sandbox adoption stories, production patterns, and solution write-ups. Good submissions explain the business context, why Cube Sandbox was chosen, and the outcome it enabled.

## What belongs here

- Real business scenarios powered by Cube Sandbox
- Architecture notes for production deployments
- Migration stories from other sandbox or code execution platforms
- Internal tools, agent workflows, and engineering enablement cases

## How to contribute

1. Copy `_template.md` in the current directory and rename it to an English kebab-case slug such as `browser-agent-in-production.md`.
2. Create both files at the same time:
   - `docs/guide/usecases/<slug>.md`
   - `docs/zh/guide/usecases/<slug>.md`
3. Keep the filename identical in both languages to keep the URLs aligned.
4. Fill in the required frontmatter fields and describe the scenario with concrete details.
5. Add your article to the table below in both the English and Chinese index pages.
6. Open a PR and mention any related example repo, architecture diagram, or demo if available.

## Naming and frontmatter

- Filenames must use English kebab-case.
- Chinese filenames are not allowed.
- Use the same slug in both language directories.
- Keep frontmatter keys aligned across both files.

```md
---
title: Browser Agent for Internal QA Workflows
author: your-github-id
date: 2026-05-14
tags:
  - browser
  - qa
  - production
lang: en-US
---
```

## Published articles

| Title | Author     | Date | Tags |
| --- |------------| --- | --- |
| [trpc-agent-go: A Secure Code Execution Backend Powered by Cube Sandbox](./trpc-agent-go.md) | joeyczheng | 2026-06-03 | agent, code-execution, e2b, golang |
| [Lexmount AI: Putting the Browser Runtime Inside the Agent Sandbox](./lexmount-browser-agent.md) | Xiong Xiuzhang | 2026-08-13 | agent, browser, browser-runtime, production |
| [Hermes Agent: Running a Resident Agent Platform in CubeSandbox](./hermes-agent.md) | Chen Jinbo | 2026-08-20 | agent, persistence, skills, host-mount |
| [Lenovo Cloud Agent: Sandbox Migration from Daytona to CubeSandbox](./lenovo-cloud-agent.md) | Li Jian | 2026-08-20 | agent, migration, daytona, e2b-compat |
| [Horizon Insights: Sandboxing Financial Research Agents](./horizon-insights.md) | Wang Zhengkai | 2026-08-26 | agent, financial, host-mount, cubeegress |
| [unisound: Stress-Testing Density Limits for RL Rollout](./unisound-rl-rollout.md) | Unisound Atlas Intelligent Computing Team | 2026-09-01 | agent, rl, rollout, density |
| [Guangdong Rising: Building a Multi-Tenant Sandbox Platform](./guangdong-rising.md) | Feng Jiaqi | 2026-09-03 | agent, multi-tenant, sandbox-platform, lifecycle |
| [WeKnora: A Persistent Agent Runtime on CubeSandbox](./weknora.md) | Chen Yang, Zhao Hailong | 2026-09-17 | agent, snapshot, session-persistence, e2b-compat |
| [Huajiao: Sandbox as an Option, Not a Default — Agent Platform Practice](./huajiao.md) | Wang Chenglong, Feng Bingqing | 2026-09-17 | agent, host-mount, go-sdk, execution-environment |
| [openFuyao: Running CubeSandbox on Kubernetes](./openfuyao.md) | Wang Wentao, Li Aihua | 2026-09-17 | kubernetes, deployment, ebpf, production |
| [Galxe Alva: Landing CubeSandbox on GKE — Selection and Troubleshooting](./galxe-alva.md) | RuiPeng Zhang | 2026-10-15 | agent, gke, kubernetes, security |
| [LambChat: Migrating an Agent Platform's Sandbox to CubeSandbox](./lambchat.md) | Clivia | 2026-10-15 | agent, e2b-compat, pause-resume, multi-tenant |
| [OUC Online: Session Isolation and Lifecycle Practices for an Agent Code Execution Layer](./ouc-online.md) | Lu Haoyang | 2026-11-06 | agent, session-isolation, lifecycle, pause-resume |
| [KakuriZai: Lightweight Isolated Workspaces for Parallel Multi-Agent Editing](./kakurizai.md) | Ryo Sato (mizuame) | 2026-11-06 | agent, overlayfs, snapshot, host-mount |
| [OMA: Architecture and Secure Execution Plane of a Cloud Managed Agents Platform](./oma.md) | Master Zhang's Blog | 2026-11-06 | agent, managed-agents, security, architecture |
| [Yuxi: Sandbox Resource Management for a Multi-Tenant Agent Platform](./yuxi.md) | Zhang Wenjie | 2026-11-20 | agent, multi-tenant, pause-resume, density |
| [AnyDev: Gateway, Network, Storage, and Blue-Green Upgrades for a Multi-Tenant Sandbox Platform](./anydev.md) | Liao Xiyou, Chang Zhenhua | 2026-11-20 | agent, multi-tenant, gateway, blue-green-deployment |
| [Huawei: Latency Optimization for CubeSandbox Pause/Resume](./huawei-pause-resume.md) | Lou Zhihao | 2026-12-18 | pause-resume, performance, snapshot, aarch64 |
| [Bayuegua: First-Token Latency Optimization for a Pi Agent on CubeSandbox](./bayuegua-ip.md) | Guo Xueshi, Qiu Tian | 2026-12-18 | agent, first-token-latency, template, pause-resume |
| [Tencent Advertising AdataClaw: From a Process-Level Sandbox to a Private CubeSandbox Deployment](./adataclaw.md) | Yu Peng | 2026-12-18 | agent, private-deployment, security, production |
