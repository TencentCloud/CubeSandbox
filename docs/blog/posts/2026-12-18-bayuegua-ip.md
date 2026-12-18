---
title: "From a 20s Cold Start to a 7.3s Hot Path: First-Token Latency Optimization with Pi × CubeSandbox"
date: 2026-12-18
author: Guo Xueshi, Qiu Tian
description: "Workmate is Beijing Bayuegua Technology's in-house AI work assistant; inside it, AI executes code, generates documents and calls intranet tools inside an isolated sandbox. This article records a complete sandbox engineering chain: template layering, snapshot timing, three levels of first-token latency compression, and self-healing designs for seven production pitfalls — taking a new task's first response from 20 seconds down to a 7.3-second hot path."
featured: true
weight: 3
---

# From a 20s Cold Start to a 7.3s Hot Path: First-Token Latency Optimization with Pi × CubeSandbox

*Authors: Guo Xueshi, Agent Infra lead, and Qiu Tian, data architect — Beijing Bayuegua Technology*

**Editor's note:** Workmate is Beijing Bayuegua Technology's in-house AI work assistant. In this system, AI does more than answer questions: it executes code, generates documents, and calls intranet tools inside an isolated sandbox.

This article records a complete sandbox engineering chain: template layering, snapshot timing, three levels of first-token latency compression, and the self-healing design behind seven production pitfalls.

## 1. Workmate: An Enterprise Platform Where the Assistant Actually "Executes"

#### 1.1 Business scenario and scale

Workmate is an AI work assistant for internal developers and knowledge workers. Employees sign in via unified LDAP and hold multi-turn AI conversations in workspaces. The essential difference from a generic chat product: Workmate lets the assistant actually execute — read and write workspace files, run bash commands, generate PPT / PDF / charts, and call intranet tools via MCP connectors.

All tool execution happens inside an isolated sandbox, with egress denied by default and only whitelisted. We summarize the product constraints in three words: executable, extensible, isolatable. A generic chat product can neither safely execute code nor reach the intranet — that is exactly why we introduced a sandbox.

Workmate is deployed internally at roughly this scale: about 500 registered users, all developers and knowledge workers; about 1,000 sessions per day, typically multi-turn, meaning thousands of user turns daily; at peak, a hundred-plus sessions per hour, with concurrently active inference turns in the low double digits, and tens of sandboxes alive or paused at any moment. **For a sandbox platform, this is a load profile of "many users, low instantaneous concurrency, but everyone must be instantly available."**

The platform's resource-governance parameters corroborate this scale:

| Constraint | Value | Note |
|:---|:---|:---|
| Backend replicas | K8s × 2 | Stateless multi-replica; sandbox state externalized to MySQL |
| Concurrent turns per user | 2 | Returns 429 beyond |
| Tasks per user | 100 | — |
| Sandbox idle reclaim | 1800s | IDLE_TIMEOUT; data stays in COS after reclaim — you only pay one cold start |
| Sandbox spec | 2 vCPU / 1 GiB | Template-level declaration |

#### 1.2 Pi's role in the chain

We chose Pi Agent as the agent runtime inside the Cube sandbox, handling the ReAct loop and tool execution. Our platform backend deliberately does not implement its own tool-calling loop; it delegates the full "think, call tools, think again" lifecycle to the `pi --mode rpc` process inside the sandbox:

The backend is a pure protocol relay, converting RPC JSONL lines into SSE events. Conversation history lives in the session.jsonl maintained by pi — the single source of truth for session state in the whole chain: the history-query API reads that file straight from object storage and renders it, and the platform keeps no separate message table.

The chain's component layout:

![Workmate component architecture: host-side orchestration, in-sandbox execution](./assets/2026-12-18-bayuegua-ip/01-workmate-architecture.jpg)

*Figure 1: Workmate component architecture: host-side orchestration, in-sandbox execution*

The Cube sandbox carries three core responsibilities in this chain:

