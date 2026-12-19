# CubeVS 网络模型

CubeVS 为每个沙箱提供独立的虚拟网络。三个 eBPF 程序、一组共享 BPF Map 与 Go 控制面共同执行 IP 策略，并将选定的 TCP 连接交给 CubeEgress 做应用层判定。

本文档介绍 CubeVS 的整体架构、流量路径、NAT 模型、策略引擎以及设备生命周期管理。

---

## 1. 架构概览

### 1.1 设计目标

传统的容器网络方案（Linux Bridge、OVS、基于 iptables 的 NAT）在每个报文上都会引入额外开销，并且开销会随主机上租户数量的增长而加剧。CubeVS 用三个精简的 eBPF 程序取代了这一整套网络栈，它们被挂载在内核数据路径的关键位置上，协同工作：

- **无共享网桥与软件交换机** —— 每个沙箱通过专属 TAP 设备直接接入内核数据路径，避免了基于网桥的方案所引入的广播域与每跳开销。
- **内核态策略执行** —— eBPF 执行 IP 策略并选择牵引路径，仅被牵引的连接需要用户态代理处理。
- **可扩展的 NAT** —— SNAT 端口分配使用带自旋锁保护的资源池和防碰撞插入机制，避免了大规模部署中 iptables 规则膨胀的问题。

### 1.2 三个 BPF 程序

CubeVS 在报文可能经过的三个网络边界上各挂载一个 BPF 程序：

| 程序 | 源文件 | 挂载点 | 方向 | 职责 |
|------|--------|--------|------|------|
| `from_cube` | `mvmtap.bpf.c` | 各 TAP 设备的 TC ingress | 沙箱 --> 宿主机 | 策略检查、静态 L7 端口牵引、SNAT、会话创建、ARP 代理 |
| `from_world` | `nodenic.bpf.c` | 宿主机网卡的 TC ingress | 外部 --> 宿主机 | 反向 NAT、端口映射代理 |
| `from_envoy` | `localgw.bpf.c` | cube-dev 的 TC egress | 宿主机 --> 沙箱 | 处理宿主机侧发往沙箱的流量：透明代理（CubeEgress）回包与宿主机就绪/存活探测 |

### 1.3 Go 控制面

`cubevs/` Go 包封装了 BPF 的生命周期管理：

- **`Init()`** 加载并固定三个 BPF 目标文件，向 BPF 字节码注入宿主机相关的常量（IP、MAC、接口索引），并挂载共享 TC 过滤器。
- **`AddTAPDevice()` / `DelTAPDevice()`** 注册和注销沙箱 TAP 设备，包括其元数据、CIDR 策略及静态 L7 牵引条目。
- **`AttachFilter()`** 在 TAP 设备上创建 clsact qdisc，并挂载 `from_cube` TC 过滤器。
- **`SetSNATIPs()`** 填充 SNAT IP 池。
- **端口映射 API**（`AddPortMapping`、`DelPortMapping` 等）在运行时更新端口映射表。
- **会话回收器** 以后台 goroutine 方式运行，定期清理过期的 NAT 会话。

### 1.4 BPF Map

三个程序通过 `/sys/fs/bpf/` 下固定的 BPF Map 共享状态：

| 分组 | Map | 用途 |
|------|-----|------|
| 设备注册表 | `mvmip_to_ifindex`、`ifindex_to_mvmmeta` | 沙箱 IP、TAP 和会话策略版本 |
| NAT 会话 | `egress_sessions`、`ingress_sessions` | 双向五元组会话跟踪（见 §3） |
| SNAT 池 | `snat_iplist` | SNAT IP 及每个 IP 的源端口水位线 |
| 端口映射 | `remote_port_mapping`、`local_port_mapping` | 沙箱对外暴露服务的静态 NAT 规则（见 §7） |
| 全局策略 | `global_deny_out` | 计算节点本地全局黑名单，先于沙箱规则检查（见 §5） |
| 沙箱策略 | `allow_out_v3`、`deny_out` | 静态 IP 和协议放行、TCP 牵引以及 CIDR 拒绝（§5–6） |

每沙箱的放行行和牵引行共享 `allow_out_v3` 的 **8192 条容量**。`mvm_meta` 不保存端口表，牵引端口数没有单独上限。

所有 Map 通过文件系统固定，使得在不同时间加载的程序（例如 `Init()` 之后才加载的每 TAP 过滤器）能够共享状态。

---

## 2. 流量路径

### 2.1 出站：沙箱到外部网络

当沙箱进程发起到外部的连接时，报文经过以下路径：

