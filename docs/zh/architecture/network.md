# CubeVS 网络模型

Cube-Sandbox 为每个沙箱提供独立的虚拟网络，使其拥有私有的外部连接能力，同时完全在内核态执行每沙箱的安全策略。实现这一切的子系统称为 **CubeVS** —— 一个专为沙箱场景设计的网络虚拟化层，由三个 eBPF 程序、一组共享的 BPF Map 和一个 Go 控制面库组成。

本文档介绍 CubeVS 的整体架构、流量路径、NAT 模型、策略引擎以及设备生命周期管理。

---

## 1. 架构概览

### 1.1 设计目标

传统的容器网络方案（Linux Bridge、OVS、基于 iptables 的 NAT）在每个报文上都会引入额外开销，并且开销会随主机上租户数量的增长而加剧。CubeVS 用三个精简的 eBPF 程序取代了这一整套网络栈，它们被挂载在内核数据路径的关键位置上，协同工作：

- **无共享网桥与软件交换机** —— 每个沙箱通过专属 TAP 设备直接接入内核数据路径，避免了基于网桥的方案所引入的广播域与每跳开销。
- **内核态策略执行** —— 网络策略在 eBPF 中完成评估，报文无需到达用户态，CPU 开销极低。
- **可扩展的 NAT** —— SNAT 端口分配使用带自旋锁保护的资源池和防碰撞插入机制，避免了大规模部署中 iptables 规则膨胀的问题。

### 1.2 三个 BPF 程序

CubeVS 在报文可能经过的三个网络边界上各挂载一个 BPF 程序：

| 程序 | 源文件 | 挂载点 | 方向 | 职责 |
|------|--------|--------|------|------|
| `from_cube` | `mvmtap.bpf.c` | 各 TAP 设备的 TC ingress | 沙箱 --> 宿主机 | 策略检查、DNS 拦截、SNAT、会话创建、ARP 代理 |
| `from_world` | `nodenic.bpf.c` | 宿主机主网卡的 TC ingress（启用时同时挂在 `cube-router` TC egress） | 外部 --> 宿主机 | 反向 NAT、端口映射入站 DNAT、入站活跃度统计（`mvm_meta.last_active_ns`）、已跟踪 DNS 响应拦截与上传 |
| `from_envoy` | `localgw.bpf.c` | cube-dev 的 TC egress | 宿主机 --> 沙箱 | 处理宿主机侧发往沙箱的流量：CubeEgress 代理回包、同机 CubeProxy 直连流量（`SandboxIP:containerPort`）与宿主机就绪/存活探测；统计映射端口入站活跃度（跳过带 `SO_MARK` 的 Cubelet 内部探测） |

### 1.3 Go 控制面

`cubevs/` Go 包封装了 BPF 的生命周期管理：

- **`Init()`** 加载并固定三个 BPF 目标文件，向 BPF 字节码注入宿主机相关的常量（IP、MAC、接口索引），并挂载共享 TC 过滤器。
- **`AddTAPDevice()` / `DelTAPDevice()`** 注册和注销沙箱 TAP 设备，包括其元数据以及网络策略（CIDR 与域名规则）。
- **`AttachFilter()`** 在 TAP 设备上创建 clsact qdisc，并挂载 `from_cube` TC 过滤器。
- **`SetSNATIPs()`** 填充 SNAT IP 池。
- **端口映射 API**（`AddPortMapping`、`DelPortMapping` 等）在运行时更新端口映射表。
- **回收器** 以后台 goroutine 方式运行：一个清理过期的 NAT 会话，另一个清理过期的 DNS 学习策略条目。

### 1.4 BPF Map

三个程序通过固定在 `/sys/fs/bpf/` 下的 BPF Map 共享状态。这些固定 Map 按功能划分为九组：