| Responsibility | Mechanism | Value |
|:---|:---|:---|
| **Secure execution boundary** | AI-generated bash/file operations run only inside the sandbox VM; egress deny_out=0.0.0.0/0 + allow_out whitelist (auto-converted to that mode when domains are included) | Even a prompt-injected agent cannot reach the intranet |
| **Fast cold start** | Template image + post-initialization snapshot | "Spin up a fully provisioned agent runtime" drops from minutes to seconds |
| **Stateful reuse** | pause/resume (memory snapshot) + Volume mounts; sandbox_id persisted in MySQL | Turn N of the same task rebuilds no environment and replays no history; after a backend restart you can still connect back to the original sandbox |

There is also an easily overlooked implicit responsibility: Volume. Cube volumes use COS as the backend, decoupling "data" from "compute" — the sandbox is a consumable, discardable, replaceable, reclaimable; data always lives in object storage. In hindsight, this design held the line through several production incidents.

**These responsibilities are not a static side-by-side list — they take the stage in order with every question.**A single user question follows five steps:

1. Preparing the workspace → connect the paused sandbox (or create a new sandbox + mount three volumes);
2. Loading the session → read COS, assemble this turn's runtime prompts (skill directories / tool rules);
3. Starting the assistant → verify the in-sandbox pi RPC process is alive; cold-start it if not;
4. Streaming turn → write the prompt into stdin, relay RPC events line by line as SSE;
5. Wrap-up → pause the sandbox, finalize message state, lazily refresh usage stats.

When something fails, debugging usually starts at step one: check which step the last SSE status is stuck on, then match log anchors to locate it.

## 2. Baking Pi into a Cube Template

We consolidated image building into a single deploy/Dockerfile:

```dockerfile
FROM ghcr.io/tencentcloud/cubesandbox-base:2026.16
# Node 24 + pi CLI, version-pinned
RUN npm i -g @earendil-works/pi-coding-agent@0.80.3
# All extensions preinstalled and version-pinned; two direct source patches (build fails if anchors don't match — bad images can't ship)
RUN pi install npm:pi-session-name@0.1.3
RUN pi install npm:@juicesharp/rpiv-ask-user-question@2.10.1
# ... libreoffice-pure / python-pptx / Pillow / Noto CJK fonts / ripgrep
ENV NODE_COMPILE_CACHE=/var/cache/node-compile-cache   # V8 compile cache lands on disk with the snapshot
# Key: ENTRYPOINT warms up pi first, then starts envd (mechanism in Section 4)
ENTRYPOINT ["/usr/local/bin/register-pi-cube.sh"]
```

Once the image is built, register it as a Cube template:

```bash
cubemastercli tpl create-from-image \
  --image .../sandbox/pi-agent:v20260920 \
  --writable-layer-size 2G --expose-port 49983 \
  --probe 49983 --probe-path /health \
  --cpu 2000 --memory 1024 --allow-internet-access
# The resulting tpl-xxx goes into CUBE_TEMPLATE_ID in the backend config
```

On the question of "what goes into the image vs. what stays in COS", we follow one layering principle: the image is the "environment" — version-pinned, rollback-able, auditable; COS is "data and configuration" — the single source of truth. Once that boundary is drawn, almost every "sandbox gone / crashed / unreachable" failure degrades into "one slow turn" instead of "data lost".

| Into the image (environment) | Into COS (data & config) |
|:---|:---|
| Node 24, pi CLI (pinned 0.80.x) | Model keys and models.json — written into the sandbox from DB each turn |
| 5 pi extensions: MCP adapter / auto-titling / generative UI / Langfuse observability / session steering (incl. two custom patches) | AGENTS.md (workspace memory) |
| libreoffice-pure + python-pptx + Pillow + CJK fonts (the office-document pipeline) | Installed skills and MCP on/off switches (effective next turn) |
| ripgrep; pi-mcp-adapter preinstalled on the image's local disk at /opt/pi-mcp (avoids cold-reading node_modules from a COS volume at runtime) | session.jsonl and session-level config |

COS volumes are split along user and workspace dimensions, into three:

| COS volume | Sandbox mount point | Contents |
|:---|:---|:---|
| {user}/ | /user-pi | User-level mcp.json, installed skills, on/off switches |
| {user}-{ws}/ | /workspace | Project files and deliverables |
| {user}-{ws}-session/ | /sessions | **session.jsonl (the single source of truth for history)**, session-level skills, runtime prompts |

One key detail: pi's home directory, /root/.pi, deliberately stays on the image's local writable layer and is not pointed at /sessions. In the template snapshot it is already warm; mounting a volume over it would wipe the snapshot state and throw the warmup away — a real detour we took (see Section 3). Only data that "must survive across sandboxes" goes onto COS volumes.

The fundamental reason we bake the environment into a template instead of installing after startup is that **the install-at-runtime path does not exist**: sandbox egress is whitelisted, npm registry is not on it — and even if it were, a full npm install takes minutes. We really did hit the incident of "backend added an extension, forgot to rebuild the template, and pi retried npm install forever" (Pitfall 1). An extra payoff of templating is the "post-initialization snapshot" — the single biggest lever in this whole optimization, and one runtime installs can never enjoy. The cost of version-pinning into the image is a release discipline: pi's npm packages and the template must ship in pairs; that rule is written into our ops manual.

## 3. Finding and Decomposing the 20-Second First Token

#### 3.1 How we found it: a distinctly undramatic investigation

Once the template and the full chain were ready, internal testing surfaced the first perceptible problem: on a new task's first question, 15–20 seconds would pass between the user hitting send and the interface starting to stream.

At first we suspected the model side; investigation showed the problem was in our own segment of the chain.

The first suspect was cold reads from the COS mounted volumes after a sandbox restart — we timed direct reads and writes on the mounted volumes inside the sandbox: milliseconds, an order of magnitude away from the wait, ruled out. The second suspect was the Cube control plane being slow to create sandboxes — the team's favorite theory at the time, since "a fresh environment takes tens of seconds" sounds natural — until our timing instrumentation showed Sandbox.create needed only 1–2 seconds, and that counter-intuitive number pointed the finger back at us. Segmented timing then delivered the verdict: 15–20 seconds were all spent on the in-sandbox Pi / Node cold start.

In hindsight, this detour had one thing in common: every suspect looked "reasonable" in isolation, but all of them lived outside the chain; the real answer only lived in the segmented timings inside it. That is exactly why "instrument stage timings first" is our first recommendation.

#### 3.2 Make latency visible first, then decompose

Before optimizing, we put millisecond-level instrumentation on every stage of chat/stream, one structured log line per turn with six fields: sandbox_connect_ms, sandbox_create_ms, pi_dirs_ms, prepare_session_ms, pre_pi_start_ms, first_sse_yield_ms; we also push stage status to the frontend as SSE events ("preparing workspace / loading session / starting assistant"). Combined, any question can be located: the frontend shows which step it is stuck on; the logs show which segment's milliseconds are abnormal. This instrumentation later became step one of the ops manual's troubleshooting section.

The decomposition (in the 20-second era, before any warmup) had three blocks:

| Stage | Time | Conclusion |
|:---|:---|:---|
| Sandbox.create (control-plane call) | **1~2s** | The Cube control plane is not the bottleneck; rules out the "slow platform creation" guess |
| In-sandbox Node + pi cold start | **15~20s** | **The absolute bulk**: pi must load all JS modules, initialize the MCP adapter, scan settings/skills, read session.jsonl; Node runs fully cold without V8 compile cache |
| Fixed per-turn actions (config sync, etc.) | seconds | The target of later per-turn nibbling (see Level 3 of Section 4) |

One thing needs explaining: the create call itself takes 1–2 seconds while a full cold path (create, mount three volumes, pi cold start) feels like minutes — these are not contradictory; the former shows the optimization target is inside the sandbox, not the platform. The numbers come straight from the timing fields: "1–2 seconds" was measured per turn in production via sandbox_create_ms and cross-checked by stopwatch — connecting into the sandbox with the e2b SDK, running time pi -p 'hi', watching ps aux to confirm the time went to Node module loading and pi initialization, not disk or network IO.

#### 3.3 The detours we took

