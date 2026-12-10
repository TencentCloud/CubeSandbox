<script setup>
import { computed } from 'vue'
import { useRoute } from 'vitepress'

const route = useRoute()
const isZh = computed(() => route.path.startsWith('/zh/'))

const metaBarData = computed(() => isZh.value ? {
  tag: 'CubeSandbox',
  engine: '基于 RustVMM 与 KVM 内核构建',
  badges: ['Apache-2.0 开源协议', 'CNCF Landscape 项目', 'E2B SDK 兼容']
} : {
  tag: 'CubeSandbox',
  engine: 'Engineered with RustVMM & KVM',
  badges: ['Apache-2.0 License', 'CNCF Landscape', 'E2B SDK Compatible']
})

const benchmarkMetrics = computed(() => isZh.value ? [
  {
    value: '< 60ms',
    label: '极速冷启动',
    detail: '快照池化克隆，跳过内核引导耗时'
  },
  {
    value: '< 5MB',
    label: '单沙箱内存底噪',
    detail: '内存写时复制共享，单机数千并发'
  },
  {
    value: '1:1 MicroVM',
    label: '硬件级强隔离',
    detail: '每个沙箱专属轻量独立操作系统内核'
  },
  {
    value: 'Drop-in',
    label: 'E2B SDK 兼容平替',
    detail: '兼容 E2B SDK 接口，替换环境变量即可平滑切换'
  }
] : [
  {
    value: '< 60ms',
    label: 'Instant Cold Start',
    detail: 'Snapshot clones bypass kernel boot overhead'
  },
  {
    value: '< 5MB',
    label: 'Memory Overhead',
    detail: 'CoW page sharing, thousands per node'
  },
  {
    value: '1:1 MicroVM',
    label: 'Hardware Isolation',
    detail: 'Dedicated guest OS kernel per sandbox'
  },
  {
    value: 'Drop-in',
    label: 'E2B SDK Compatible',
    detail: 'Compatible with E2B SDK, switch seamlessly via env var'
  }
])

const headerData = computed(() => isZh.value ? {
  title: '专为 AI Agent 构建的下一代虚拟化沙箱底座',
  description: '从内核级 MicroVM 硬件隔离、百毫秒级内存写时复制分叉，到 Cubestor 跨机存储、动态扩缩容与 K8s 灰度运维，支撑大规模自主智能体稳定并发执行。'
} : {
  title: 'Next-Gen Virtualized Sandbox Infrastructure for AI Agents',
  description: 'From hardware-isolated MicroVM kernels and sub-100ms CoW memory forks to Cubestor cross-node storage, dynamic resizing, and canary Kubernetes rollouts for production agent execution.'
})

