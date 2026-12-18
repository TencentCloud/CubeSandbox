---
title: "AdataClaw's Sandbox Evolution: From a Process-Level Sandbox to a Private CubeSandbox Deployment in Production"
date: 2026-12-18
author: Yu Peng
description: "AdataClaw, the sandbox of Tencent's ad-platform AData team, moved from process-level soft isolation to CubeSandbox's hardware-level MicroVM isolation: 8,094 intercepted commands in one week dropped to zero, and a task whose session dragged on for 3 minutes under the blocklist now completes in 16 seconds. The architecture principle is \"the execution environment is stateless; state lives on the host VFS\". This article records the quantified migration benefits and the fixes for 9 key private-deployment issues. The system now creates 60–70K instances per workday and has run 4 consecutive months without a single sandbox-caused incident."
featured: false
---

# AdataClaw's Sandbox Evolution: From a Process-Level Sandbox to a Private CubeSandbox Deployment in Production

*Author: Yu Peng, senior engineer, AData platform, Tencent Advertising*

**Editor's note:** Previously, AdataClaw — the sandbox of Tencent's ad-platform AData team — was built on process-level soft isolation, relying on a command whitelist to intercept dangerous operations. The cost of that interception was long underestimated: production statistics showed 8,094 executions intercepted in one week, with ordinary commands like date and cd on the banned list; the model, hitting error after error, kept retrying in different ways — a session built around a for command still wasn't resolved after 3 minutes.

This year, AdataClaw switched to CubeSandbox's hardware-level MicroVM isolation. All commands were unblocked, and the same task completes in 16 seconds. This article documents the migration in full: quantified benefits, the architecture principle of "the execution environment is stateless; state lives on the host VFS", and the issues met during private deployment. The system now creates 60–70K instances per workday. For teams evaluating a sandbox migration or preparing a private deployment, this is directly usable as a reference.

### Background: Why Switch

The AdataClaw sandbox is the secure code-execution backend that Tencent's AData platform provides for LLM agents and data-analysis tasks. It has to meet four requirements at once: strong isolation, session continuity, observability and governance, and multi-tenant sharing.

The original v1 process-level sandbox was built on FastAPI + multiprocessing.Pool: the Python channel ran through an IPython InteractiveShell, the Bash channel through asyncio.subprocess, and both channels shared one session directory. Isolation rested on three mechanisms: a command whitelist, dangerous-code scanning, and user privilege downgrading.

![The original process-level sandbox architecture](./assets/2026-12-18-adataclaw/01-process-sandbox.jpg)

*Figure 1: The original process-level sandbox architecture*

That design hit its ceiling on three dimensions at once. Isolation strength: soft isolation catches ordinary mistakes but cannot stop container escapes or kernel-exploit attacks; a shared kernel means one escape affects every user on the host. Blast radius: one user exhausting memory or CPU degrades the entire shared container. Operational complexity: whitelists need maintaining, the user pool needs managing, privilege patches need continuous development — each one a long-term investment.

So in v2 we switched the sandbox architecture to CubeSandbox + host-mount.

![The architecture after switching to CubeSandbox](./assets/2026-12-18-adataclaw/02-cubesandbox-architecture.jpg)

*Figure 2: The architecture after switching to CubeSandbox*

The figure below shows the full pipeline: from the agent's call, to the host downloading artifacts, creating and mounting the sandbox, executing, diffing and uploading artifacts.

![The agent-to-sandbox execution pipeline](./assets/2026-12-18-adataclaw/03-agent-pipeline.jpg)

*Figure 3: The agent-to-sandbox execution pipeline*

### 1. Core Benefits After the Switch — When Isolation Goes from Soft to Hard, the Shape of the Engineering Changes

#### 1.1 The security boundary: from audit logic to hardware isolation

| Dimension | Process-level sandbox (shared container + soft isolation) | CubeSandbox (MicroVM hardware isolation) |
|:---|:---|:---|
| Isolation mechanism | Multiple users in one container, setuid/setgid downgrade + sandbox user pool | One MicroVM per session, hardware-level isolation |
| Kernel | Shared kernel; an escape/kernel exploit pierces every user on the host | Independent kernel; an escape affects only that one MicroVM |
| Filesystem | Shared, guarded by mode 0700 + chown | Private filesystem, physically isolated |
| Namespaces | Shared PID/IPC/network namespaces | All independent |

Resource boundaries and the failure blast radius shrank accordingly: hitting the memory/CPU cap OOM-kills that VM only, leaving neighbors untouched; --writable-layer-size 1G is a VM-level cap, so a full disk affects only that VM; the impact of a kernel panic contracts from "the whole node goes down" to "one VM goes down; other users never notice".

#### 1.2 Defensive code removal: about half of the original bash.py

With VM-level isolation, all the code that existed "to survive in a shared container" could be deleted wholesale — about half of the original bash.py. It included the BashCommandAuditor whitelist, the DangerousCodeDetector scanner, the sandbox_user_manager user pool, SceneCapture/ResourceSampler, the global concurrency gate asyncio.Semaphore(6), and assorted chown/chmod privilege patching.