```mermaid
graph LR
    A["沙箱<br/>169.254.68.6:src_port"] -->|原始报文| B["TAP 设备"]
    B -->|TC ingress| C["from_cube<br/>(mvmtap.bpf.c)"]
    C -->|直接 SNAT| D["宿主机网卡"]
    C -->|TCP 牵引| P["cube-dev / TPROXY / CubeEgress"]
    P -->|连接原目的 IPv4 和端口| E
    D --> E["外部网络"]
```

**详细步骤：**

1. 沙箱发送报文，源 IP 为 `169.254.68.6`（固定内部地址），源端口由其 TCP/UDP 栈选择。
2. 报文进入 TAP 设备，命中 `from_cube` TC ingress 过滤器。
3. `from_cube` 检查目标。若为沙箱网关（`169.254.68.5`），过滤器将报文重定向到 `cube-dev`，交给宿主机协议栈处理。
4. 对于其他目标，`from_cube` 依次执行：
   - **评估网络策略**：先查全局 Map，再查 `allow_out_v3` 与 `deny_out`（§5–6）。牵引的 TCP 报文交给 `cube-dev` 和 TPROXY，不走直接 NAT。
   - **对于直连流量**，在 `egress_sessions` 和 `ingress_sessions` 创建或更新 NAT 会话。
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

`from_world` 处理两种情况：

- **基于会话的反向 NAT** —— 过滤器在 `ingress_sessions` 中查找报文的五元组。若匹配成功，则重建沙箱侧的原始五元组，执行反向 DNAT，并将报文重定向到对应 TAP 设备。
- **端口映射入站** —— 若会话未匹配，过滤器根据目标端口查找 `remote_port_mapping`。若匹配成功，说明这是沙箱对外暴露服务的入站连接，过滤器将目标 DNAT 到沙箱的监听端口并重定向至 TAP。

### 2.3 宿主机到沙箱流量

宿主机侧有两类流量通过 `cube-dev` 进入沙箱，均由 `from_envoy` 处理：

```mermaid
graph LR
    A["CubeEgress 代理<br/>宿主机就绪探测"] -->|报文| B["cube-dev"]
    B -->|TC egress| C["from_envoy<br/>(localgw.bpf.c)"]
    C -->|DNAT 到沙箱 IP<br/>重定向| D["TAP 设备"]
    D --> E["沙箱"]
```

两种情况下 `from_envoy` 都会将目标改写为沙箱内部 IP（`169.254.68.6`），然后将报文重定向到沙箱的 TAP。差别在于源地址的处理方式：

- **CubeEgress 代理回包。** 当沙箱的出站 HTTP/HTTPS 被重定向到宿主机上的 L7 透明代理（CubeEgress）时，CubeEgress 会代表沙箱与真实远端建立连接、接收响应，然后通过 `cube-dev` 把响应送回沙箱，源 IP 保留为真实的远端地址（借助 `IP_TRANSPARENT`）。`from_envoy` **保留该源 IP**，因此沙箱看到的响应就像是从远端对端直接回来的一样。
- **宿主机发起的就绪/存活探测。** 宿主机自身会向沙箱内的服务发送就绪与存活探测。这类报文来自宿主机协议栈，通过 `cube-dev` 出站，源 IP 是 cube-dev 自身的地址。`from_envoy` **将源地址改写为沙箱网关**（`169.254.68.5`），因此沙箱看到的探测就像是从其默认网关发来的一样。

---

## 3. 会话跟踪

CubeVS 维护有状态的连接跟踪，以确保回复报文能被正确反向 NAT，同时清理陈旧连接。

### 3.1 双 Map 设计

两个 Map 协同工作：

- **`egress_sessions`** 是主会话表。Key 为沙箱侧的原始五元组。Value 保存完整的 NAT 状态：SNAT IP 和端口、TAP ifindex、时间戳、TCP 状态以及主动关闭标志。
- **`ingress_sessions`** 是反向查找表。Key 为外部侧的五元组。Value 仅存储足以重建 `egress_sessions` Key 并完成反向 NAT 的信息。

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

会话过期时，回收器同时删除 `egress_sessions` 与 `ingress_sessions` 中的条目。若会话不在正常终止状态（例如 `ESTABLISHED` 未经 FIN 即超时），会记录告警。回收器还会监控会话数量，当占用率超过 Map 容量的 80% 时发出告警。

---

## 4. SNAT 与 DNAT

### 4.1 SNAT：出站地址转换