const features = computed(() => isZh.value ? [
  {
    id: 'startup',
    index: '01',
    category: 'SYS_CORE // SNAPSHOT_ENGINE',
    metric: 'LATENCY: SUB_60ms // COLD_START',
    title: '极速冷启动与内存快照分叉',
    summary: '基于内核写时复制（CoW）与轻量内存池化预热，跳过传统虚机及系统内核引导损耗。单次快照克隆与沙箱拉起压缩在数十毫秒以内，实现智能体即开即用的瞬态并发执行。',
    link: '/zh/guide/snapshot-rollback-clone',
    action: '查看快照与克隆架构',
    spanClass: 'grid-span-7'
  },
  {
    id: 'isolation',
    index: '02',
    category: 'SYS_ISOLATION // HARDWARE_VIRT',
    metric: 'BOUNDARY: RING_0_DEDICATED',
    title: '硬件级 MicroVM 独立内核隔离',
    summary: '每个沙箱独享专属轻量操作系统内核（Guest OS），在宿主机物理边界与 KVM 虚拟化屏障内严格隔离，彻底隔绝沙箱内部未经审查代码的提权与跨租户逃逸。',
    link: '/zh/architecture/overview',
    action: '查看架构设计与边界',
    spanClass: 'grid-span-5'
  },
  {
    id: 'e2b',
    index: '03',
    category: 'SYS_COMPAT // E2B_SDK',
    metric: 'API: E2B_COMPATIBLE // DROP_IN',
    title: 'E2B SDK 接口兼容平替',
    summary: '对外兼容 E2B SDK 接口，替换一个环境变量即可从 E2B 云端无缝切换至私有化沙箱，零业务客户端代码改动。',
    link: '/zh/guide/tutorials/sdk/python',
    action: '查看 SDK 使用教程',
    spanClass: 'grid-span-4'
  },
  {
    id: 'network',
    index: '04',
    category: 'SYS_NET // EBPF_L7_GATEWAY',
    metric: 'FILTER: TC_EGRESS // SECRET_SHIELD',
    title: 'eBPF 内核网络与安全凭据代理',
    summary: '内核层挂载 eBPF 探针执行沙箱间无损硬隔离；内置 L7 安全反向代理支持精细化域名/路径/端口鉴权与凭据动态注入，API 密钥全程对沙箱内执行代码物理不可见。',
    link: '/zh/guide/network-policy',
    action: '查看网络安全策略',
    spanClass: 'grid-span-4'
  },
  {
    id: 'density',
    index: '05',
    category: 'SYS_DENSITY // DAMON_COW',
    metric: 'DENSITY: 1000+ // RECLAIM',
    title: 'MB 级超低开销与主动内存回收',
    summary: '通过内核写时复制与 Linux DAMON 主动闲置内存回收，将单沙箱常驻内存开销压至 MB 级并及时归还峰值后闲置页，单台物理机可高密度运行数千沙箱实例。',
    link: '/zh/guide/memory-reclaim',
    action: '查看内存回收与密度优化',
    spanClass: 'grid-span-4'
  },
  {
    id: 'cubestor',
    index: '06',
    category: 'SYS_STORAGE // CUBESTOR_HYBRID',
    metric: 'LOCAL_IO: 175ms // CROSS_NODE',
    title: '全新分层存储引擎 Cubestor',
    summary: '本地 XFS 承接运行时热读写（模板启动 189ms、本机恢复 175ms），共享层按需拉取与块级增量同步实现跨机恢复与冷启动；紧凑块映射大幅节省空间并支持插件扩展。',
    link: '/zh/architecture/cubestor-storage',
    action: '查看 Cubestor 架构与基准',
    spanClass: 'grid-span-4'
  },
  {
    id: 'state',
    index: '07',
    category: 'SYS_STATE // DELTA_TREE',
    metric: 'CHECKPOINT: DELTA_TREE',
    title: '多维状态时光机与分支回退',
    summary: '毫秒级捕获沙箱运行时增量快照（支持全量与纯文件系统快照）。支持任意检查点无损回退或分叉出多条平行探索分支，专为决策树验证与强化学习训练设计。',
    link: '/zh/guide/snapshot-rollback-clone',
    action: '查看状态分叉原理',
    spanClass: 'grid-span-4'
  },
  {
    id: 'resize',
    index: '08',
    category: 'SYS_ELASTIC // DYNAMIC_RESIZE',
    metric: 'SCALE: CPU / RAM / ROOTFS',
    title: '免重建模板的动态规格扩缩容',
    summary: '无需为不同资源规格维护多份模板，创建沙箱时直接按需热插拔扩展 CPU 与内存并在线扩大 Rootfs，基于同一份预热快照弹性交付多档算力规格。',
    link: '/zh/guide/dynamic-cpu-memory-resize',
    action: '查看动态扩缩容指南',
    spanClass: 'grid-span-4'
  },
  {
    id: 'recovery',
    index: '09',
    category: 'SYS_HA // RECOVERY',
    metric: 'HA: EVACUATE + AUTO',
    title: '跨机器故障恢复与本地自愈',
    summary: '计算节点故障或下线时可一键跨节点驱逐重建沙箱，宿主机重启后本地自动拉起，配合 NodeID 动态路由跟随与业务 Webhook 通知保障业务连续性。',
    link: '/zh/guide/node-operations',
    action: '查看节点故障处置',
    spanClass: 'grid-span-3'
  },
  {
    id: 'deploy',
    index: '10',
    category: 'SYS_INFRA // K8S_CANARY',
    metric: 'ROLLOUT: BLUE_GREEN',
    title: 'K8s 灰度升级与弹性集群编排',
    summary: '支持通过标准 Helm 流程对计算节点执行分批蓝绿灰度升级与回滚，升级期间自动暂停恢复保护存量沙箱，Pod Network 部署避免与宿主机端口或 CNI 冲突。',
    link: '/zh/guide/kubernetes/upgrade',
    action: '查看 K8s 灰度升级指南',
    spanClass: 'grid-span-3'
  },
  {
    id: 'volume',
    index: '11',
    category: 'SYS_STORAGE // VOLUME_BUS',
    metric: 'STORAGE: HOTPLUG_MOUNT',
    title: '解耦式 Volume 与运行中热挂载',
    summary: '存储生命周期与沙箱解耦，支持向运行中沙箱动态挂载卷（virtiofs 热插拔）、SDK 经 S3 预签名直读绕开控制面，并内置 S3、JuiceFS、NFS、COS 等插件。',
    link: '/zh/guide/volume',
    action: '查看 Volume 使用',
    spanClass: 'grid-span-3'
  },
  {
    id: 'arm',
    index: '12',
    category: 'SYS_ARCH // AARCH64_NATIVE',
    metric: 'ISA: ARM64_FULL_STACK',
    title: 'ARM64 全栈原生指令支持',
    summary: '针对 ARM64 指令集全链路深度优化，从底层微虚拟化层、轻量操作系统内核到镜像构建与自动化部署全流程 100% 原生运行，提供顶尖能效比。',
    link: '/zh/blog/posts/2026-07-03-cubesandbox-v0.5.0-release#二、arm-原生支持-正式开启-双轨架构-时代',
    action: '查看 ARM 原生支持解读',
    spanClass: 'grid-span-3'
  }
] : [
  {
    id: 'startup',
    index: '01',
    category: 'SYS_CORE // SNAPSHOT_ENGINE',
    metric: 'LATENCY: SUB_60ms // COLD_START',
    title: 'Sub-60ms Cold Start & Memory Snapshot Forking',
    summary: 'Pre-warmed memory pooling combined with Copy-on-Write micro-clones eliminates standard kernel boot overhead. Sub-60ms instance instantiation powers instant, deterministic agent workflows.',
    link: '/guide/snapshot-rollback-clone',
    action: 'Explore Snapshot & Clone',
    spanClass: 'grid-span-7'
  },
  {
    id: 'isolation',
    index: '02',
    category: 'SYS_ISOLATION // HARDWARE_VIRT',
    metric: 'BOUNDARY: RING_0_DEDICATED',
    title: 'Hardware-level MicroVM Kernel Isolation',
    summary: 'Every sandbox executes within its own dedicated Linux kernel inside a lightweight MicroVM boundary, physically preventing container breakouts and malicious host compromise.',
    link: '/architecture/overview',
    action: 'Explore Architecture Boundary',
    spanClass: 'grid-span-5'
  },
  {
    id: 'e2b',
    index: '03',
    category: 'SYS_COMPAT // E2B_SDK',
    metric: 'API: E2B_COMPATIBLE // DROP_IN',
    title: 'E2B SDK Drop-in Compatible',
    summary: 'Compatible with E2B SDK interface. Switch from E2B Cloud seamlessly by changing one environment variable — zero client code changes.',
    link: '/guide/tutorials/sdk/python',
    action: 'Explore SDK Tutorial',
    spanClass: 'grid-span-4'
  },
  {
    id: 'network',
    index: '04',
    category: 'SYS_NET // EBPF_L7_GATEWAY',
    metric: 'FILTER: TC_EGRESS // SECRET_SHIELD',
    title: 'eBPF Kernel Egress & L7 Credential Proxy',
    summary: 'Kernel-level eBPF TC hooks enforce strict inter-sandbox isolation. Built-in L7 security reverse proxy manages domain/port/route authorization and automatic credential injection without code exposure.',
    link: '/guide/network-policy',
    action: 'Explore Network Security',
    spanClass: 'grid-span-4'
  },
  {
    id: 'density',
    index: '05',
    category: 'SYS_DENSITY // DAMON_COW',
    metric: 'DENSITY: 1000+ // RECLAIM',
    title: 'MB-level Footprint & DAMON Reclaim',
    summary: 'Shared CoW memory pages and Linux DAMON proactive cold-page reclaim compress per-sandbox memory overhead to single-digit MBs and reclaim idle post-peak RAM for thousands of instances per host.',
    link: '/guide/memory-reclaim',
    action: 'Explore Memory Reclaim',
    spanClass: 'grid-span-4'
  },
  {
    id: 'cubestor',
    index: '06',
    category: 'SYS_STORAGE // CUBESTOR_HYBRID',
    metric: 'LOCAL_IO: 175ms // CROSS_NODE',
    title: 'Cubestor Hybrid Storage Engine',
    summary: 'Node-local XFS handles hot runtime I/O (189ms template start, 175ms local resume), while on-demand shared fetching and incremental block sync deliver fast cross-node restore with compact storage.',
    link: '/architecture/cubestor-storage',
    action: 'Explore Cubestor Architecture',
    spanClass: 'grid-span-4'
  },
  {
    id: 'state',
    index: '07',
    category: 'SYS_STATE // DELTA_TREE',
    metric: 'CHECKPOINT: DELTA_TREE',
    title: 'State Time Machine & Tree Forking',
    summary: 'Millisecond checkpoints capture full or filesystem-only runtime deltas. Roll back seamlessly or fork divergent exploration paths for complex agent decision-tree validation and RL.',
    link: '/guide/snapshot-rollback-clone',
    action: 'Explore State Branching',
    spanClass: 'grid-span-4'
  },
  {
    id: 'resize',
    index: '08',
    category: 'SYS_ELASTIC // DYNAMIC_RESIZE',
    metric: 'SCALE: CPU / RAM / ROOTFS',
    title: 'Dynamic CPU, RAM & Rootfs Resize',
    summary: 'Scale CPU and memory via hotplug and expand Rootfs online at sandbox creation without rebuilding templates — deliver multiple compute tiers from a single warm snapshot.',
    link: '/guide/dynamic-cpu-memory-resize',
    action: 'Explore Dynamic Resize',
    spanClass: 'grid-span-4'
  },
  {
    id: 'recovery',
    index: '09',
    category: 'SYS_HA // RECOVERY',
    metric: 'HA: EVACUATE + AUTO',
    title: 'Cross-Node Failover & Auto-Recovery',
    summary: 'Evacuate and rebuild sandboxes onto healthy nodes on host failure, auto-recover local sandboxes after reboots, and keep traffic intact with NodeID dynamic routing and Webhooks.',
    link: '/guide/node-operations',
    action: 'Explore Fault Recovery',
    spanClass: 'grid-span-3'
  },
  {
    id: 'deploy',
    index: '10',
    category: 'SYS_INFRA // K8S_CANARY',
    metric: 'ROLLOUT: BLUE_GREEN',
    title: 'K8s Canary Upgrades & Cluster Ops',
    summary: 'Roll out Kubernetes compute nodes in controlled blue-green canary batches via Helm with automatic pause-resume protection and Pod Network isolation to prevent host conflicts.',
    link: '/guide/kubernetes/upgrade',
    action: 'Explore K8s Canary Upgrade',
    spanClass: 'grid-span-3'
  },
  {
    id: 'volume',
    index: '11',
    category: 'SYS_STORAGE // VOLUME_BUS',
    metric: 'STORAGE: HOTPLUG_MOUNT',
    title: 'Decoupled Volume & Live Hot-Attach',
    summary: 'Attach volumes to running sandboxes dynamically over virtiofs, read directly via S3 presigned URLs bypassing the control plane, and plug in S3, JuiceFS, NFS, or COS drivers.',
    link: '/guide/volume',
    action: 'Explore Volumes',
    spanClass: 'grid-span-3'
  },
  {
    id: 'arm',
    index: '12',
    category: 'SYS_ARCH // AARCH64_NATIVE',
    metric: 'ISA: ARM64_FULL_STACK',
    title: 'Native ARM64 Architecture Pipeline',
    summary: 'Deep optimization for AArch64 instruction sets spanning the custom hypervisor, minimal kernel, and OCI image execution, delivering peak density and efficiency.',
    link: '/blog/posts/2026-07-03-cubesandbox-v0.5.0-release#_2-arm-native-support-officially-entering-the-dual-track-architecture-era',
    action: 'Explore ARM Native Support',
    spanClass: 'grid-span-3'
  }
])
</script>