| 分组 | Map | 用途 |
|------|-----|------|
| 设备注册表 | `mvmip_to_ifindex`、`ifindex_to_mvmmeta` | 沙箱的 IP-到-设备、设备-到-元数据查找 |
| NAT 会话 | `egress_sessions`、`ingress_sessions` | 双向五元组会话跟踪（见 §3） |
| SNAT 池 | `snat_iplist` | SNAT IP 及每个 IP 的源端口水位线 |
| 直连邻居缓存 | `direct_neigh` | 直连出网模式下的同网段邻居 MAC 缓存与用户态扫描器触发状态 |
| 端口映射 | `remote_port_mapping`、`local_port_mapping` | 沙箱对外暴露服务的静态 NAT 规则（见 §7） |
| 全局策略 | `global_egress` | 节点级共享的 pinned LPM Trie，含 `DENY` 和 `SKIP`，先于沙箱规则检查（见 §5） |
| L3/L4 策略 | `allow_out_v3`、`deny_out` | 每沙箱的 IP/CIDR、端口级及 L7 允许/拒绝列表（见 §5） |
| L7 / 域名策略与 DNS 学习 | `dns_allow_v2`、`dns_query_track`、`dns_learn_ipchk`、`dns_track_rl`、`dns_events`、`dns_tail_calls` | 每沙箱域名规则、待响应 DNS 查询、节点级解析器 IP 校验开关、每沙箱 DNS 跟踪限速、上传至 Cubelet 的 DNS 响应事件队列及 DNS 解析尾调用跳转表（见 §6） |
| 沙箱流量指标 | `sandbox_metrics` | 按沙箱 IP 统计的入/出方向收发包数、字节数、丢包数及 SNAT 端口分配失败计数 |

此外，DNS 尾调用流水线还在内核内部使用三张未固定的每 CPU 暂存 Map（`dns_query_scratch`、`dns_query_state`、`dns_response_state`）。

`allow_out_v3` 中的条目可携带可选的过期时间，使 DNS 学习出来的规则与静态规则共存于同一个 Map。

所有 Map 通过文件系统固定，使得在不同时间加载的程序（例如 `Init()` 之后才加载的每 TAP 过滤器）能够共享状态。

---

## 2. 流量路径

### 2.1 出站：沙箱到外部网络

当沙箱进程发起到外部的连接时，报文经过以下路径：

```mermaid
graph LR
    A["沙箱<br/>169.254.68.6:src_port"] -->|原始报文| B["TAP 设备"]
    B -->|TC ingress| C["from_cube<br/>(mvmtap.bpf.c)"]
    C -->|SNAT + 策略 + 会话| D["宿主机网卡"]
    D --> E["外部网络"]
```

**详细步骤：**