沙箱的每个出站报文在离开宿主机前，必须将源地址改写为可路由地址。CubeVS 在 `from_cube` 中使用最多四个 SNAT IP 的地址池完成此操作。

**IP 选择** 按沙箱确定性分配：`index = jhash(sandbox_ip) % 4`。这确保同一沙箱的所有连接使用相同的 SNAT IP，简化了外部防火墙规则和日志记录。

**端口分配** 为每个 SNAT IP 槽位维护独立游标，即使多个槽位共享同一地址。游标初始值为 30000，每次分配的首次探测使用游标指向的端口。若反向流的键已存在于 `ingress_sessions` 中，后续每次重试都从 30000 到 65535（含两端）随机选取一个端口。每次探测都会在 BPF 自旋锁内将游标移至候选端口的下一位，遇到 65535 则回到 30000。若总共 10 次探测均失败，则丢弃该报文。

分配成功后，`from_cube` 原地更新 IP 和传输层头部，再将报文重定向到宿主机网卡。

### 4.2 DNAT：入站地址转换

DNAT 发生在三种场景中：

1. **宿主机到沙箱流量**（cube-dev 上的 `from_envoy`）—— 目标 IP 被改写为沙箱内部 IP（`169.254.68.6`）。源地址要么保留（CubeEgress 代理回包），要么改写为沙箱网关（宿主机发起的探测）；详见 §2.3。
2. **会话回复流量**（宿主机网卡上的 `from_world`）—— 目标 IP 和端口从节点的 SNAT 地址改写回沙箱的原始源地址和端口，由 `ingress_sessions` 中的反向查找提供转换。
3. **端口映射流量**（宿主机网卡上的 `from_world`）—— 对通过端口映射暴露的服务，目标直接根据 `remote_port_mapping` 改写为沙箱的监听端口，不经过会话表。

---

## 5. 网络策略（基于 CIDR）

CubeVS 使用 LPM（最长前缀匹配）Trie 执行 IP 策略和静态牵引。

### 5.1 架构

每个沙箱可以为其 TAP 设备关联两个 LPM Trie：

- **`allow_out_v3`** 存放 IP/CIDR 放行项（`/32` 或更短）、`203.0.113.10:993:tcp` 等精确 L4 放行项和 TCP 牵引项。完整 `/56` 键由 32 位地址、16 位端口和 8 位协议组成。值区分直连放行与牵引。
- **`deny_out`** 拒绝未命中放行或牵引的目的 CIDR。

两者均实现为以 TAP ifindex 为 Key 的 Hash-of-Maps，因此一个沙箱的策略更新不会触及其他沙箱的 Map。

### 5.2 评估顺序

处理内部网关流量和映射端口回包后，CubeVS 对每个出站报文依次检查：

1. `global_deny_out`：节点启用 `common.global_egress_policy.deny_enabled: true` 时在沙箱规则（含 `operator_allow_out`、沙箱 `allow_out` 和 L7）之前拒绝匹配流量，默认 `false`。
2. TCP **先**在 `allow_out_v3` 查 `(0.0.0.0, port, TCP)/56`。只有专用牵引哨兵才重定向整个端口。忽略本次探测返回的普通最长前缀匹配（包括 `/0`）。
3. 未命中时（或非 TCP）查真实 `(IP, 端口, 协议)`。定向 TCP `/56` 只重定向指定目标，普通放行项允许 SNAT。
4. 沙箱 `deny_out`：命中则拒绝（TCP RST / 非 TCP 丢弃），否则直接 SNAT 放行。