<template>
  <section class="blueprint-section" aria-labelledby="blueprint-heading">
    <div class="blueprint-container">
      
      <!-- Top Architecture & Trust Meta Header -->
      <div class="blueprint-meta-bar">
        <div class="blueprint-meta-group">
          <span class="meta-tag meta-tag--primary">{{ metaBarData.tag }}</span>
          <span class="meta-engine">{{ metaBarData.engine }}</span>
        </div>
        <div class="blueprint-trust-group" aria-hidden="true">
          <span v-for="badge in metaBarData.badges" :key="badge" class="trust-badge">
            <span class="trust-dot" />
            {{ badge }}
          </span>
        </div>
      </div>

      <div class="blueprint-intro">
        <h2 id="blueprint-heading" class="blueprint-title">{{ headerData.title }}</h2>
        <p class="blueprint-description">{{ headerData.description }}</p>
      </div>

      <!-- 4-Pillar Hardcore Benchmark Metrics Strip -->
      <div class="benchmark-strip" role="region" :aria-label="isZh ? '核心性能基准指标' : 'Core Performance Benchmarks'">
        <div
          v-for="metric in benchmarkMetrics"
          :key="metric.label"
          class="benchmark-item"
        >
          <div class="benchmark-val-box">
            <span class="benchmark-val">{{ metric.value }}</span>
          </div>
          <div class="benchmark-label">{{ metric.label }}</div>
          <div class="benchmark-sub">{{ metric.detail }}</div>
        </div>
      </div>

      <!-- Monolithic Blueprint Chassis -->
      <div class="blueprint-chassis">
        <!-- Corner Crosshairs -->
        <span class="chassis-crosshair ch-top-left" aria-hidden="true">+</span>
        <span class="chassis-crosshair ch-top-right" aria-hidden="true">+</span>
        <span class="chassis-crosshair ch-bottom-left" aria-hidden="true">+</span>
        <span class="chassis-crosshair ch-bottom-right" aria-hidden="true">+</span>

        <div class="blueprint-grid">
          <a
            v-for="item in features"
            :key="item.id"
            :href="item.link"
            class="cell-panel"
            :class="[item.spanClass, `cell--${item.id}`]"
          >
            <!-- Cell Border Flare on Hover -->
            <div class="cell-border-glow" aria-hidden="true" />

            <!-- Cell Header Plate -->
            <div class="cell-header">
              <div class="cell-index-box">
                <span class="cell-index">{{ item.index }}</span>
                <span class="cell-category">{{ item.category }}</span>
              </div>
              <div class="cell-metric-box">
                <span class="cell-metric">{{ item.metric }}</span>
              </div>
            </div>

            <!-- Technical Vector Schematic Graphic -->
            <div class="cell-schematic" aria-hidden="true">
              <!-- Schematic 01: Memory Baseline & COW Branch Topology -->
              <svg v-if="item.id === 'startup'" viewBox="0 0 520 120" fill="none" class="schematic-svg">
                <!-- Time Scale Axis -->
                <line x1="20" y1="20" x2="500" y2="20" stroke="currentColor" stroke-width="1" stroke-opacity="0.25" />
                <line x1="20" y1="16" x2="20" y2="24" stroke="currentColor" stroke-width="1" stroke-opacity="0.5" />
                <line x1="140" y1="17" x2="140" y2="23" stroke="currentColor" stroke-width="1" stroke-opacity="0.3" />
                <line x1="260" y1="17" x2="260" y2="23" stroke="currentColor" stroke-width="1" stroke-opacity="0.3" />
                <line x1="380" y1="17" x2="380" y2="23" stroke="currentColor" stroke-width="1" stroke-opacity="0.3" />
                <line x1="500" y1="16" x2="500" y2="24" stroke="currentColor" stroke-width="1" stroke-opacity="0.5" />
                <text x="20" y="12" fill="currentColor" fill-opacity="0.45" font-size="8" font-family="monospace">0ms</text>
                <text x="140" y="12" fill="currentColor" fill-opacity="0.45" font-size="8" font-family="monospace">15ms</text>
                <text x="260" y="12" fill="currentColor" fill-opacity="0.45" font-size="8" font-family="monospace">30ms</text>
                <text x="380" y="12" fill="currentColor" fill-opacity="0.45" font-size="8" font-family="monospace">45ms</text>
                <text x="460" y="12" fill="currentColor" fill-opacity="0.75" font-size="8" font-family="monospace">&lt;60ms COLD</text>

                <!-- Baseline Memory Track -->
                <rect x="20" y="38" width="130" height="20" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" fill="currentColor" fill-opacity="0.04" />
                <text x="28" y="51" fill="currentColor" fill-opacity="0.9" font-size="9" font-family="monospace" font-weight="bold">MEM_POOL_BASE</text>
                
                <!-- Bus connection line -->
                <path d="M150 48 H210" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" />
                <circle cx="210" cy="48" r="2.5" fill="currentColor" />

                <!-- 3 COW Forked Branches -->
                <!-- Branch A -->
                <path d="M210 48 V38 H270" stroke="currentColor" stroke-width="1" stroke-dasharray="2 2" stroke-opacity="0.6" />
                <rect x="270" y="28" width="160" height="18" stroke="currentColor" stroke-width="1" stroke-opacity="0.5" />
                <text x="278" y="40" fill="currentColor" fill-opacity="0.8" font-size="8.5" font-family="monospace">INST_01: ΔMEM +1.8MB [18ms]</text>

                <!-- Branch B -->
                <path d="M210 48 H270" stroke="currentColor" stroke-width="1" stroke-opacity="0.8" />
                <rect x="270" y="52" width="160" height="18" stroke="currentColor" stroke-width="1" stroke-opacity="0.5" />
                <text x="278" y="64" fill="currentColor" fill-opacity="0.8" font-size="8.5" font-family="monospace">INST_02: ΔMEM +2.4MB [22ms]</text>

                <!-- Branch C -->
                <path d="M210 48 V86 H270" stroke="currentColor" stroke-width="1" stroke-dasharray="2 2" stroke-opacity="0.6" />
                <rect x="270" y="76" width="160" height="18" stroke="currentColor" stroke-width="1" stroke-opacity="0.5" />
                <text x="278" y="88" fill="currentColor" fill-opacity="0.8" font-size="8.5" font-family="monospace">INST_03: ΔMEM +1.4MB [27ms]</text>

                <!-- Signal Arrow -->
                <path d="M440 61 L460 61 L455 57 M460 61 L455 65" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" />
                <text x="468" y="64" fill="currentColor" fill-opacity="0.65" font-size="8" font-family="monospace">READY</text>
              </svg>

              <!-- Schematic 02: Hardware-level MicroVM Dual Boundary -->
              <svg v-if="item.id === 'isolation'" viewBox="0 0 340 120" fill="none" class="schematic-svg">
                <!-- Outer Host Boundary (Octagon / Beveled Frame) -->
                <path d="M40 15 H300 L320 35 V85 L300 105 H40 L20 85 V35 Z" stroke="currentColor" stroke-width="1" stroke-opacity="0.35" stroke-dasharray="4 2" />
                <text x="45" y="27" fill="currentColor" fill-opacity="0.4" font-size="7.5" font-family="monospace">HOST_BARRIER: DEV_KVM_IOCTL</text>
                
                <!-- Intermediate Interception Shield -->
                <rect x="50" y="38" width="240" height="58" stroke="currentColor" stroke-width="1" stroke-opacity="0.5" fill="currentColor" fill-opacity="0.03" />
                <line x1="50" y1="48" x2="290" y2="48" stroke="currentColor" stroke-width="0.8" stroke-opacity="0.25" />
                <text x="58" y="45" fill="currentColor" fill-opacity="0.6" font-size="7.5" font-family="monospace">HYPERVISOR_MEM_SHIELD // TRAP_VECTOR</text>

                <!-- Inner Ring-0 Guest OS Kernel Space -->
                <rect x="70" y="56" width="200" height="32" stroke="currentColor" stroke-width="1" stroke-opacity="0.8" fill="currentColor" fill-opacity="0.06" />
                <circle cx="85" cy="72" r="3" fill="currentColor" fill-opacity="0.8" />
                <text x="96" y="70" fill="currentColor" font-size="8.5" font-family="monospace" font-weight="bold">DEDICATED_GUEST_KERNEL</text>
                <text x="96" y="81" fill="currentColor" fill-opacity="0.5" font-size="7" font-family="monospace">RING_0 // CR3:0x7FFF // ZERO_SHARE</text>
              </svg>

              <!-- Schematic 03: E2B Wire Protocol Interface Pinout -->
              <svg v-if="item.id === 'e2b'" viewBox="0 0 280 88" fill="none" class="schematic-svg">
                <!-- E2B Standard Client Side -->
                <rect x="15" y="16" width="95" height="56" stroke="currentColor" stroke-width="1" stroke-opacity="0.5" fill="currentColor" fill-opacity="0.03" />
                <text x="22" y="30" fill="currentColor" fill-opacity="0.85" font-size="8" font-family="monospace" font-weight="bold">E2B_SDK_CLIENT</text>
                <text x="22" y="44" fill="currentColor" fill-opacity="0.4" font-size="7" font-family="monospace">PIN_01: EXEC_CMD</text>
                <text x="22" y="54" fill="currentColor" fill-opacity="0.4" font-size="7" font-family="monospace">PIN_02: FS_IO_STREAM</text>
                <text x="22" y="64" fill="currentColor" fill-opacity="0.4" font-size="7" font-family="monospace">PIN_03: ENV_INJECT</text>

                <!-- Pin Wire Interface Interlock -->
                <line x1="110" y1="40" x2="160" y2="40" stroke="currentColor" stroke-width="1" stroke-opacity="0.7" />
                <line x1="110" y1="50" x2="160" y2="50" stroke="currentColor" stroke-width="1" stroke-opacity="0.7" />
                <circle cx="135" cy="40" r="2" fill="currentColor" />
                <circle cx="135" cy="50" r="2" fill="currentColor" />
                <text x="114" y="32" fill="currentColor" fill-opacity="0.6" font-size="6.5" font-family="monospace">WIRE_SYNC</text>

                <!-- Cube Backend Receiver -->
                <rect x="160" y="16" width="105" height="56" stroke="currentColor" stroke-width="1" stroke-opacity="0.7" fill="currentColor" fill-opacity="0.05" />
                <text x="168" y="30" fill="currentColor" font-size="8" font-family="monospace" font-weight="bold">CUBE_ROUTER_BUS</text>
                <text x="168" y="44" fill="currentColor" fill-opacity="0.5" font-size="7" font-family="monospace">TARGET: LOCAL_DAEMON</text>
                <text x="168" y="54" fill="currentColor" fill-opacity="0.5" font-size="7" font-family="monospace">ADAPTER: PASS_THROUGH</text>
                <text x="168" y="64" fill="currentColor" fill-opacity="0.75" font-size="7" font-family="monospace">OVERHEAD: 0.00ms</text>
              </svg>

              <!-- Schematic 04: eBPF TC Filter & L7 Shield Matrix -->
              <svg v-if="item.id === 'network'" viewBox="0 0 280 88" fill="none" class="schematic-svg">
                <!-- Packet Pipeline -->
                <line x1="15" y1="35" x2="265" y2="35" stroke="currentColor" stroke-width="0.8" stroke-dasharray="2 2" stroke-opacity="0.3" />
                <line x1="15" y1="55" x2="265" y2="55" stroke="currentColor" stroke-width="0.8" stroke-dasharray="2 2" stroke-opacity="0.3" />
                
                <!-- eBPF Hook Gate -->
                <rect x="40" y="18" width="80" height="52" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" fill="currentColor" fill-opacity="0.04" />
                <text x="46" y="30" fill="currentColor" fill-opacity="0.9" font-size="7.5" font-family="monospace" font-weight="bold">eBPF_TC_HOOK</text>
                <text x="46" y="42" fill="currentColor" fill-opacity="0.5" font-size="7" font-family="monospace">EGRESS_POL: PASS</text>
                <text x="46" y="52" fill="currentColor" fill-opacity="0.5" font-size="7" font-family="monospace">INTER_VM: DROP</text>
                <text x="46" y="62" fill="currentColor" fill-opacity="0.4" font-size="6.5" font-family="monospace">PORT: STRICT_MAP</text>

                <!-- Data Packet Flow -->
                <path d="M120 45 H155" stroke="currentColor" stroke-width="1.2" />
                <polygon points="155,42 161,45 155,48" fill="currentColor" />

                <!-- L7 Secret Injection Proxy -->
                <rect x="165" y="18" width="100" height="52" stroke="currentColor" stroke-width="1" stroke-opacity="0.75" fill="currentColor" fill-opacity="0.06" />
                <text x="172" y="30" fill="currentColor" font-size="7.5" font-family="monospace" font-weight="bold">L7_CRED_INJECT</text>
                <text x="172" y="42" fill="currentColor" fill-opacity="0.5" font-size="7" font-family="monospace">AUTH: BEARER_SIGN</text>
                <text x="172" y="52" fill="currentColor" fill-opacity="0.5" font-size="7" font-family="monospace">TOKEN: REDACTED_VM</text>
                <text x="172" y="62" fill="currentColor" fill-opacity="0.75" font-size="6.5" font-family="monospace">LEAK_RISK: ZERO</text>
              </svg>

              <!-- Schematic 05: Silicon Matrix Lattice Density & DAMON Reclaim -->
              <svg v-if="item.id === 'density'" viewBox="0 0 280 88" fill="none" class="schematic-svg">
                <!-- Lattice 4x3 MicroVM Density Matrix -->
                <g transform="translate(18, 14)">
                  <!-- 12 Matrix Cores -->
                  <rect x="0" y="0" width="22" height="15" stroke="currentColor" stroke-width="0.8" stroke-opacity="0.8" fill="currentColor" fill-opacity="0.12" />
                  <rect x="28" y="0" width="22" height="15" stroke="currentColor" stroke-width="0.8" stroke-opacity="0.5" />
                  <rect x="56" y="0" width="22" height="15" stroke="currentColor" stroke-width="0.8" stroke-opacity="0.8" fill="currentColor" fill-opacity="0.12" />
                  <rect x="84" y="0" width="22" height="15" stroke="currentColor" stroke-width="0.8" stroke-opacity="0.5" />

                  <rect x="0" y="22" width="22" height="15" stroke="currentColor" stroke-width="0.8" stroke-opacity="0.5" />
                  <rect x="28" y="22" width="22" height="15" stroke="currentColor" stroke-width="0.8" stroke-opacity="0.8" fill="currentColor" fill-opacity="0.12" />
                  <rect x="56" y="22" width="22" height="15" stroke="currentColor" stroke-width="0.8" stroke-opacity="0.5" />
                  <rect x="84" y="22" width="22" height="15" stroke="currentColor" stroke-width="0.8" stroke-opacity="0.8" fill="currentColor" fill-opacity="0.12" />

                  <rect x="0" y="44" width="22" height="15" stroke="currentColor" stroke-width="0.8" stroke-opacity="0.8" fill="currentColor" fill-opacity="0.12" />
                  <rect x="28" y="44" width="22" height="15" stroke="currentColor" stroke-width="0.8" stroke-opacity="0.5" />
                  <rect x="56" y="44" width="22" height="15" stroke="currentColor" stroke-width="0.8" stroke-opacity="0.8" fill="currentColor" fill-opacity="0.12" />
                  <rect x="84" y="44" width="22" height="15" stroke="currentColor" stroke-width="0.8" stroke-opacity="0.5" />
                </g>

                <!-- Bus Coordinator Block -->
                <rect x="145" y="14" width="120" height="59" stroke="currentColor" stroke-width="1" stroke-opacity="0.65" fill="currentColor" fill-opacity="0.04" />
                <text x="153" y="28" fill="currentColor" font-size="7.5" font-family="monospace" font-weight="bold">HOST_MEMORY_BUS</text>
                <text x="153" y="40" fill="currentColor" fill-opacity="0.55" font-size="7" font-family="monospace">OVERHEAD: &lt;5MB/VM</text>
                <text x="153" y="50" fill="currentColor" fill-opacity="0.55" font-size="7" font-family="monospace">DAMON: IDLE_RECLAIM</text>
                <text x="153" y="62" fill="currentColor" fill-opacity="0.85" font-size="7.5" font-family="monospace">CAP: 1000+ INST/NODE</text>
              </svg>

              <!-- Schematic 06: Cubestor Layered Overlay Storage -->
              <svg v-if="item.id === 'cubestor'" viewBox="0 0 280 88" fill="none" class="schematic-svg">
                <!-- Left: Sandbox Block Device Overlay -->
                <rect x="14" y="14" width="94" height="60" stroke="currentColor" stroke-width="1" stroke-opacity="0.7" fill="currentColor" fill-opacity="0.05" />
                <text x="21" y="28" fill="currentColor" font-size="7.5" font-family="monospace" font-weight="bold">CUBESTORD_DEV</text>
                <text x="21" y="40" fill="currentColor" fill-opacity="0.65" font-size="6.8" font-family="monospace">NVMe / NBD BLK</text>
                <text x="21" y="51" fill="currentColor" fill-opacity="0.5" font-size="6.5" font-family="monospace">FOLLOW: PAGE_CACHE</text>
                <text x="21" y="63" fill="currentColor" fill-opacity="0.85" font-size="6.8" font-family="monospace">RESUME: 175.4ms</text>

                <!-- Split Paths to Local & Share -->
                <path d="M108 32 H152" stroke="currentColor" stroke-width="1.1" stroke-opacity="0.85" />
                <polygon points="152,29 158,32 152,35" fill="currentColor" />
                <text x="115" y="27" fill="currentColor" fill-opacity="0.7" font-size="6.5" font-family="monospace">HOT_IO</text>

                <path d="M108 56 H152" stroke="currentColor" stroke-width="1" stroke-dasharray="2 2" stroke-opacity="0.65" />
                <polygon points="152,53 158,56 152,59" fill="currentColor" fill-opacity="0.7" />
                <text x="112" y="67" fill="currentColor" fill-opacity="0.55" font-size="6.2" font-family="monospace">MISS/SYNC</text>

                <!-- Top Right: Local XFS Tier -->
                <rect x="160" y="14" width="106" height="27" stroke="currentColor" stroke-width="1" stroke-opacity="0.75" fill="currentColor" fill-opacity="0.06" />
                <text x="167" y="26" fill="currentColor" font-size="7" font-family="monospace" font-weight="bold">LOCAL (XFS)</text>
                <text x="167" y="36" fill="currentColor" fill-opacity="0.55" font-size="6.5" font-family="monospace">DELTA_WRITES + CACHE</text>

                <!-- Bottom Right: Share Tier -->
                <rect x="160" y="47" width="106" height="27" stroke="currentColor" stroke-width="1" stroke-opacity="0.5" fill="currentColor" fill-opacity="0.03" />
                <text x="167" y="59" fill="currentColor" fill-opacity="0.85" font-size="7" font-family="monospace" font-weight="bold">SHARE (JFS/S3)</text>
                <text x="167" y="69" fill="currentColor" fill-opacity="0.5" font-size="6.5" font-family="monospace">BASELINE + CROSS_NODE</text>
              </svg>

              <!-- Schematic 07: State Delta Checkpoint Tree -->
              <svg v-if="item.id === 'state'" viewBox="0 0 280 88" fill="none" class="schematic-svg">
                <!-- Checkpoint Timeline Axis -->
                <line x1="25" y1="44" x2="255" y2="44" stroke="currentColor" stroke-width="0.8" stroke-opacity="0.35" />
                
                <!-- Node S0 -->
                <circle cx="45" cy="44" r="5" stroke="currentColor" stroke-width="1" fill="currentColor" fill-opacity="0.15" />
                <text x="39" y="61" fill="currentColor" fill-opacity="0.75" font-size="7.5" font-family="monospace">S0</text>

                <!-- Node S1 (Branching Point) -->
                <circle cx="110" cy="44" r="5" stroke="currentColor" stroke-width="1" fill="currentColor" fill-opacity="0.3" />
                <text x="104" y="61" fill="currentColor" fill-opacity="0.75" font-size="7.5" font-family="monospace">S1</text>

                <!-- Fork Upper Branch -->
                <path d="M110 44 Q 150 18, 190 21" stroke="currentColor" stroke-width="1" stroke-opacity="0.75" />
                <circle cx="190" cy="21" r="4" fill="currentColor" fill-opacity="0.8" />
                <text x="200" y="24" fill="currentColor" fill-opacity="0.85" font-size="7.5" font-family="monospace">FORK_A [MEM]</text>

                <!-- Fork Lower Branch -->
                <path d="M110 44 Q 150 70, 190 67" stroke="currentColor" stroke-width="1" stroke-opacity="0.75" />
                <circle cx="190" cy="67" r="4" fill="currentColor" fill-opacity="0.8" />
                <text x="200" y="70" fill="currentColor" fill-opacity="0.85" font-size="7.5" font-family="monospace">FORK_B [FS]</text>

                <!-- Reversible Arc Arrow -->
                <path d="M184 34 Q 145 32, 114 38" stroke="currentColor" stroke-width="0.8" stroke-dasharray="2 1" stroke-opacity="0.6" />
                <polygon points="114,38 121,35 120,40" fill="currentColor" />
                <text x="132" y="30" fill="currentColor" fill-opacity="0.55" font-size="6.5" font-family="monospace">ROLLBACK</text>
              </svg>

              <!-- Schematic 08: Dynamic CPU, RAM & Rootfs Resize -->
              <svg v-if="item.id === 'resize'" viewBox="0 0 280 88" fill="none" class="schematic-svg">
                <!-- Baseline Template -->
                <rect x="14" y="20" width="84" height="48" stroke="currentColor" stroke-width="1" stroke-opacity="0.5" fill="currentColor" fill-opacity="0.03" />
                <text x="21" y="33" fill="currentColor" fill-opacity="0.85" font-size="7.5" font-family="monospace" font-weight="bold">BASE_TPL</text>
                <text x="21" y="45" fill="currentColor" fill-opacity="0.5" font-size="6.8" font-family="monospace">2 vCPU / 1GiB</text>
                <text x="21" y="56" fill="currentColor" fill-opacity="0.5" font-size="6.8" font-family="monospace">ROOTFS: 2GiB</text>

                <!-- Expansion Arrow -->
                <path d="M98 44 H146" stroke="currentColor" stroke-width="1.2" />
                <polygon points="146,41 152,44 146,47" fill="currentColor" />
                <text x="103" y="37" fill="currentColor" fill-opacity="0.7" font-size="6.5" font-family="monospace">HOTPLUG</text>
                <text x="103" y="55" fill="currentColor" fill-opacity="0.55" font-size="6.2" font-family="monospace">+EXT4</text>

                <!-- Scaled Sandbox Instance -->
                <rect x="154" y="13" width="112" height="62" stroke="currentColor" stroke-width="1" stroke-opacity="0.8" fill="currentColor" fill-opacity="0.06" />
                <rect x="158" y="17" width="104" height="54" stroke="currentColor" stroke-width="0.6" stroke-dasharray="2 2" stroke-opacity="0.35" />
                <text x="164" y="29" fill="currentColor" font-size="7.5" font-family="monospace" font-weight="bold">ELASTIC_VM</text>
                <text x="164" y="42" fill="currentColor" fill-opacity="0.75" font-size="7" font-family="monospace">CPU: 2C -&gt; 8C</text>
                <text x="164" y="53" fill="currentColor" fill-opacity="0.75" font-size="7" font-family="monospace">RAM: 1G -&gt; 4G</text>
                <text x="164" y="64" fill="currentColor" fill-opacity="0.85" font-size="7" font-family="monospace">DISK: 2G -&gt; 20G</text>
              </svg>

              <!-- Schematic 09: Cross-Node Fault Recovery & Auto-Heal -->
              <svg v-if="item.id === 'recovery'" viewBox="0 0 220 80" fill="none" class="schematic-svg">
                <!-- Failed Node A -->
                <rect x="12" y="16" width="66" height="48" stroke="currentColor" stroke-width="1" stroke-dasharray="3 2" stroke-opacity="0.5" fill="currentColor" fill-opacity="0.02" />
                <text x="18" y="30" fill="currentColor" fill-opacity="0.65" font-size="7" font-family="monospace" font-weight="bold">NODE_A</text>
                <text x="18" y="42" fill="currentColor" fill-opacity="0.5" font-size="6.5" font-family="monospace">STATE: DOWN</text>
                <text x="18" y="53" fill="currentColor" fill-opacity="0.45" font-size="6.2" font-family="monospace">MARK_DOWN</text>

                <!-- Evacuate Path -->
                <path d="M78 40 H134" stroke="currentColor" stroke-width="1.1" />
                <polygon points="134,37 140,40 134,43" fill="currentColor" />
                <text x="84" y="33" fill="currentColor" fill-opacity="0.75" font-size="6.5" font-family="monospace">EVACUATE</text>
                <text x="83" y="51" fill="currentColor" fill-opacity="0.5" font-size="6" font-family="monospace">NODE_ID_IP</text>

                <!-- Healthy Target Node B -->
                <rect x="142" y="16" width="66" height="48" stroke="currentColor" stroke-width="1" stroke-opacity="0.8" fill="currentColor" fill-opacity="0.06" />
                <text x="148" y="30" fill="currentColor" font-size="7" font-family="monospace" font-weight="bold">NODE_B</text>
                <text x="148" y="42" fill="currentColor" fill-opacity="0.75" font-size="6.5" font-family="monospace">REBUILD: OK</text>
                <text x="148" y="53" fill="currentColor" fill-opacity="0.6" font-size="6.2" font-family="monospace">ROUTE_SYNC</text>
              </svg>

              <!-- Schematic 10: K8s Blue-Green Canary Rollout -->
              <svg v-if="item.id === 'deploy'" viewBox="0 0 220 80" fill="none" class="schematic-svg">
                <!-- Helm Control Plane -->
                <rect x="64" y="8" width="92" height="20" stroke="currentColor" stroke-width="1" stroke-opacity="0.8" fill="currentColor" fill-opacity="0.07" />
                <text x="72" y="21" fill="currentColor" font-size="6.8" font-family="monospace" font-weight="bold">HELM_NODEROLLOUT</text>

                <!-- Rollout Edges -->
                <line x1="92" y1="28" x2="50" y2="44" stroke="currentColor" stroke-width="0.9" stroke-opacity="0.7" />
                <line x1="128" y1="28" x2="170" y2="44" stroke="currentColor" stroke-width="0.9" stroke-dasharray="2 2" stroke-opacity="0.5" />

                <!-- Batch 1 Green (Canary) -->
                <rect x="12" y="44" width="84" height="28" stroke="currentColor" stroke-width="1" stroke-opacity="0.8" fill="currentColor" fill-opacity="0.06" />
                <text x="18" y="56" fill="currentColor" font-size="6.6" font-family="monospace" font-weight="bold">GREEN [v0.9.0]</text>
                <text x="18" y="66" fill="currentColor" fill-opacity="0.65" font-size="6" font-family="monospace">PAUSE_RESUME_OK</text>

                <!-- Batch 2 Blue (Hold) -->
                <rect x="124" y="44" width="84" height="28" stroke="currentColor" stroke-width="1" stroke-opacity="0.5" fill="currentColor" fill-opacity="0.03" />
                <text x="130" y="56" fill="currentColor" fill-opacity="0.8" font-size="6.6" font-family="monospace" font-weight="bold">BLUE [HOLD]</text>
                <text x="130" y="66" fill="currentColor" fill-opacity="0.5" font-size="6" font-family="monospace">ZERO_DISRUPT</text>
              </svg>

              <!-- Schematic 11: Decoupled Volume Mount Driver -->
              <svg v-if="item.id === 'volume'" viewBox="0 0 220 80" fill="none" class="schematic-svg">
                <!-- Sandbox VM Node -->
                <rect x="15" y="15" width="70" height="50" stroke="currentColor" stroke-width="1" stroke-opacity="0.5" fill="currentColor" fill-opacity="0.03" />
                <text x="22" y="32" fill="currentColor" fill-opacity="0.85" font-size="7.5" font-family="monospace">VM_CONTAINER</text>
                <text x="22" y="44" fill="currentColor" fill-opacity="0.45" font-size="6.5" font-family="monospace">MOUNT: /mnt/vol0</text>
                <text x="22" y="54" fill="currentColor" fill-opacity="0.45" font-size="6.5" font-family="monospace">HOTPLUG: LIVE</text>

                <!-- Detachable Storage Channel Interlock -->
                <line x1="85" y1="40" x2="130" y2="40" stroke="currentColor" stroke-width="1" stroke-opacity="0.7" />
                <rect x="102" y="36" width="12" height="8" stroke="currentColor" stroke-width="0.8" fill="currentColor" fill-opacity="0.1" />

                <!-- Pluggable Volume Entity -->
                <rect x="130" y="15" width="75" height="50" stroke="currentColor" stroke-width="1" stroke-opacity="0.75" fill="currentColor" fill-opacity="0.06" />
                <text x="138" y="30" fill="currentColor" font-size="7.5" font-family="monospace" font-weight="bold">PERSIST_VOL</text>
                <text x="138" y="42" fill="currentColor" fill-opacity="0.5" font-size="6.5" font-family="monospace">S3/JFS/NFS/COS</text>
                <text x="138" y="52" fill="currentColor" fill-opacity="0.5" font-size="6.5" font-family="monospace">S3_DIRECT: YES</text>
              </svg>

              <!-- Schematic 12: Native AArch64 Die & Pinout -->
              <svg v-if="item.id === 'arm'" viewBox="0 0 220 80" fill="none" class="schematic-svg">
                <!-- External Die Outline with Pins -->
                <g transform="translate(65, 10)">
                  <!-- Central Die Frame -->
                  <rect x="15" y="12" width="60" height="36" stroke="currentColor" stroke-width="1" stroke-opacity="0.8" fill="currentColor" fill-opacity="0.08" />
                  <text x="22" y="28" fill="currentColor" font-size="8" font-family="monospace" font-weight="bold">ARM64</text>
                  <text x="22" y="38" fill="currentColor" fill-opacity="0.55" font-size="6.5" font-family="monospace">AArch64-v8/v9</text>

                  <!-- Top Pins -->
                  <line x1="25" y1="6" x2="25" y2="12" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" />
                  <line x1="38" y1="6" x2="38" y2="12" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" />
                  <line x1="51" y1="6" x2="51" y2="12" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" />
                  <line x1="64" y1="6" x2="64" y2="12" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" />

                  <!-- Bottom Pins -->
                  <line x1="25" y1="48" x2="25" y2="54" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" />
                  <line x1="38" y1="48" x2="38" y2="54" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" />
                  <line x1="51" y1="48" x2="51" y2="54" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" />
                  <line x1="64" y1="48" x2="64" y2="54" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" />

                  <!-- Left Pins -->
                  <line x1="9" y1="21" x2="15" y2="21" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" />
                  <line x1="9" y1="31" x2="15" y2="31" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" />
                  <line x1="9" y1="39" x2="15" y2="39" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" />

                  <!-- Right Pins -->
                  <line x1="75" y1="21" x2="81" y2="21" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" />
                  <line x1="75" y1="31" x2="81" y2="31" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" />
                  <line x1="75" y1="39" x2="81" y2="39" stroke="currentColor" stroke-width="1" stroke-opacity="0.6" />
                </g>
                <text x="160" y="32" fill="currentColor" fill-opacity="0.5" font-size="6.5" font-family="monospace">SYS_BUS</text>
                <text x="160" y="42" fill="currentColor" fill-opacity="0.8" font-size="6.5" font-family="monospace">NATIVE_PIPELINE</text>
              </svg>
            </div>

            <!-- Content Details -->
            <div class="cell-body">
              <h3 class="cell-title">{{ item.title }}</h3>
              <p class="cell-summary">{{ item.summary }}</p>
            </div>

            <!-- Bottom Document Direct Link -->
            <div class="cell-action">
              <span class="action-text">{{ item.action }}</span>
              <span class="action-arrow" aria-hidden="true">&rarr;</span>
            </div>
          </a>
        </div>
      </div>

    </div>
  </section>
</template>