| Detour | Cost | Lesson |
|:---|:---|:---|
| Pointed pi's home at the /sessions volume, hoping to "persist config too" | Mount-over wiped the template's snapshot state; all warmup wasted | **Snapshot state stays on local disk, data goes on volumes — never mix** |
| Backend added an extension without rebuilding the template; pi ran npm install live | Production incident (Pitfall 1 in Section 6) | Under a whitelist, all dependencies must go into the template — and ship in pairs |
| Suspected pause/resume was slow and tried to optimize pause | Wasted direction | pause/resume was never the bottleneck; the real repeated cost was the blindly re-run config sync |

## 4. Three Progressive Optimizations: From 20s to 7.3s

The conclusion above directly set the strategy: if 15–20 seconds go to "Pi / Node initialization", make that initialization happen once — and where the user cannot see it. Hence three progressive levels.

**Level 1: the probe gate and the post-initialization snapshot.** A Cube template's image snapshot captures a "filesystem state"; what we wanted was the state "after process initialization completes". Cube happens to offer exactly that lever: the --probe parameter at template creation means Cube takes the snapshot only after the probe returns 2xx. So we designed the image ENTRYPOINT in two stages (register-pi-cube.sh):

```bash
# 1) Run pi's full startup path once: Node load + JS modules + mcp adapter init + V8 compile cache to disk
pi -p --mode json --session /tmp/pi-template-warm.jsonl 'hi' || true
# 2) Only after warmup, start envd — /health becomes ready, the probe passes, Cube takes the snapshot now
exec /usr/local/bin/cube-entrypoint.sh "$@"
```

**The probe's role here is not liveness-keeping at runtime — it is the gate for snapshot timing:** move the readiness point into the ENTRYPOINT so the snapshot captures the "hot" state. From then on, every sandbox created from this template is born initialized. The precondition is Cube's explicit semantics of "the template snapshot is taken only after the probe passes" — the platform provides determinism; we just used it slightly beyond its default purpose. For any team whose agent runtime initializes heavily, we think this is the trick to try first.

Its interplay with the runtime lifecycle requires distinguishing two mechanisms: (1) at template build time, the –probe decides snapshot timing; (2) at runtime, each turn calls set_timeout(1800) to refresh the idle deadline; at turn end, pause stores a memory snapshot, and the next message's connect resumes it.

**Level 2: the pi RPC process becomes resident.** The hot snapshot eliminated new sandboxes' initialization cost, but spinning up a fresh pi process each turn still cost 2–3 seconds (pre_pi_start_ms). So we made the process itself resident: pi --mode rpc starts once; between turns, standard streams detach/attach via commands.connect(pid), and the process never restarts. Rebuild happens only when the config fingerprint changes — provider parameters, platform prompt fingerprint, and models.json fingerprint form the cache key; any change triggers a cold start. Before any cold start there is one safety net: push session.jsonl from COS into the sandbox and validate its first line, closing the mount "faux-empty" window (Pitfall 2 in Section 6).

**Level 3: nibbling the per-turn fixed actions** (rel.0.0.2.4, measured 2026-09-24). Details:

| Item | Before | After | Technique |
|:---|:---|:---|:---|
| Per-turn blind "wipe directory + per-skill copy + rewrite settings/mcp" | 2139~2509ms | **35~42ms** | sha256 fingerprint of inputs; marker stored in COS; hit means skip; switch changes still take effect same-turn |
| 2~3 sandbox commands.run per turn | 115~228ms | ~105ms | Merge into one command + local-disk fingerprint short-circuit |
| thinking level re-sent and acked every turn | **wasted 8s** | 0 | pi's level is sticky within an RPC session; record the applied level, skip if unchanged |
| The timing log itself | — | — | Fixed root logger having no handler, which silently dropped all instrumentation — **the first step of debugging is making sure you can see the data** |

**Result of the three levels: the hot-path first token went from 9.0~9.9 seconds to 7.3 seconds (−22%); against the original 20 seconds, a cumulative −63%.**