`global_deny_out` 变更对存量连接的下一个出站包生效。若改为拒绝或在直接 NAT 和 L7 之间切换，旧会话即作废。私网段并非无条件拒绝，详见[平台全局出网策略](../guide/network-policy.md#平台全局出网策略)。

### 5.3 策略配置

注册 TAP 设备时，调用方提供 `MVMOptions` 结构体，其中包含：

- `AllowInternetAccess` —— 若为 `false`，安装 `0.0.0.0/0` 全面拒绝规则。
- `AllowOut` / `DenyOut` —— IPv4 CIDR 列表，以及（仅 `AllowOut`）限定端口的 L4 IP 条目（如 `203.0.113.10:993:tcp`、`8.8.8.8:icmp`）。
- 从域名放行项与 `network.rules` 提取的静态牵引条目（§6）。

策略可在运行时通过更新内层 LPM Trie 与 `mvm_meta`（并递增 `policy_version`）完成热更新，无需卸载或重新加载 BPF 程序。

---

## 6. 网络策略（域名策略与静态 L7 端口牵引）

对于 IP 频繁轮换的 CDN 或云托管服务，纯 CIDR 规则难以稳定维护；而在 eBPF 中做 DNS 响应学习又容易受短 TTL、本地缓存以及共享 anycast IP 带来的竞态影响。因此 CubeVS **不再在 eBPF 中执行 DNS 拦截与 IP 学习**，而是统一通过 **每沙箱静态 TCP 端口牵引至 CubeEgress** 来执行域名 `allow_out` 与 `network.rules`。

### 6.1 工作方式

Cubelet 为域名或不限定主机的规则按 TCP 端口写入共享哨兵。指定 IP 的 HTTP 规则只写 `(ip, port, TCP)/56`。同一元组上，牵引优先于沙箱 IP 放行。每沙箱同一牵引端口只能使用一种 scheme。只有 `allow_out` 中的域名（含自定义端口）要求 deny-all 兜底。域名规则单独使用或与 IP 放行项组合时，既不要求也不自动添加 deny-all。

`from_cube` 将带 mark 的流量重定向至 `cube-dev`，由 TPROXY 分发：

- `http` → `0xCE010000` → `:8080`：检查 HTTP Host 和请求。
- `https` → `0xCE020000` → `:8443`：stream 监听器预读 ClientHello SNI。由域名授权或沙箱 IP 策略放行时，代理原样透传 TLS；由 `rules` 管辖时转至 `127.0.0.1:18443` 做 MITM。OpenResty 补丁 `0003` 仅向内部监听器发送 PROXY 头，保留沙箱和原目的地址。MITM 校验 `Host == SNI`。

CubeEgress 比较 `rules` 和 `allow_out_domains`。精确域名和指定原目的 IP 的规则优先，其次是后缀最长的通配域名，最后是兜底或不限定主机的规则。同级由 `rules` 管辖。不改变规则顺序；明确拒绝或无完整匹配时不回退。

对于有效的 HTTP Host 或 HTTPS 域名 SNI，若两组策略都不适用，CubeEgress 按原目的 IPv4 地址和 TCP 端口先查 `allow_out_ips`（含运维放行），再查沙箱 `deny_out_ips`，均未命中则默认允许。若旧策略缺少 `deny_out_ips`，回退时必须显式授权 IP。HTTPS 无有效 SNI 时，必须有显式 IP 授权且无规则覆盖该 HTTPS 端口才能透传。牵引端口不支持任意 TCP 协议。详见[出网策略](../guide/network-policy.md)。

### 6.2 DNS 与更新

沙箱 DNS 通常按 IP 策略走普通 NAT。仅当存在域名放行项或域名规则（含 `*`）时，才自动放行生效的 IPv4 解析器（默认或自定义）的 TCP 和 UDP 53。

对于 HTTP、HTTPS MITM 和 HTTPS 透传（含独立 IP 授权），CubeEgress 均连接原目的 IPv4 地址和端口。代理不解析域名，也不验证域名是否解析到目的 IP。HTTP Host 和透传 SNI 只是客户端声明，不能证明目标归属于该域名。HTTPS MITM 仍按原始 SNI 校验上游证书。

Cubelet 复用 CubeVS 生效的沙箱拒绝 CIDR 生成 `deny_out_ips`，包含五条内置网段，`allow_internet_access=false` 时还包含 `0.0.0.0/0`。该字段随现有策略版本下发，计入摘要，实时 PUT 和启动 dump 均携带。`global_deny_out` 仍只在 CubeVS 生效。

Cubelet 在重启或更新失败后按上一次已提交的策略对账。stream worker 主动复核 HTTPS 透传，包括空闲连接，在确认更新前关闭不再符合透传条件的连接，包括改为需要 MITM 的连接。

---

## 7. 端口映射

沙箱无法从宿主机外部直接访问。当沙箱需要暴露服务时，CubeVS 提供端口映射 —— 一条静态 NAT 规则，将到达宿主机特定端口的流量转发到沙箱的特定端口。

### 7.1 双向映射

两个 BPF Map 支撑端口映射：

- **`remote_port_mapping`** 将宿主端口映射到（TAP ifindex，沙箱监听端口）。`from_world` 用它将入站连接路由到正确的沙箱。
- **`local_port_mapping`** 将（TAP ifindex，沙箱监听端口）映射回宿主端口。`from_cube` 在存在对应活跃入站端口映射会话时，将沙箱发出的回包 SNAT 到节点 IP 与映射端口；无会话的非 SYN 报文会被丢弃。

### 7.2 入站流程

1. 外部客户端发送报文到 `node_ip:host_port`。
2. `from_world` 查找 `remote_port_mapping[host_port]`。
3. 若匹配，过滤器将目标改写为 `169.254.68.6:sandbox_listen_port` 并重定向到 TAP 设备。

此路径不会在会话表中创建条目，使 Map 在长连接服务场景下保持精简。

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
- **hairpin：同机访问 `nodeIP:hostPort`**。适用于不便区分同机/跨机的客户端。数据面在 `from_cube` 中识别目的为 `nodenic_ip` 且 `remote_port_mapping[dport]` 命中的 TCP 报文，先按普通出口流程做 SNAT（源改写为 `snat_ip:临时端口`）。平台全局出网检查先于 `classify_egress_flow`，命中黑名单时会直接重置连接。通过检查的报文再环回进主网卡 ingress（`BPF_F_INGRESS`）交给 `from_world` 完成 DNAT。回包在 `from_cube` 的 `local_port_mapping` 快路径中按"对端地址是否为本机 SNAT 地址（`nodenic_ip` 或 `snat_iplist` 中的地址）"分流：本机回包环回主网卡 ingress 走 `tcp_nat_session` 反向 NAT，外部回包照旧出物理网卡。整条路径不依赖交换机 hairpin。

使用 hairpin 的注意点：

- **出网策略照常生效**。若已启用的 `global_deny_out` 覆盖节点 IP，无论沙箱 `allow_out` 或 `operator_allow_out` 如何配置，hairpin 访问都会被拦截；如需 hairpin 访问，需将节点 IP 从 `deny_out` 中排除。未命中全局黑名单时，按发起方沙箱策略处理。系统不会自动添加节点本地地址。
- **不支持对母机 IP 配置 L7 域名规则**：hairpin 报文若被判定为 L7 代理流量会被直接 RST，因为从宿主协议栈无法触达 hostPort。
- SNAT 临时端口段（`30000` 起）与 hostPort 段（`20000`--`29999`）不重叠，回包在主网卡 ingress 上不会误命中 `remote_port_mapping`。
- 每条 hairpin 连接会建立一对常规 SNAT 会话（egress + ingress），由现有会话回收器按超时清理；沙箱回滚的 generation 语义与普通出口连接一致。

面向使用者的访问方式选择与操作步骤见[沙箱间互访指南](../guide/sandbox-to-sandbox.md)。

---

## 8. TAP 设备生命周期

每个沙箱获得一个专用的 TAP 设备，作为其在宿主侧的唯一网络接口。CubeVS 管理这些设备的完整生命周期。

**注册。** `AddTAPDevice` 注册沙箱元数据，初始化每个 TAP 的 IP 策略和牵引 Map。全局规则独立维护。

**过滤器挂载。** TAP 设备在操作系统层面创建后，`AttachFilter(ifindex)` 在其上创建 clsact qdisc 并挂载 `from_cube` TC 过滤器。从此刻起，沙箱发送的每个报文都会被拦截。

**清理。** `DelTAPDevice(ifindex, ip)` 移除每沙箱的策略 Map 与设备注册表条目。引用此 TAP 设备的活跃会话保留在原处 —— 会话回收器会在超时后清理它们，从而避免在销毁时进行代价高昂的全 Map 扫描。

---

## 9. 初始化

`cubevs.Init()` 在 Cubelet 内嵌网络运行时启动时调用一次（网络插件 / `NetworkController` 初始化阶段）。在加载之前，先将宿主机相关的常量（沙箱 IP 与网关 IP，cube-dev 接口索引/IP/MAC，宿主机网卡接口索引/IP/MAC，下一跳网关 MAC）注入到 BPF 字节码中，然后将三个 BPF 程序及其 Map 加载并固定到 `/sys/fs/bpf/` 下。随后挂载共享 TC 过滤器：`from_envoy` 挂到 cube-dev 的 egress，`from_world` 挂到宿主机网卡的 ingress。每 TAP 的 `from_cube` 过滤器在稍后随沙箱的创建逐个挂载（见 §8）。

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
        EG["CubeEgress 代理 /<br/>宿主机探测"]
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

- **内核选择转发路径。** eBPF 执行 IP 策略和 TCP 牵引，处理 NAT、会话与 ARP。CubeEgress 执行域名和应用层策略，不从沙箱 DNS 学习地址。
- **每个沙箱端到端隔离。** 各自的 TAP 设备、各自的策略 Map、各自的会话 —— 同一宿主机上的两个沙箱之间没有共享的网桥或交换机。
