# Integrations

::: warning Bilingual PR Required
Every contribution in this section must include both an English file under `docs/guide/integrations/` and a Chinese file under `docs/zh/guide/integrations/`. PRs that update only one language will not be merged.
:::

This section collects integration guides for agent frameworks, developer tools, and ecosystem platforms built on top of Cube Sandbox. Each integration should live in its own file so contributors can submit focused PRs without editing a shared monolithic page.

## What belongs here

- Agent framework integrations such as LangChain, LangGraph, Dify, OpenClaw, or Claude Code
- SDK wiring guides and platform-specific setup notes
- End-to-end integration patterns with example repositories
- Compatibility notes, caveats, and recommended configuration defaults

## How to contribute

1. Copy `_template.md` in the current directory and rename it to an English kebab-case slug such as `langchain.md` or `claude-code.md`.
2. Create both files at the same time:
   - `docs/guide/integrations/<slug>.md`
   - `docs/zh/guide/integrations/<slug>.md`
3. Keep the filename identical in both languages to keep the URLs aligned.
4. One integration per file. Do not merge multiple agents or frameworks into the same article.
5. Add your article to the table below in both the English and Chinese index pages.
6. Open a PR with any sample code, repo links, or screenshots that help reviewers validate the guide.

## Naming and frontmatter

- Filenames must use English kebab-case.
- Chinese filenames are not allowed.
- Use the same slug in both language directories.
- Keep frontmatter keys aligned across both files.

```md
---
title: LangChain Integration Guide
author: your-github-id
date: 2026-05-14
tags:
  - integration
  - langchain
lang: en-US
---
```

## Published articles

| Title | Author | Date | Tags |
| --- | --- | --- | --- |
| [Pi Agent Integration Guide](./pi-agent.md) | chaojixinren | 2026-07-01 | integration, pi-agent, coding-agent, agent |
| [Claude Code Integration Guide](./claude-code.md) | shsaihdsaiudh | 2026-07-06 | integration, claude-code, coding-agent |
| [LangChain Integration Guide](./langchain.md) | peerless-hero | 2026-07-07 | integration, langchain, agent |
| [OpenCode Integration Guide (Plugin Hook)](./opencode-plugin.md) | Tantanovo | 2026-07-31 | integration, opencode, coding-agent, plugin |
| [OpenAI Agents SDK Integration Guide](./openai-agents-sdk.md) | ZedingZhang | 2026-08-19 | integration, openai-agents-sdk, agent |
| [LangGraph Integration Guide](./langgraph.md) | Mikey1129 | 2026-08-29 | integration, langgraph, agent |
| [Ubuntu Desktop Sandbox Guide](./ubuntu-desktop.md) | jinlong | 2026-09-15 | integration, ubuntu-desktop, novnc, gui-automation |
| [Google ADK Integration Guide](./google-adk.md) | ztt0216 | 2026-08-25 | integration, google-adk, agent |
| [Strands Agents Integration Guide](./strands-agents.md) | renyanxiao666-sudo | 2026-12-27 | integration, strands-agents, agent |