To be precise: 20 seconds is the cold start (a new sandbox's first turn); 7.3 seconds is the hot path (after paused-resume). Levels 1 and 2 compress the cold start; level 3 compresses the fixed actions repeated every turn.

The composition of the remaining 7.3 seconds (measured 2026-09-24) and our judgment: e2b connect is about 1.8 seconds — compressible via connection reuse and a warm pool (connect/create asynchronously as soon as the user opens a workspace, before they even send). The model gateway's TTFT is 5~6.6 seconds — now the largest chunk, but not on the sandbox side; the directions are a faster model for the first turn and prompt caching at the gateway. Pre-turn orchestration overhead is about 2 seconds — connect, COS config reads and pi attach could overlap instead of running serially. At the architecture layer, a stateless v2 chain in canary (in-process orchestration plus a Redis Stream event bus) bypasses "every turn goes through the sandbox's cold components". **Our judgment: sandbox-side gains are exhausted; the remaining seconds live in the model and architecture layers.**

## 5. The Scheduling Philosophy of pause/resume: What Stays Resident Is the Snapshot, Not the VM

What pause/resume actually feels like: pause uses sandbox.pause(wait=True, timeout=60) at turn end, taking tens of milliseconds to a second — imperceptible, since it happens after the user has left the input box; occasional failures merely cause a rebuild next turn. resume is Sandbox.connect, about 1.8 seconds, user-perceivable — the second-largest chunk of the current 7.3-second first token. Fresh creation (create, mount volumes, config) fluctuates around minutes and only appears on the first turn after a sandbox has been reclaimed.

State retention, organized by four kinds of state and two scenarios:

| State | Across pause/resume | Across sandbox reclaim | Carried by |
|:---|:---|:---|:---|
| Memory state (resident pi process) | ✅ | ❌ | Snapshot |
| Sandbox-local disk (/root/.pi, npm deps, fingerprint markers) | ✅ | ❌ | Writable layer |
| Project files / session.jsonl / skill switches | ✅ | ✅ | The three COS volumes |
| Connections (SSE, commands handles) | ❌ (designed disposable from the start) | ❌ | Backend reconnects |

The cost model in four lines. Granularity: one sandbox per workspace, not per user; multiple tasks pause independently without interfering. Billing: cost only accrues on active turns — pause right at turn end releases CPU/memory, leaving only snapshot storage cost. Reclaim: after 1,800 idle seconds the platform reclaims automatically, zeroing even the snapshot cost — data is all in COS, so a rebuild costs just one first token. Concurrency: at most 2 active turns per user. The scheduling philosophy of this mode: **what stays resident is the snapshot, not the VM.**That is the fundamental reason per-workspace "resident agents" make economic sense.

## 6. Our Pitfalls and Their Fixes

All seven pitfalls below happened in our production environment; we share them as they are.

**Pitfall 1: the extension list and the image disagreed, and pi could never start (the most painful).**

- **Symptom:** users stuck forever on "starting assistant", 180-second timeout.
- **Root cause:** the settings.json pushed each turn listed N npm extensions, but the online template image did not have them; pi ran npm install at startup while the whitelist excluded npm registry — infinite retry. We caught it in the act by running ps aux | grep npm inside the sandbox.
- **Fix:** a release discipline — "pi's npm packages and the template always ship in pairs"; patches are version-pinned with anchor checks, and an anchor miss fails the build. Lesson: the whitelist means "install dependencies at runtime" is a dead end — lean into it, move all dependencies into the template, and guard against list/image drift.

**Pitfall 2: the COS volume's "faux-empty" window.**

- **Symptom:** the first question of the morning failed with EEXIST or "not a valid pi session".
- **Root cause:** after a sandbox is reclaimed and rebuilt, the /sessions mount has a brief window — stat says it doesn't exist, or the size is visible but reads come back empty; pi reading the history at exactly that moment runs straight into it.
- **Fix:** before any pi cold start, always push session.jsonl from COS (the source of truth) into the sandbox and validate the first line. Lesson: never trust the first glance at a mounted volume; trust the direct object-storage read.

**Pitfall 3: under multiple replicas, the in-sandbox process's stdin lives in only one replica's memory.**

- **Symptom:** answers to session-steering multiple-choice questions returned 409 "no such session", sporadic and unreproducible.
- **Root cause:** with two K8s replicas, the answer POST was load-balanced to the replica not holding that turn's SSE.
- **Fix:** a MySQL relay table as a cross-replica mailbox, with a one-line protocol — row present means nobody took it; row gone means delivered. The wrong-replica side writes a row; the SSE-holding replica DELETEs rows once per second and injects into pi's stdin; the sender sees the row disappear and returns 200.
- **Lesson:** lightweight, no new middleware, naturally persistent; for cross-replica problems, first think "pass messages through storage you already have" before rushing to a message queue.

**Pitfall 4: blocking sandbox calls dragging down the whole service.**

- **Symptom:** one Cube platform hiccup froze every request and every SSE sitewide.
- **Root cause:** connect/kill/pause are synchronous network calls, yet ran directly on the asyncio event loop.
- **Fix:** a dedicated thread pool and a 120-second hard timeout; all Cube calls are funneled through one wrapper.
- **Lesson:** if the SDK is synchronous, arrange its workstation — don't let it moonlight on the event loop.

**Pitfall 5: uvicorn --reload does not coexist with SSE.**

- **Symptom:** everything fine in dev, except streaming conversations dropped at random — extremely easy to misdiagnose as a backend bug.
- **Root cause:** –reload's file watcher kills workers at any time, cutting live SSE long connections.
- **Fix:** disable --reload in the start command and write it into the first line of the README as discipline; multi-replica local K8s doesn't have this issue — it is purely a dev-environment trap.

**Pitfall 6: the in-memory cache that only grows.**

- **Symptom:** backend RSS crept up, never OOM but never falling back — the hardest kind of slow leak to chase.
- **Root cause:** pi RPC session handles and per-sandbox locks live in in-process dicts; once a workspace rebinds to a new sandbox, the old entries are never hit again and nothing reclaims them.
- **Fix:** sweep idle RPC sessions every 10 minutes; when the lock table exceeds 2,048 entries, clean entries with "no active session and no lock held". One iron rule: never reclaim a lock any coroutine is waiting on — reclaiming a waited-on lock is worse than leaking.

**Pitfall 7: the e2b SDK defaults to https for envd, unreachable on the intranet.**

- **Symptom:** sandboxes created fine, but everything via envd (commands.run, file read/write) failed to connect.
- **Root cause:** the SDK assembles sandbox access URLs as https by default, while intranet Cube's envd only speaks http.
- **Fix:** monkey-patch ConnectionConfig to force sandbox URLs to http (with an env switch to disable); the CUBE_* to E2B_* environment-variable mapping is centralized in the same layer. Differences between SDK defaults and private deployments belong on the evaluation checklist, not discovered for the first time in production.

## 7. Closing Notes: Advice for Teams Pairing Sandboxes with Agents

1. **Instrument stage timings before talking about optimization.** Every latency conclusion we drew — including the counter-intuitive "create only takes 1–2 seconds, the bulk is pi's cold start" — came from one line of timing log; without it you will spend three days suspecting the wrong thing.

2. **Take the template snapshot "after initialization".** Use a readiness probe as the snapshot gate and start envd only after the service is ready — the single biggest lever for taking cold starts from 20 seconds down to single digits.

3. **Separate environment, data and compute.** Images are version-pinned and rollback-able; object storage is the single source of truth; the sandbox is disposable compute. Do this, and every "sandbox gone" incident degrades to "one slow turn".

4. **The egress whitelist is both a security foundation and a hidden minefield.** It forces all dependencies into the template — go with it, but guard against list/image drift: anchor checks, paired releases.

5. **The runtime is strongly stateful; the control plane must assume it is fragile.** Rebuild-on-connect-failure, push-through at the faux-empty window, orphan-state sweeps — each self-healing path is simple, but with nobody on duty it becomes an incident.

6. **The pause/resume scheduling philosophy: what stays resident is the snapshot, not the VM.** Pause immediately at turn end, and per-workspace residency becomes affordable.