After the rewrite, bash.py went from 12 steps to 7, and bash_executor.py from 339 lines to about 135. At the same time, the sandbox unblocked every Linux command — users can freely install applications and components. That was impossible under the process-level sandbox, where all users shared one Python environment and anyone's package installs would affect everyone else.

#### 1.3 Measured data: unblocking interception delivers real efficiency

How large was the interception cost? One week of production data from the process-level sandbox: 8,094 intercepted executions in total — 5,210 Forbidden operation and 2,884 Command not allowed.

The Forbidden operation breakdown: absolute-path access 3,667 (70.4%), heredoc injection 752 (14.4%), process substitution 391 (7.5%). The most-banned commands in Command not allowed: date 2,243 (77.8%), cd 144 (5.0%), sleep 126 (4.4%), pwd 117 (4.1%).

The real cost of those interceptions is the model's endless retries. Take the for command: blocked under the process-level sandbox, the model kept trying workarounds until the session hit 3 minutes unresolved; with CubeSandbox everything unblocked, the same session completes in 16 seconds. Interceptions multiply session turns, total task time, and token consumption.

#### 1.4 The key architectural design: a complete separation of VFS and execution environment

We set the core architecture principle as: the execution environment is stateless and single-use; all state is carried by the host's session VFS. Four chained benefits follow:

- **State decoupled from compute**: a crashed, timed-out or destroyed sandbox leaves the data fully intact.
- **Credential minimization gains a physical basis**: secrets like ARTIFACT_PRIVATE_KEY never enter the sandbox.
- **Templates become reusable**: no business logic, keys or user data in templates — one template serves every tenant.
- **The privilege-downgrade chain is eliminated**: the host pre-chowns to 1000:1000; no sidecar/sudo/setuid.

The anti-leak design unfolds along the same principle: files are downloaded to a designated host directory first; once the sandbox is created, the working directory is mounted onto that directory for the task; afterward the host diffs the changes and uploads. The sandbox only executes — it never downloads or uploads artifacts, so secrets like JWT keys never land inside. API keys and similar credentials are held by CubeEgress and injected into outbound requests.

### 2. Key Issues and Fixes from Private Deployment

Below are the pitfalls we hit while deploying CubeSandbox privately, ordered by deployment progress. Each is written as symptom → root cause → fix, for those who deploy after us.

#### Issue 1: glibc too old — the OS had to be reinstalled

- **Symptom:** the kernel had already been fully PVM-ized when install.sh's preflight check reported the glibc version as insufficient (CubeSandbox v0.5.1 requires ≥ 2.31). With the kernel already converted, the only option was reinstalling the OS.
- **Lesson:** before kernel and disk work, make ldd --version the first command of the day — that one line saves a full round of rework.

#### Issue 2: /data/cubelet must be an XFS filesystem

- **Symptom:** install.sh reported ERROR: The filesystem that will host /data/cubelet is on '/data/cubelet' (type: ext4), which is not XFS.
- **Fix** (recommended after the OS reinstall and before PVM-izing): format the data disk as XFS and mount it — mkfs.xfs -f -m reflink=1,crc=1 /dev/vdb1 — then fetch the UUID via blkid, write it into /etc/fstab for persistence, and mount -a.

One practical detail: mkfs may report /dev/vdb contains a mounted filesystem. Use fuser -mv /data to find the holders (usually dockerd), stop docker, then umount /data; if still held, umount -l, format and mount, then systemctl start docker.

If the system disk has enough space and defaults to XFS, there is an alternative: stop the cube services → create the directory on XFS → rsync the data over → mount --bind → verify reflink=1 → persist into fstab → reinstall.

#### Issue 3: the default network CIDR conflicts with existing host routes

- **Symptom:** install.sh reported ERROR: default CubeSandbox network CIDR '192.168.0.0/18' conflicts with existing host network (route 192.168.0.0/16).
- **Fix:** set CUBE_SANDBOX_NETWORK_CIDR=172.18.0.0/18 in .env. In our deployment the conflict disappeared after the change. The official troubleshooting doc, docs/guide/troubleshooting/local-network-cidr-conflict.md, also notes: clean up the leftover cube-dev NIC before changing the range.

#### Issue 4: DNS cannot resolve intranet domains

- **Background:** CubeSandbox's default DNS cannot resolve intranet domains; the DNS server must be replaced so both intranet and internet resolve.
- **Fix:** change default_dns_servers in /usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml to the intranet DNS, then systemctl restart cube-sandbox-cubelet.service and recreate the template. Besides the global Cubelet config, you can also specify DNS per template — cubemastercli template create-from-image --dns, or the SDK's Template.build (added in #485) — without affecting other templates.
- **Key point:** template creation packs default_dns_servers into the template. Changing only the host config has no effect on newly created sandboxes; after the change you must rebuild the template.

Also, /etc/resolv.conf gets repeatedly reset to the public-cloud nameservers by NetworkManager/reboot, breaking network during installation; point it at a nameserver that reaches both intranet and internet before installing, and afterwards lock it with chattr +i /etc/resolv.conf. Note that the lock will break later NetworkManager and DHCP updates — configuring dns=none in NetworkManager is the safer approach.