1. 沙箱发送报文，源 IP 为 `169.254.68.6`（固定内部地址），源端口由其 TCP/UDP 栈选择。
2. 报文进入 TAP 设备，命中 `from_cube` TC ingress 过滤器。
3. `from_cube` 检查目标。若为沙箱网关（`169.254.68.5`），过滤器将报文重定向到 `cube-dev`，交给宿主机协议栈处理。
4. 对于其他目标，`from_cube` 依次执行：
   - 对已开启 DNS 学习的沙箱发出的 UDP/53，先**拦截 DNS 查询**（见 §6），再在创建 NAT 会话时评估沙箱策略。
   - 对其余流量，**评估网络策略**（见 §5）。被策略标记为需要经 L7 透明代理（CubeEgress）检查的流量会被重定向到 `cube-dev`，不再走直接 NAT 路径；宿主机侧代理再从那里接手。CubeEgress 要求计算节点 Linux 内核版本不低于 **5.4.259**。详见[出网安全代理 · 宿主机内核](../guide/security-proxy.md#宿主机内核)。
   - **创建或更新 NAT 会话**，写入 `egress_sessions` 与 `ingress_sessions`。
   - **执行 SNAT**：将沙箱源 IP 和端口替换为 SNAT 池中的 IP 及动态分配的端口，同时更新 L3 和 L4 校验和。
   - **重定向**改写后的报文到宿主机网卡。

### 2.2 入站：外部网络到沙箱

回复报文与端口映射的入站连接到达宿主机网卡，被路由回正确的沙箱：

```mermaid
graph LR
    A["外部网络"] -->|回复报文| B["宿主机网卡"]
    B -->|TC ingress| C["from_world<br/>(nodenic.bpf.c)"]
    C -->|会话查找 + 反向 NAT| D["TAP 设备"]
    D --> E["沙箱<br/>169.254.68.6:dst_port"]
```

`from_world` 处理三类关键路径：

- **端口映射入站 DNAT** —— 当报文来自宿主机主网卡时，对 TCP 流量先按目标端口查找 `remote_port_mapping`。若匹配成功，说明这是沙箱对外暴露服务的入站连接：客户端 SYN 会在 `egress_sessions` 中创建 `PORT_MAPPING_PACKET` 会话（后续报文更新连接跟踪状态；无活跃会话的非 SYN 报文会被重置或丢弃），过滤器将目标 DNAT 到沙箱的监听端口并重定向至 TAP，同时按 1 秒节流更新 `mvm_meta.last_active_ns` 入站活跃时间戳。
- **基于会话的反向 NAT** —— 未命中端口映射的报文（以及来自 `cube-router` 的回包）会在 `ingress_sessions` 与 `egress_sessions` 中查找五元组。若匹配成功，过滤器更新连接状态、重建沙箱侧原始五元组、执行反向 DNAT，并将报文重定向到对应 TAP 设备。
- **已跟踪 DNS 响应拦截** —— 对源端口为 `53` 的 UDP 反向 NAT 响应，`from_world` 通过 `dns_tail_calls` 尾调用进入 DNS 响应流水线，核对 `dns_query_track`。对于可学习的正向 A 记录应答，数据面在完成反向 NAT 后将帧经 `dns_events` 上传给 Cubelet 并返回 `TC_ACT_SHOT` 暂扣内核转发，由 Cubelet 写入 `allow_out_v3` 后再注入沙箱 TAP（见 §6）。

### 2.3 宿主机到沙箱流量

宿主机侧有三类流量通过 `cube-dev` 进入沙箱，均由 `from_envoy` 处理：

```mermaid
graph LR
    A["CubeEgress 代理<br/>同机 CubeProxy 直连<br/>宿主机就绪/存活探测"] -->|报文| B["cube-dev"]
    B -->|TC egress| C["from_envoy<br/>(localgw.bpf.c)"]
    C -->|DNAT 到沙箱 IP<br/>重定向| D["TAP 设备"]
    D --> E["沙箱"]
```

这三类场景中 `from_envoy` 都会将目标改写为沙箱内部 IP（`169.254.68.6`），然后将报文重定向到沙箱的 TAP。差别在于会话与源地址的处理方式：

- **CubeEgress 代理回包。** 当沙箱的出站 HTTP/HTTPS 被重定向到宿主机上的 L7 透明代理（CubeEgress）时，CubeEgress 会代表沙箱与真实远端建立连接、接收响应，然后通过 `cube-dev` 把响应送回沙箱，源 IP 保留为真实的远端地址（借助 `IP_TRANSPARENT`）。`from_envoy` 更新对应 L7（及本机直连）会话的 TCP 状态（对回滚前的陈旧会话发送 RST），并**保留该源 IP**，因此沙箱看到的响应就像是从远端对端直接回来的一样。
- **同机 CubeProxy / 同机直连流量（`SandboxIP:containerPort`）。** 同机 CubeProxy 或同机宿主机调用方直接访问 `SandboxIP:containerPort` 时，流量经 `cube-dev` 出站进入 `from_envoy`。`from_envoy` 将目的地址 DNAT 为 `169.254.68.6`（若源地址为 `cube-dev` 自身地址则改写为沙箱网关 `169.254.68.5`，否则保留原源地址）并重定向至目标 TAP。
- **宿主机发起的就绪/存活探测。** 宿主机自身会向沙箱内的服务发送就绪与存活探测。这类报文来自宿主机协议栈，通过 `cube-dev` 出站，源 IP 是 `cube-dev` 自身的地址。`from_envoy` **将源地址改写为沙箱网关**（`169.254.68.5`），因此沙箱看到的探测就像是从其默认网关发来的一样。

此外，对发往已映射沙箱监听端口（命中 `local_port_mapping` 且非 L7/本机回包）的入站流量，`from_envoy` 会更新 `mvm_meta.last_active_ns`（1 秒节流）以记录沙箱入站活跃度；同时会跳过带有 Cubelet 内部探测 `SO_MARK`（默认 `0xCE030000`，掩码 `0xFFFF0000`）的探测报文，避免内部探活刷新沙箱空闲计时。

---

## 3. 会话跟踪

CubeVS 维护有状态的连接跟踪，以确保回复报文能被正确反向 NAT，同时清理陈旧连接。

### 3.1 双 Map 设计

两个 Map 协同工作：

- **`egress_sessions`** 是主会话表。Key 为沙箱侧的原始五元组。Value 保存完整的 NAT 状态：SNAT IP 和端口、TAP ifindex、时间戳、TCP 状态以及主动关闭标志。
- **`ingress_sessions`** 是反向查找表。Key 为外部侧的五元组。Value 存储足以重建 `egress_sessions` Key 并完成反向 NAT 的信息。L7 条目还带有 `l3_fallback`，供 CubeEgress 在拦截到的请求本身不是 L7 目标时读取。回落只执行这次 L3 放行或拒绝。CubeVS 仍把这张表 pin 在 `/sys/fs/bpf/ingress_sessions`，并把同一张表再 pin 到 `/sys/fs/bpf/cube-egress/ingress_sessions`。CubeEgress 只挂 `/sys/fs/bpf/cube-egress` 这个子目录。

这种双 Map 方案避免了在两个方向上重复存储完整的会话状态，同时仍能从连接的任意一端实现 O(1) 查找。

### 3.2 协议跟踪

CubeVS 参照 Linux 内核 `nf_conntrack` 实现 TCP 状态跟踪，识别标准状态（`SYN_SENT`、`ESTABLISHED`、`FIN_WAIT`、`TIME_WAIT` 等），使会话超时随协议状态调整 —— `ESTABLISHED` 会话可安全存活数小时，而半打开与关闭中的会话会在数秒到数分钟内被回收。UDP 和 ICMP 使用更简单的两状态模型（`UNREPLIED` / `REPLIED`），首次回复到达后超时会延长。

### 3.3 会话回收器

一个 Go 后台 goroutine 每 5 秒执行一次，遍历 `egress_sessions`。对每个会话，将 `当前时间 - access_time` 与其状态对应的超时值比较：

| 协议 | 状态 | 超时 |
|------|------|------|
| TCP | SYN_SENT / SYN_RECV | 1 分钟 |
| TCP | ESTABLISHED | 3 小时 |
| TCP | FIN_WAIT | 2 分钟 |
| TCP | CLOSE_WAIT | 1 分钟 |
| TCP | LAST_ACK | 30 秒 |
| TCP | TIME_WAIT | 2 分钟（若关闭由沙箱主动发起，则 10 秒） |
| TCP | CLOSE | 10 秒 |
| UDP | UNREPLIED / REPLIED | 30 秒 / 180 秒 |
| ICMP | 任意 | 30 秒 |

会话过期时，回收器同时删除 `egress_sessions` 与 `ingress_sessions` 中的条目（端口映射会话仅在 `egress_sessions` 中建表，没有 `ingress_sessions` 条目，回收器按相同 TCP 超时将其从 `egress_sessions` 删除）。若会话不在正常终止状态（例如 `ESTABLISHED` 未经 FIN 即超时），会记录告警。回收器还会监控会话数量，当占用率超过 Map 容量的 80% 时发出告警。

---

## 4. SNAT 与 DNAT

### 4.1 SNAT：出站地址转换

沙箱的每个出站报文在离开宿主机前，必须将源地址改写为可路由地址。CubeVS 在 `from_cube` 中使用最多四个 SNAT IP 的地址池完成此操作。

**IP 选择** 按沙箱确定性分配：`index = jhash(sandbox_ip) % 4`。这确保同一沙箱的所有连接使用相同的 SNAT IP，简化了外部防火墙规则和日志记录。

**端口分配** 为每个 SNAT IP 槽位维护独立游标，即使多个槽位共享同一地址。游标初始值为 30000，每次分配的首次探测使用游标指向的端口。若反向流的键已存在于 `ingress_sessions` 中，后续每次重试都从 30000 到 65535（含两端）随机选取一个端口。每次探测都会在 BPF 自旋锁内将游标移至候选端口的下一位，遇到 65535 则回到 30000。若总共 10 次探测均失败，则丢弃该报文。

分配成功后，`from_cube` 原地更新 IP 和传输层头部，再将报文重定向到宿主机网卡。

### 4.2 DNAT：入站地址转换

DNAT 发生在三种场景中：

1. **宿主机到沙箱流量**（cube-dev 上的 `from_envoy`）—— 目标 IP 被改写为沙箱内部 IP（`169.254.68.6`）。源地址要么保留（CubeEgress 代理回包及非网关源地址的直连流量），要么改写为沙箱网关（来源为 `cube-dev` IP 的探测或直连流量）；详见 §2.3。
2. **会话回复流量**（宿主机网卡上的 `from_world`）—— 目标 IP 和端口从节点的 SNAT 地址改写回沙箱的原始源地址和端口，由 `ingress_sessions` 中的反向查找提供转换。
3. **端口映射流量**（宿主机主网卡上的 `from_world`）—— 对通过端口映射暴露的服务，`from_world` 查找 `remote_port_mapping` 并在 `egress_sessions` 中创建或更新 `PORT_MAPPING_PACKET` 会话（不写 `ingress_sessions`；仅客户端 SYN 可新建会话，无会话的非 SYN 报文会被重置/丢弃），随后将目标改写为 `169.254.68.6:sandbox_listen_port`、更新入站活跃时间并重定向至 TAP。`from_cube` 在回包路径上校验该 `egress_sessions` 条目，会话回收器按 §3.3 的 TCP 连接跟踪超时清理过期会话。

---

## 5. 网络策略（基于 CIDR）

CubeVS 完全在内核态执行每沙箱的出站网络策略，使用 LPM（最长前缀匹配）Trie 实现基于 CIDR 的规则。

### 5.1 架构

每个沙箱可以为其 TAP 设备关联两个 LPM Trie：

- **`allow_out_v3`** —— 以 `(目的 IP, 目的端口, 协议)` 为键、按最长前缀匹配的允许列表。一行要么是 IP/CIDR（`/32` 或更短，任意端口和协议），要么是带 `L7_REQUIRED` 的 `(ip, port, TCP)/58` L7 行，要么是限定端口的 `allow_out` 条目，例如 `203.0.113.10:993:tcp` 写成的 `(ip, port, proto)/56` 行。上一版本把 L7 行写成 `/56`，更旧的版本写成 `(ip, port)/48`；数据面在沙箱策略下一次收敛前仍处理这些行。若目标匹配，报文将被放行，不再检查拒绝列表。条目可携带过期时间，DNS 学习出来的规则（§6）正是通过这种方式与静态规则共存于同一个 Map。
- **`deny_out`** —— 目标 CIDR 的拒绝列表。若目标匹配（且未在允许列表中），报文将被丢弃。

两者均实现为以 TAP ifindex 为 Key 的 Hash-of-Maps，因此一个沙箱的策略更新不会触及其他沙箱的 Map。

### 5.2 评估顺序

处理内部网关流量和映射端口回包后，CubeVS 对每个出站报文依次检查：

1. `global_egress`：最长前缀匹配，键完全相同时 `DENY` 优先。`DENY` 在沙箱策略之前拦截，`SKIP` 或未命中则继续判断沙箱策略（包括 L7）。
2. 沙箱 `allow_out_v3`：按匹配条目标记放行或重定向至 CubeEgress。
3. 沙箱 `deny_out`：命中则拒绝，否则默认放行。

`global_egress` 变更对存量连接的下一个出站包生效。若改为拒绝或在直接 NAT 和 L7 之间切换，旧会话即作废。私网段并非无条件拒绝，详见[平台全局出网策略](../guide/network-policy.md#平台全局出网策略)。

### 5.3 策略配置

注册或更新 TAP 设备策略时，调用方提供 `MVMOptions` 结构体，其中包含：

- `AllowInternetAccess` —— 若为 `false`，在 `deny_out` 中安装 `0.0.0.0/0` 全面拒绝规则。
- `AllowOut` —— IPv4/CIDR、域名（见 §6）及限定端口/协议的条目（例如 `host:993:tcp`、`host:icmp`）。
- `L7AllowOut` —— `L7Target` 列表，描述每个 L7 目标主机（单个 IPv4 或域名）及可选的 `(port, scheme)` 组合；单主机 IP 写入 `allow_out_v3` 的 `(ip, port, TCP)/58` L7 行，域名写入 `dns_allow_v2` 并带 `L7_REQUIRED` 标记。
- `DNSCatchAll` —— 可选的 `*` 全域名通配 L7 规则及其显式或默认 `(port, scheme)` 集合。
- `DenyOut` —— IPv4/CIDR 拒绝列表。

Cubelet 在恢复前同步已固定的 `global_egress`，仅在同步成功且所有过滤器均挂载成功后才移除旧 `global_deny_out` 的 pin。启用 `common.global_egress_policy.deny_enabled: true`（新节点部署默认值）时，全局 `deny_out` 网段生成 `DENY`，全局白名单 `common.operator_allow_out` 的网段、单 IP 的 TCP/UDP 端口或 ICMP 目标生成 `SKIP`。`common.default_dns_servers` 显式配置的 IPv4 地址生成 TCP/UDP 53 的 `SKIP`。完整的 56 位键优先于 IPv4 `/32`。关闭时该表为空。新节点默认开启全局黑名单后，沙箱要访问黑名单网段内的服务，就把对应网段、单 IP（写成 `IP/32`）或 `IP+协议+端口` 写入全局白名单。计算节点或管控服务使用公网 IP 时，把这些地址写成 `IP/32` 或网段加入黑名单。

Cubelet 用同一份热加载快照同步三项配置。Map 写入不是原子操作，也不会批量改写已安装的沙箱策略。无论全局开关如何，安装或更新策略时都会将全局白名单合入 `allow_out_v3`，保留 L7 优先级。沙箱仅在有域名规则时自动放行 DNS，更新时沿用已保存的解析器。调用方指定的 DNS 和 `allow_out` 均不产生全局例外。

策略可在运行时通过更新内层 LPM Trie 并递增 `mvm_meta.policy_version` 生效，无需卸载或重新加载 BPF 程序。

---

## 6. 网络策略（基于域名）

当服务的 IP 是动态的（CDN、云 API），单纯的 CIDR 规则就不够用了。为此 CubeVS 还支持 **基于域名** 的允许规则，规则条目从沙箱自身的 DNS 流量中学习得来。

### 6.1 工作方式

域名规则按沙箱存放在 `dns_allow_v2` 中，这是一个以反转小写域名为 Key 的 LPM Trie。支持两种形式：

- 精确匹配，例如 `qq.com` —— 只匹配 `qq.com` 本身。
- 通配前缀，例如 `*.qq.com` —— 匹配 `a.qq.com` 等子域名，但不匹配顶级域名本身。

沙箱发出 DNS 查询时，`from_cube` 先检查沙箱 DNS 学习标志、UDP payload 是否足够容纳 DNS 头部（`dns_payload_offset`）和 `global_egress`。当 `dns_learn_ipchk` 要求校验服务器 IP 时，仅当 `allow_out_v3` 存在静态 `(解析器 IP, 53, UDP)` `/56` 行（`key_prefixlen == 56` 且 `expires_at_ns == 0`）时才进入学习流水线。`/56` 查找可能回退命中更宽的 `/48` 或 `/32` 行，这些命中不能授权学习。若跳过学习，查询走普通 UDP NAT，DNS 应答仍回到客户机；在 deny-all 下，随后连接该 IP 会失败。允许学习时，`dns_handle_query` 再提取查询名并到 `dns_allow_v2` 中查找。若域名被允许，就将该次查询的 id 与源端口记入 `dns_query_track`。响应回来时，`from_world` 在 `dns_query_track` 中匹配。可以学习的正向 A 应答不会转发给沙箱：内核把帧交给 Cubelet，由它把每个解析出的 IP 写入该沙箱的 `allow_out_v3`（过期时间取自 DNS TTL），再把帧注入 TAP。DNS 回收器按与 NAT 会话回收器一致的方式清理过期条目。

Cubelet 在这条投递路径上。它停机期间，命中域名规则的 DNS 会被阻断。没有命中规则的名字，以及否定应答和截断应答，仍由数据面转发。已经学到的地址留在内核 map 里，直到 TTL 到期。

因为 DNS 学习出来的规则落在与静态 CIDR 相同的 `allow_out_v3` 里，§5 中的快路径无需为它们做任何特殊处理。

### 6.2 未启用时零开销

DNS 拦截是逐沙箱按需启用的。`from_cube` 与 `from_world` 都用沙箱元数据里的一个标志（`dns_policy_flags`）作为总闸门 —— 只有当调用方为该沙箱配置了域名规则时，这个标志才会被置位。若未配置，DNS 报文走普通 UDP NAT 路径，不做任何额外解析，不写 `dns_query_track`，也不查询 `dns_allow_v2`。只使用 CIDR 策略的沙箱不会为域名策略的机制付出任何代价。

---

## 7. 端口映射

沙箱无法从宿主机外部直接访问。当沙箱需要暴露服务时，CubeVS 提供端口映射 —— 一条静态 NAT 规则，将到达宿主机特定端口的流量转发到沙箱的特定端口。

### 7.1 双向映射

两个 BPF Map 支撑端口映射：

- **`remote_port_mapping`** 将宿主端口映射到（TAP ifindex，沙箱监听端口）。`from_world` 用它将入站连接路由到正确的沙箱。
- **`local_port_mapping`** 将（TAP ifindex，沙箱监听端口）映射回宿主端口。`from_cube` 在存在对应活跃入站端口映射会话时，将沙箱发出的回包 SNAT 到节点 IP 与映射端口；无会话的非 SYN 报文会被丢弃。

### 7.2 入站流程

1. 外部客户端发送报文到 `node_ip:host_port`。
2. `from_world` 查找 `remote_port_mapping[host_port]`，并通过 `ifindex_to_mvmmeta` 读取沙箱的 `vm_ip` 与当前回滚代次 `version`。
3. `from_world` 在 `egress_sessions` 中查找或创建 `PORT_MAPPING_PACKET` 会话（不写 `ingress_sessions`；键的 `version` 固定为 `0`，回滚代次记录在 `nat_session.gen` 中）：
   - 仅外部客户端的 `SYN` 包可以新建会话；无活跃会话的非 `SYN` 报文会被重置或丢弃，防止绕过出站策略。
   - 已有会话上的后续报文按 TCP 状态机推进连接跟踪（端口映射方向上，外部客户端为 `IP_CT_DIR_ORIGINAL`，沙箱内服务端为 `IP_CT_DIR_REPLY`）；若会话的 `gen` 与沙箱当前 `mvm_meta.version` 不一致（回滚后陈旧会话），非 `SYN` 报文会收到 RST 并清理旧条目。
4. 过滤器将目标改写为 `169.254.68.6:sandbox_listen_port`，重定向到 TAP 设备并更新 `mvm_meta.last_active_ns`。

沙箱返回响应时，`from_cube` 在命中 `local_port_mapping` 后会校验 `egress_sessions` 中是否存在对应的活跃 `PORT_MAPPING_PACKET` 会话并更新 TCP 连接状态；会话不存在或已过期回收时，非 `SYN` 回包会被直接丢弃。端口映射会话由 §3.3 的会话回收器按标准 TCP 连接跟踪超时清理（例如 `ESTABLISHED` 空闲超时为 3 小时），因此长连接空闲服务应配置小于 3 小时的 TCP keepalive。

### 7.3 管理

Go API 提供了 `AddPortMapping()`、`DelPortMapping()`、`ListPortMapping()` 和 `GetPortMapping()`，用于在运行时管理映射关系。

### 7.4 计算节点端口分配

为避免不同子系统之间的端口冲突，计算节点上的可用端口被划分为三段：

| 端口范围 | 用途 |
|----------|------|
| `10000`--`19999` | 宿主机临时端口（`ip_local_port_range`） |
| `20000`--`29999` | CubeProxy 访问沙箱所用的端口范围 |
| `30000`--`65535` | 沙箱出站报文经 SNAT 使用的源端口 |

Cubelet 内嵌网络运行时为沙箱 port mapping 分配宿主端口时，**仅使用** `20000`--`29999`。产品创建路径通过 `exposedPorts` 声明容器端口，并始终请求自动分配宿主端口（`HostPort=0`），用户无法指定具体 host port。运行时再从该管理段中分配空闲端口，并在创建响应中返回映射结果。

### 7.5 同机互访（hairpin）

端口映射的 DNAT 只挂在宿主机主网卡的 ingress 上（`from_world` 仅当报文来自主网卡时才查 `remote_port_mapping`），因此它天然只覆盖宿主机外部的客户端。同机沙箱之间的访问有两条路径：

- **推荐：直连**。同机调用方使用 `对端沙箱IP:容器端口`，经 cube-dev egress 的 `from_envoy` 直达。CubeProxy 与 CubeMaster 的端口映射端点接口都对同机调用方做了这种特判。
- **hairpin：同机访问 `nodeIP:hostPort`**。适用于不便区分同机/跨机的客户端。数据面在 `from_cube` 中识别目的为 `nodenic_ip` 且 `remote_port_mapping[dport]` 命中的 TCP 报文，先按普通出口流程做 SNAT（源改写为 `snat_ip:临时端口`）。平台全局出网检查先于 `classify_egress_flow`，判定为 `DENY` 时会直接重置连接。通过检查的报文再环回进主网卡 ingress（`BPF_F_INGRESS`）交给 `from_world` 完成 DNAT。回包在 `from_cube` 的 `local_port_mapping` 快路径中按"对端地址是否为本机 SNAT 地址（`nodenic_ip` 或 `snat_iplist` 中的地址）"分流：本机回包环回主网卡 ingress 走 `tcp_nat_session` 反向 NAT，外部回包照旧出物理网卡。整条路径不依赖交换机 hairpin。

使用 hairpin 的注意点：

- **出网策略照常生效**。新节点部署默认拒绝节点私网网段。需要 hairpin 时，可通过全局白名单 `operator_allow_out` 为 `<nodeIP>:<hostPort>:tcp` 配置例外，交给沙箱策略判断，无需排除整个节点。仅靠沙箱 `allow_out` 无法覆盖全局 `DENY`。
- **不支持对母机 IP 配置 L7 域名规则**：hairpin 报文若被判定为 L7 代理流量会被直接 RST（L7 代理解析的是外部服务，从宿主协议栈无法触达 hostPort）。
- SNAT 临时端口段（`30000` 起）与 hostPort 段（`20000`--`29999`）不重叠，回包在主网卡 ingress 上不会误命中 `remote_port_mapping`。
- 每条 hairpin 连接会建立一对常规 SNAT 会话（egress + ingress），由现有会话回收器按超时清理；沙箱回滚的 generation 语义与普通出口连接一致。

面向使用者的访问方式选择与操作步骤见[沙箱间互访指南](../guide/sandbox-to-sandbox.md)。

---

## 8. TAP 设备生命周期

每个沙箱获得一个专用的 TAP 设备，作为其在宿主侧的唯一网络接口。CubeVS 管理这些设备的完整生命周期。

**注册。** 沙箱运行时创建新沙箱时调用 `AddTAPDevice(ifindex, ip, id, version, options)`，将沙箱元数据写入 `ifindex_to_mvmmeta` 与 `mvmip_to_ifindex`，并根据 `options` 初始化每沙箱的策略 Map（CIDR 与域名规则）。全局规则独立维护。

**过滤器挂载。** TAP 设备在操作系统层面创建后，`AttachFilter(ifindex)` 在其上创建 clsact qdisc 并挂载 `from_cube` TC 过滤器。从此刻起，沙箱发送的每个报文都会被拦截。

**清理。** `DelTAPDevice(ifindex, ip)` 移除每沙箱的策略 Map 与设备注册表条目。引用此 TAP 设备的活跃会话保留在原处 —— 会话回收器会在超时后清理它们，从而避免在销毁时进行代价高昂的全 Map 扫描。

---

## 9. 初始化

`cubevs.Init()` 在 Cubelet 内嵌网络运行时启动时调用一次（网络插件 / `NetworkController` 初始化阶段）。在加载之前，先将宿主机相关的常量（沙箱 IP 与网关 IP，cube-dev 接口索引/IP/MAC，宿主机网卡接口索引/IP/MAC，下一跳网关 MAC）注入到 BPF 字节码中，然后将三个 BPF 程序及其 Map 加载并固定到 `/sys/fs/bpf/` 下。`ingress_sessions` 固定之后，Init 还会把同一张表再导出到 `/sys/fs/bpf/cube-egress`，供 CubeEgress 使用。这次导出失败会使 Init 失败，错误会标明这是 CubeEgress 导出 pin。随后挂载共享 TC 过滤器：`from_envoy` 挂到 cube-dev 的 egress，`from_world` 挂到宿主机网卡的 ingress。每 TAP 的 `from_cube` 过滤器在稍后随沙箱的创建逐个挂载（见 §8）。

---

## 10. ARP 代理

沙箱被分配链路本地 IP（`169.254.68.6`），默认网关为 `169.254.68.5`。由于这些地址仅存在于 TAP 设备的点对点链路内，`169.254.68.5` 处并没有真实的主机来响应 ARP 请求 —— 而且不同于基于网桥的方案，也没有可以泛洪该请求的共享二层网段。

`from_cube` 承担 ARP 应答的角色：当沙箱发出 *"谁是 169.254.68.5？"* 的请求时，过滤器现场构造一份 ARP 回复，将发送方 MAC 填为 cube-dev 网关 MAC，然后沿同一 TAP 送回沙箱。沙箱由此获得默认网关的有效 ARP 条目，可以正常发送 IP 报文，这些报文之后都会走 §2.1 的出站路径。

---

## 11. 总结

CubeVS 通过三层 eBPF 架构实现沙箱网络隔离：

```mermaid
graph TB
    subgraph "宿主机"
        EG["CubeEgress 代理 / 同机 CubeProxy /<br/>宿主机探测"]
        CD["cube-dev<br/>(from_envoy)"]
        NIC["宿主机网卡<br/>(from_world)"]
    end

    subgraph "沙箱 TAP 设备"
        T1["TAP 1<br/>(from_cube)"]
        T2["TAP 2<br/>(from_cube)"]
        T3["TAP N<br/>(from_cube)"]
    end

    subgraph "沙箱"
        S1["沙箱 1"]
        S2["沙箱 2"]
        S3["沙箱 N"]
    end

    EG --> CD
    CD --> T1 & T2 & T3
    T1 --> S1
    T2 --> S2
    T3 --> S3
    S1 --> T1
    S2 --> T2
    S3 --> T3
    T1 & T2 & T3 -->|SNAT| NIC
    NIC -->|反向 NAT| T1 & T2 & T3
    NIC --> EXT["外部网络"]
    EXT --> NIC
```

整个设计建立在两点之上：

- **数据面判定住在内核里。** 策略评估、NAT、会话跟踪与 ARP 应答都在 eBPF 中完成。受控域名的 DNS 是例外：内核跟踪查询并丢弃可学习的应答，由 Cubelet 写入 allow 条目并注入帧。Cubelet 停机期间，这些域名的 DNS 会被阻断。除此之外，Go 控制面只负责生命周期与定期清理。
- **每个沙箱端到端隔离。** 各自的 TAP 设备、各自的策略 Map、各自的会话 —— 同一宿主机上的两个沙箱之间没有共享的网桥或交换机。