#### Issue 5: host-mount rejected as outside the allowed mount prefixes

- **Symptom:** sandbox creation failed with ApiError: CubeMaster returned error code 130400: "host-mount" entry[0]: hostPath "/data/sandbox/sessions/..." is not within an allowed mount prefix.
- **Fix:** edit /usr/local/services/cubetoolbox/CubeMaster/conf.yaml on the control node, add prefixes like allowed_host_mount_prefixes: - /data/sandbox/ under extra_conf, then systemctl restart cube-sandbox-cubemaster.service.
- **Field note:** after upgrading to CubeSandbox 0.5.1 we chased this in circles — the point is that the config lives in CubeMaster's config file, not Cubelet's.

#### Issue 6: WEBUI port adjustment

After install, ports are already written into the compose file and health-check URLs from the env. To change them: stop cube-sandbox-webui.service → clean up leftover containers and networks → sed the port in /usr/local/services/cubetoolbox/webui/docker-compose.yaml → sync WEB_UI_HOST_PORT in .one-click.env → restart. The faster way is to update the env and reinstall, answering N when asked whether to keep the deployed configuration.

#### Issue 7: slow Python startup — a custom-image PYTHONPATH issue

- **Symptom:** simple Python commands inside the Cube sandbox took 3–4 seconds, while bash commands were fine.
- **Root cause:** the PYTHONPATH in the custom base image made every startup attempt to import matplotlib.
- **Fix:** remove the relevant PYTHONPATH entries from the base image and the problem went away; further slimming of PYTHONPATH later cut script-start time significantly.

#### Issue 8: CFS mounts degrading file operations

- **Symptom:** one task's total time grew from 25 minutes to 114 minutes, with the sandbox portion going from 10 minutes to 74.
- **Root cause:** degraded CFS file-operation performance — heavy small-file I/O passes through virtio-fs and then network storage, two layers of latency stacked.
- **Fix:** drop the CFS mount and switch to local-disk operations; file performance returned to process-sandbox levels. We also added disk-expansion and real-time cleanup mechanisms plus a session-directory cleanup script (/opt/scripts/cleanup_sandbox.py — daily at 4:03 and every 7 minutes).

#### Issue 9: environment-variable injection and egress configuration

Two differences from the official e2b deserve mention:

**First, environment variables.** Variables passed through the e2b SDK's envs parameter are not injected into the container's entrypoint process — only commands executed via envd (such as commands.run) can read them — which matches E2B's semantics. Our business needed the entrypoint process to see them too, so we built our own environment-variable injection, with a replace-all rather than merge strategy.

**Second, egress.** The configuration chain: change the cubelet conf.yaml DNS settings so intranet DNS resolves → restart cubelet → recreate the template → set allow_internet_access and the network.allow_out whitelist at sandbox creation.

Sandboxes we expose deny egress by default and allow by whitelist (allow_internet_access=False plus allow_out). Two pieces of upstream feedback: CubeEgress does HTTPS credential injection — CubeEgress must be enabled, and the template must carry the Cube root certificate (the default --with-cube-ca bakes it into the template).

### 3. Distilled Lessons

- **Make ldd --version the first command of the day:** glibc decides the OS choice; a mismatch forces a full reinstall.
- **Plan the disks right after reinstall:** format /data as XFS (reflink=1,crc=1) before PVM-izing — the wrong order means rolling back and redoing it.
- **Configure the network trio early:** pick a CIDR clear of existing routes; point cubelet's default_dns_servers at intranet DNS and rebuild templates; lock /etc/resolv.conf with chattr +i.
- **The mount whitelist changes in CubeMaster:** extra_conf.allowed_host_mount_prefixes lives in CubeMaster's config file, not Cubelet's.
- **Leak prevention is architectural:** credentials stay in the API process + CubeEgress injects them on egress; they are physically unreachable from inside the sandbox.
- **Keep custom images lean:** stray imports in PYTHONPATH slow down every startup.
- **Exposed sandboxes deny egress by default and allow by whitelist.**

### 4. Deployment Scale and Measured Results

In July we launched the canary in our IDC environment; the next day we entered canary observation, running existing agent-generated code in Cube sandboxes. Over the canary covering 400+ users, we created 9K+ instances cumulatively, peaking at 70+ creates per minute.

After full rollout in early August, the peak reached 200 creates per minute, averaging 40–50K per day. Instance spec is 1 core / 2 GiB, with lifetimes usually under 3 minutes.

By September, the system was creating 60–70K sandbox instances per workday under a use-and-destroy policy.

On cost: machine resources did rise compared to the process-level sandbox — that is the inherent overhead of hardware-level MicroVM isolation. But resource consumption is governed by the lifecycle policy: the sandbox is destroyed the moment a command finishes, and session state lives on the host VFS, never persisting with instances.

On production availability: the system has run continuously for 4 months with no sandbox-caused incidents. The only two incidents in its history were both caused by CFS mounts — the Issue 8 scenario — and neither has recurred since switching to local disk. Sandbox creation success rate is also near 100%.
