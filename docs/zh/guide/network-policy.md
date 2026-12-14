# 出网网络策略

Cube Sandbox 的出网控制不是单一开关，而是由 **API 校验、模板合并、Cubelet 内置 network runtime 下发、CubeVS eBPF 数据面、CubeEgress L7 代理** 共同完成的一条链路。理解这条链路后，配置 `allow_out`、`deny_out` 和 `rules` 时会更容易判断：某个包会被直接转发、被拒绝、被 DNS 学习忽略，还是进入 HTTP/HTTPS 代理。

本文重点说明：

- 用户在 SDK / API 中如何配置出网策略。
- `allow_out`、`deny_out`、`rules` 如何被合并和下发。
- CubeVS 在 `from_cube` 方向逐步如何判断、转发、SNAT 或拒绝。
- DNS 域名 allow-list 如何查询、匹配、学习 A 记录。
- 哪些流量会进入 CubeEgress，哪些不会。
- 常见场景配置示例和排障方法。

请求级的 L7 行为，例如完整的 HTTP/HTTPS 规则匹配、审计日志、header 注入、TLS CA 等，请继续参考 [出网安全代理（过滤与凭证注入）](./security-proxy.md)。本文只解释“网络层如何把该进代理的流量送进代理”。

## 总体架构

出网流量从沙箱发出后，大致经过下面几层：

```mermaid
flowchart LR
    A[Sandbox process] --> B[TAP device]
    B --> C[CubeVS from_cube]
    C -->|direct L3/L4 egress| D[SNAT + host NIC]
    C -->|L7_REQUIRED TCP 80/443| E[cube-dev]
    E --> F[Host TPROXY]
    F --> G[CubeEgress]
    G --> H[External service]
    D --> H
```

各组件职责如下：

| 组件 | 主要职责 |
| --- | --- |
| CubeAPI | 接收 SDK/API 请求，映射网络配置，并转成 CubeMaster 请求。 |
| CubeMaster | 将模板里的网络配置和本次创建请求里的网络配置合并，然后调度到 Cubelet 内置 network runtime。 |
| Cubelet 内置 network runtime | 把 `CubeNetworkConfig` 转成 CubeVS 可理解的 `MVMOptions`；从 L7 `rules` 中抽取网络可达目标；注册或更新 TAP 的 eBPF map。它也在受控域名的 DNS 投递路径上：学习 A 记录，再把应答注入回 TAP。Cubelet 停机期间，这些域名的 DNS 会被阻断。 |
| CubeVS | 运行在宿主机 eBPF 数据面。负责 per-sandbox L3/L4 allow/deny、跟踪已配置域名的 DNS 查询、session/NAT、TCP RST 拒绝，以及是否把流量送到 L7 代理。受控域名上可学习的应答不在这里转发，由 Cubelet 投递。 |
| CubeEgress | 透明 HTTP/HTTPS 代理。只处理被 CubeVS 标记为需要 L7 检查的 TCP 流量（默认 TCP/80、TCP/443，或规则自定义的端口），执行完整 `rules`。 |

一个关键点是：**出站策略的主动判断发生在沙箱流量进入 TAP 后的 `from_cube` 方向**。宿主机网卡上的 `from_world` 方向主要处理已有会话的回包反向 NAT、端口映射流量，以及 DNS 响应学习；它不是出站 allow/deny 的主判断入口。

## 用户可配置字段

创建沙箱时，以下字段共同决定出网行为：

| 字段 | 配置位置 | 生效层 | 含义 |
| --- | --- | --- | --- |
| `allow_internet_access` | `Sandbox.create(allow_internet_access=...)` | CubeVS | 是否默认允许公网出网。默认 `true`。为 `false` 时，CubeVS 会安装 `0.0.0.0/0` 的 deny-all 规则，然后依靠显式 allow 放行。 |
| `allow_out` | `network["allow_out"]` | CubeVS | 显式允许的 IPv4、CIDR 或 DNS 域名。IP/CIDR 写入 `allow_out_v3`；域名写入 `dns_allow`，通过 DNS 查询和响应学习变成临时 IP allow。条目也可以限定到一个端口和协议，例如 `203.0.113.10:993:tcp`（见[限定端口和协议的条目](#限定端口和协议的条目)）。 |
| `deny_out` | `network["deny_out"]` | CubeVS | 显式拒绝的 IPv4 或 CIDR。这里不接受域名，也不接受限定端口的条目。 |
| `rules` | `network["rules"]` | CubeVS + CubeEgress | HTTP/HTTPS L7 规则。CubeVS 只抽取其中的 `match.sni` / `match.host` 作为网络可达目标并打上 L7 标记；CubeEgress 才会执行完整 match/action。 |

CubeVS 的基础 IP 策略优先级是：

1. **平台全局策略（`global_allow_out` → `global_deny_out`）**：在所有沙箱级规则之前生效：
   - 命中 `global_allow_out` 时，仅豁免 `global_deny_out`，继续走下方沙箱级规则。
   - 否则若命中 `global_deny_out`，立即拒绝（已有 TCP 连接也会立即断开）。
2. **沙箱级 `allow_out_v3`**：查找键是目的 IP、端口和协议，按最长前缀匹配。命中则允许；如果条目带 `L7_REQUIRED` 标记，该 TCP 连接会被送入 CubeEgress。
3. **沙箱级 `deny_out`**：命中则拒绝。TCP 会尽量返回 RST，非 TCP 直接 drop。
4. **都不命中时默认允许**：除非 `allow_internet_access=false` 已经通过 `deny_out` 安装了 `0.0.0.0/0`。

也就是说，策略优先级是：**`global_deny_out`（除非被 `global_allow_out` 豁免） > 沙箱 `allow_out_v3` > 沙箱 `deny_out` > default allow**。

::: warning 内置内网保护
平台全局出网策略内置了全部 14 个非公网 IPv4 网段（RFC 6890，含 `10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`169.254.0.0/16` 及 `203.0.113.0/24` 等示例网段）与宿主机本地地址（`auto_deny_node_local: true`）。新装集群默认 `enabled: false`，便于运维先按需配好黑白名单豁免后再开启。

开启后，沙箱级的 `allow_out` 无法绕过该层。如果业务沙箱需要访问内网服务、自定义私网 DNS 或同宿主机 `nodeIP:hostPort` hairpin，须先由平台管理员在 `global_allow_out` 中放行（见下文[平台全局出网策略](#平台全局出网策略)），同时沙箱侧也要允许该目标。

当 `allow_internet_access=false` 时，沙箱安装 `0.0.0.0/0` 兜底拒绝；显式 `allow_out` 和 L7 目标可以覆盖沙箱的 deny-all，但在平台全局策略开启时不能覆盖平台全局黑名单。
:::

## 数量上限

在修改沙箱 eBPF map 之前，CubeVS 会统计由 `allow_out`、`deny_out` 和从 `rules` 抽取出的网络目标生成的最终唯一 map key。超限错误会经 Cubelet、CubeMaster 和 CubeAPI 逐层返回给创建沙箱的调用方。

| 最终 map 计数 | 上限 |
| --- | --- |
| `global_allow_out` / `global_deny_out`：管理员配置的平台全局规则（不含自动追加的 DNS、`operator_allow_out` 和节点本地网段） | 各 `512` 条 |
| `network.allow_out_v3`：来自 `allow_out` 和 `rules[].match.host/sni` 的 allow 行：每个 IP/CIDR 一行，每个 L7 (host, port) 一行，每条限定端口的条目一行 | `8192` 条 |
| `network.deny_out`：最终唯一 deny key；启用内置内部网段时也计入其中 | `8192` 条 |
| `network.dns_allow`：来自 `allow_out`（含限定端口的域名条目）和 `rules[].match.host/sni` 的唯一域名 key | `1024` 条 |

DNS inner trie 总容量是 `1024` 条域名规则。DNS policy mode 单独存放在 `ifindex_to_mvmmeta` 中，因此 `dns_allow` 不再为模式 marker 保留条目。

等价目标按最终 map key 去重。例如 `198.51.100.1` 和 `198.51.100.1/32` 只算一个 IP key；域名 key 会转为小写并忽略尾部的 `.`。

超限错误会包含最终 map 计数器、实际数量和最大值：

```text
network.allow_out_v3 exceeds maximum entries: got 8193, max 8192
network.deny_out exceeds maximum entries: got 8193, max 8192
network.dns_allow exceeds maximum entries: got 1025, max 1024
```

## 配置语法

### `allow_out`

`allow_out` 用来表达 L3/L4 网络可达性，支持：

- IPv4 地址，例如 `1.1.1.1`，内部按 `/32` 处理。
- IPv4 CIDR，例如 `203.0.113.0/24`。
- 普通 DNS 域名，例如 `api.example.com`。
- 前缀 `*.` 通配域名，例如 `*.example.com`。

通配域名只匹配子域，不匹配 apex 域名：

| 配置 | 匹配 | 不匹配 |
| --- | --- | --- |
| `*.example.com` | `api.example.com`、`a.b.example.com` | `example.com` |
| `example.com` | `example.com` | `api.example.com` |

域名会被转换成小写并去掉尾部的 `.`。只支持合法 DNS 域名；类似 `999.999.999.999` 这种 dotted-decimal 但不是合法 IPv4 的值会被拒绝或忽略。

当 `allow_out` 包含 DNS 域名时，请求必须同时建立 deny-all 兜底。可以二选一：

- 设置 `allow_internet_access=false`，CubeVS 会自动把 `0.0.0.0/0` 写入 `deny_out`。
- 或者显式在 `deny_out` 中包含 `0.0.0.0/0`。

这是因为域名 `allow_out` 需要先通过 DNS A 响应学习成临时 IP allow 条目。如果没有 deny-all 兜底，未学习到的目的 IP 仍会被默认放行，域名 allow-list 就会产生误导。

为了让域名能够被解析，只要策略中出现域名（`allow_out` 中的域名，或 L7 规则的 `host` / `sni`），Cubelet 就会同时放行沙箱的 DNS resolver。resolver 只放行 UDP 和 TCP 的 53 端口，相当于额外加上 `<resolver>:53:udp` 和 `<resolver>:53:tcp`，resolver 的其他端口仍被拒绝。由早期版本创建的沙箱会保留放行全部端口的 resolver 条目，直到下一次更新策略。

#### 限定端口和协议的条目

`allow_out` 条目可以把单个 IPv4 地址或域名限定到一个目的端口和协议：

| 条目 | 放行 |
| --- | --- |
| `203.0.113.10:993:tcp` | 只放行到 `203.0.113.10` 的 TCP 993 |
| `imap.example.com:993:tcp` | 放行到 `imap.example.com` 所有 DNS 学习地址的 TCP 993 |
| `*.example.com:465:tcp` | 放行到 `example.com` 各子域学习地址的 TCP 465 |
| `8.8.8.8:53:udp` | 只放行到 `8.8.8.8` 的 UDP 53 |
| `8.8.8.8:icmp` | 只放行到 `8.8.8.8` 的 ICMP echo |

规则：

- 写了端口就必须写协议，`tcp` / `udp` 必须带端口。`host:993` 和 `host:tcp` 会被拒绝。
- `icmp` 不能带端口。`host:0:icmp` 和 `host:993:icmp` 会被拒绝。
- 端口是 1-65535 的十进制数，不能有前导 0。协议名不区分大小写。
- 主机必须是单个 IPv4 地址或域名（可以用前缀 `*.`）。单个地址也可以写成 `/32`，例如 `10.0.0.56/32:3000:tcp`。更宽的 CIDR 会被拒绝。
- 每个主机最多 8 条限定端口的条目。
- `deny_out` 不接受限定端口的条目。
- 限定端口的域名条目也是域名条目，同样需要上面的 deny-all 兜底。

在 deny-all 下，限定端口的条目只放开对应的端口和协议，到同一主机的其他端口、其他协议和 ICMP 仍被拒绝。如果同一主机还有普通条目（`203.0.113.10` 或 `imap.example.com`），两条都生效，结果仍是全端口、全协议放行。

这类流量走普通 NAT，不经过 CubeEgress，所以适用于任意 TCP/UDP 协议，包括 IMAPS、SMTPS 和 DNS。HTTP/HTTPS 的策略请用 `rules`。同一主机、同一端口上的 `tcp` 条目和 L7 规则会被拒绝，因为透传会绕过 CubeEgress，例如 `api.example.com:443:tcp` 和针对 `api.example.com` 443 端口的规则同时出现。两者只在运行时才相遇时（例如 L7 域名解析到的 IP 恰好有限定端口的条目），L7 规则优先。

限制：

- 按 IP 生效。`imap.example.com:993:tcp` 放行的是学习到的地址的 TCP 993，同一地址上的其他域名也能通过这个端口访问。
- 域名条目依赖被跟踪的 resolver 返回的 DNS 应答。直接连接从未学习过的硬编码 IP 会被拒绝。
- ICMP 只支持 echo。
- 这种写法是 CubeSandbox 扩展。E2B SDK 会原样透传给 CubeSandbox，但 E2B Cloud 不接受。
- 回滚到不支持该写法的版本时，这些条目会被丢弃，访问范围收窄（失败关闭）。旧版本会拒绝仍带这类条目的请求，回滚前请先移除。Cubelet 为域名策略自动添加的 resolver 条目也在此列：回滚后，带域名策略的运行中沙箱无法访问 resolver，直到其策略被更新一次，旧版本会以旧的形式重新加入 resolver。

### `deny_out`

`deny_out` 只支持 IPv4 或 IPv4 CIDR，例如：

```python
network={
    "deny_out": [
        "169.254.169.254/32",
        "10.0.0.0/8",
    ],
}
```

`deny_out` 不支持域名，也不支持限定端口的条目。原因是拒绝域名需要处理 DNS 解析、多 A 记录、TTL、CNAME、缓存污染等问题，而当前拒绝逻辑是纯 IP/CIDR LPM 匹配。

在 `allow_internet_access=false` 的严格模式下，`0.0.0.0/0` 已经作为兜底拒绝安装到 `deny_out`。这时额外配置更窄的 `deny_out` 通常只是表达意图，不会比 deny-all 更严格；真正需要配置的是要放行的 `allow_out` 或带 `host` / `sni` 的 L7 `rules`。

### `rules`

`rules` 是 L7 HTTP/HTTPS 规则，完整规则由 CubeEgress 执行。每条规则通常包含：

- `name`：规则名，用于审计和模板合并。
- `match.scheme`：`http` 或 `https`。
- `match.sni`：TLS SNI。支持普通域名、`*.` 通配域名，以及单独的 `*`。
- `match.host`：HTTP Host。支持域名、`host:port`、IPv4、IPv4 CIDR、`*.` 通配域名，以及单独的 `*`。
- `match.method`：HTTP 方法列表，方法之间是 OR。
- `match.path`：默认精确匹配；尾部 `*` 表示前缀匹配，例如 `/v1/*`。
- `action.allow`：`true` 放行，`false` 拒绝。
- `action.audit`：审计级别，例如 `metadata`、`full`、`none`。
- `action.inject`：可选 header 注入，仅在 allow 且 HTTPS 条件满足时生效。

多个字段之间是 AND 关系。例如同时设置 `scheme=https`、`sni=api.example.com`、`method=["POST"]`、`path=/v1/*`，表示这些条件都满足才匹配。

::: tip 受限出网场景下，L7 规则要写 `host` 或 `sni`
CubeVS 只会从 `rules[].match.sni` 和 `rules[].match.host` 抽取网络可达目标。`method`、`path`、`scheme` 只能在 CubeEgress 里判断，无法告诉 CubeVS 目标 IP 应该被放行或送入代理。

因此，当 `allow_internet_access=false` 时，每条需要真正访问外部 HTTP/HTTPS 服务的 L7 规则都应该包含 `host` 或 `sni`。只写 `method` 和 `path` 的规则可能永远到不了 CubeEgress，因为网络层不知道该允许哪个目的 IP。
:::

### 通配 `*`

`host="*"` 或 `sni="*"` 匹配所有域名。它和 `*.example.com` 不同，后者仍然只匹配子域。

把它和 `allow_internet_access=false` 一起用。沙箱通过 DNS A 查询解析出的每个名字都会被学习，这些地址上放行的端口和其它 L7 目标相同。规则写了 `port` 就打开该端口；没写 `port` 时按 scheme 取默认端口（`http` → 80，`https` → 443）；`port` 和 `scheme` 都没写则打开 TCP/80 和 TCP/443。没有发出 DNS 查询的连接不会放行，包括沙箱里已经缓存的地址和直接填写的公网 IP。

`*` 可以带凭证注入，校验和具名主机相同。精确域名和 `*.example.com` 仍然优先于 `*`。

## 控制面合并与下发流程

从用户请求到 eBPF map，大致流程如下：

```mermaid
flowchart TD
    A[SDK/API request] --> B[CubeAPI map request]
    B --> C[CubeMaster request]
    C --> D[Merge template CubeNetworkConfig]
    D --> E[Cubelet NetworkRuntime EnsureNetwork]
    E --> F[Translate CubeNetworkConfig]
    F --> G[Cubelet runtime cubeVSTapRegistration]
    G --> H[Extract L7 allow targets from rules]
    H --> I[CubeVS AddTAPDevice / UpsertTAPDevice]
    I --> J[Validate final unique map keys]
    J --> K[allow_out_v3 / deny_out / dns_allow maps]
    E --> L[CubeEgress receives full rules]
```

### 1. CubeAPI 映射和转发

CubeAPI 接收用户的 `SandboxNetworkConfig`，正确配置方式如下：

```python
network={
    "allow_out": ["api.example.com"],
    "deny_out": ["203.0.113.0/24"],
    "rules": [...],
}
```

CubeAPI 会把请求映射成 CubeMaster 的 `CubeNetworkConfig`，并转发 `allow_out`、`deny_out` 和完整的 `rules` 列表。

### 2. CubeMaster 与模板合并

如果模板里也带了 `CubeNetworkConfig`，CubeMaster 会把模板配置和用户请求配置合并：

- `allowInternetAccess`：如果请求中显式设置，则覆盖模板值。
- `allowOut`：把请求列表追加到模板列表后，并按字符串去重。
- `denyOut`：把请求列表追加到模板列表后，并按字符串去重。
- `rules`：请求规则会排在模板规则之前。若两者包含相同的 `name`，由于规则列表采用 first-match-wins 机制，CubeEgress 会优先匹配请求规则；同名的模板规则不会被覆盖或删除，而是保留在合并后列表的后续位置。

合并后的 `CubeNetworkConfig` 会发给 Cubelet 内置 network runtime。内置 network runtime 抽取 L7 网络可达目标后，由 CubeVS 校验最终唯一 eBPF map key。

### 3. Cubelet 内置 network runtime 提取 CubeVS 目标

Cubelet 内置 network runtime 收到 `CubeNetworkConfig` 后，会构造 CubeVS 的 `MVMOptions`：

- `AllowInternetAccess`：未设置时默认 `true`。
- `AllowOut`：直接来自用户/模板合并后的 `allowOut`。
- `DenyOut`：直接来自用户/模板合并后的 `denyOut`。
- `L7AllowOut`：从每条 `rules[].match.sni` 和 `rules[].match.host` 中抽取。

L7 目标抽取规则：

| 来源 | 处理方式 |
| --- | --- |
| `match.sni` | 只接受合法域名或 `*.` 通配域名；转小写，去掉尾部 `.`；不接受 IP。 |
| `match.host` 为 `host:port` | 去掉端口，只保留 host。 |
| `match.host` 为 IPv4 | 保留为 `/32` 形式的 IP 目标。 |
| `match.host` 为 IPv4 CIDR | 保留 CIDR。 |
| `match.host` 为域名或 `*.` 通配域名 | 规范化为小写域名目标。 |
| 无效 host/SNI | 不作为 CubeVS 目标下发。 |

例如：

```python
rules = [
    Rule(match=Match(sni="API.Example.COM."), action=Action(allow=True)),
    Rule(match=Match(host="gateway.example.com:8443"), action=Action(allow=True)),
    Rule(match=Match(host="1.2.3.4:443"), action=Action(allow=True)),
    Rule(match=Match(host="10.1.2.3/8"), action=Action(allow=True)),
]
```

会抽取出类似目标：

```text
api.example.com
gateway.example.com
1.2.3.4
10.0.0.0/8
```

这些目标和普通 `allow_out` 的区别是：它们会带上 `L7_REQUIRED` 标记。

### 4. CubeVS map 写入

Cubelet 内置 network runtime 最终把不同来源写入不同 map：

| 来源 | 写入位置 | 是否带 `L7_REQUIRED` | 作用 |
| --- | --- | --- | --- |
| `allow_out` IPv4/CIDR | `allow_out_v3[ifindex]` | 否 | 允许直接 L3/L4 出网。 |
| `allow_out` 限定端口的 IP（`ip:port:proto`、`ip:icmp`） | `allow_out_v3[ifindex]` 中的 `(ip, port, proto)/56` 精确行 | 否 | 只放行该端口和协议，走普通 NAT。 |
| `allow_out` 限定端口的域名 | `dns_allow[ifindex]` 中的跟踪条目；学习到的 IP 写成 `(ip, port, proto)/56` 行 | 否 | 跟踪匹配的 DNS A 查询，只对学习到的 IP 放行该端口和协议。与普通域名一样需要 deny-all 兜底。 |
| `allow_out` 域名 | `dns_allow[ifindex]` | 否 | 跟踪匹配的 DNS A 查询，并把响应中的 A 记录临时学习到 `allow_out_v3`。要求同时设置 `allow_internet_access=false` 或显式 `deny_out=["0.0.0.0/0"]`，避免未学习 IP 被默认放行。 |
| `rules[].match.host/sni` IPv4/CIDR | `allow_out_v3[ifindex]` 中的 `(ip, port, TCP)/56` 行 | 是 | 放行到规则端口（默认 80/443）的 TCP，并让它进入 CubeEgress。 |
| `rules[].match.host/sni` 域名 | `dns_allow[ifindex]` | 是 | 跟踪匹配的 DNS A 查询并学习带 L7 标记的 IP；它本身不会影响无关 DNS 名称。 |
| `deny_out` | `deny_out[ifindex]` | 不适用 | 拒绝匹配目的 IP/CIDR 的流量，除非先命中 allow。 |
| 内置内部网段 | `deny_out[ifindex]` | 不适用 | 防止访问 Cube 内部基础设施。 |
| `allow_internet_access=false` | `deny_out[ifindex]` | 不适用 | 写入 `0.0.0.0/0` deny-all。 |

如果同一个 IP/CIDR 既来自普通 `allow_out`，又来自 L7 规则，CubeVS 会保留 `L7_REQUIRED` 标记。静态 `allow_out` 条目不过期；DNS 学习出的条目带 `expires_at_ns`，会按 TTL 过期。

## 更新运行中沙箱的策略

`PUT /sandboxes/{sandboxID}/network` 用于替换正在运行的沙箱的出站策略。请求体就是创建时那个 `network` 对象，且语义是**整体替换而不是增量打补丁**：没传的字段会被清空。

```bash
curl -X PUT "$CUBE_API/sandboxes/$SANDBOX_ID/network" \
  -H 'Content-Type: application/json' \
  -d '{"allowInternetAccess": false, "allowOut": ["api.example.com"], "denyOut": ["0.0.0.0/0"]}'
```

::: warning 省略 `allowInternetAccess` 会恢复公网访问
「没传就清空」这条规则作用在这个开关上时比其他字段更容易踩到：清空意味着回到「未显式设置」，而它的默认值是允许出网，于是 `0.0.0.0/0` 的 deny-all 会被撤掉。也就是说，一个创建时带 `allow_internet_access=false` 的沙箱，只要有一次更新没有重新写上这个字段，就会重新能访问公网 —— 即使这次更新本来只想改 `allowOut`。（内置的内部网段保护仍然生效，恢复的只是公网出网。）

这里没有更省事的写法：`denyOut` 同样是没传就清空，所以改用显式的 `"denyOut": ["0.0.0.0/0"]` 也一样得每次都带上。要让沙箱保持隔离，每次更新都必须发送完整的期望策略，其中包括 `"allowInternetAccess": false`。
:::

注意这里策略字段在**顶层**，而不是像创建沙箱那样嵌在 `network` 里。这是为了和 E2B 的更新接口一致，让按任一 SDK 写的客户端都能命中同一个线上格式；E2B 自己的创建接口和我们一样是嵌套的，所以这处不一致来自上游而非我们。`allowPublicTraffic` 和 `maskRequestHost` 是 CubeSandbox 扩展，E2B 的更新 schema 里没有。

`rules` 两种形状都接受：CubeEgress 的规则数组，或 E2B 的 `{host: [{transform: {headers: {...}}}]}` 映射。数组是规范形式，因为 E2B 的映射表达不了拒绝判决、审计级别，以及除 host 之外的任何匹配条件 —— 把我们的规则塞成那个形状会静默丢掉它们。E2B 的映射会被转换成等价的放行加注入规则，命名为 `e2b-transform-<host>`。

各 SDK 分别暴露为 `sandbox.update_network(...)`（Python）、`sandbox.updateNetwork(...)`（Node）和 `sandbox.UpdateNetwork(...)`（Go），三者都把整份策略作为**一个对象**传入、`allow_internet_access` 包含在其中 —— 和 E2B 的 `update_network` 形状一致。

### 已经建立的连接会怎样

和单纯重写 map 不同，更新也会作用到已有流量。每个沙箱带一个策略代际（`mvm_meta.policy_version`），在 CubeEgress 和 CubeVS map 都写入新策略之后才递增。每条 session 会缓存自己被放行时的代际，因此每次更新后，存量流的下一个包会被重新判定一次，且只判定一次：

- **仍然放行且判决不变** —— session 被重新盖上新代际后照常继续。这是常见情况，每条流每次更新只多付一次策略查表。
- **不再放行，或判决发生变化**（例如某个 host 在普通 SNAT 和 L7 代理之间切换）—— session 立即作废：出入两个方向的连接跟踪记录都被删掉，因此回包不再投递，该 4 元组也立刻空出来可供重连。TCP 会收到 RST，与这里对其他所有不可达 TCP 报文的处理方式一致，让 guest 立即失败而不是卡在重传上；UDP 和 ICMP 没有可 reset 的东西，直接丢弃。

判决发生变化时选择作废而不是迁移这条流，是因为 SNAT 路径和 L7 路径对回包元组、以及由谁来终结这条 TCP 连接这两件事的理解并不一致。随后的重连会像任何新流一样按新策略判定。

重判是由流量驱动的，不是主动推送的：一条空闲的存量连接要等沙箱下一次在它上面发包时才会被判定。因此一条打开但一直不说话的连接会留在 session 表里，直到它再次发包或按正常超时被回收。

有两点需要提前规划：

- **删掉一个域名会收回它教过的地址。** 更新生效时这些 IP 离开 allow map，除非另一个仍生效的名字还持有同一地址。这只在同时有 deny-all 或其它拒绝规则时才会阻断流量；默认放行时，删掉学习行并不会拒绝这个 IP。
- **快照丢失后接管的行是例外。** 它们从现网 map 抄回，没有 QName，之后撤销域名不会删掉它们，会留到各自的到期时间。接管时把到期时间截到 24 小时，因为旧的内核学习器只限制了 TTL 下限，map 里的行可能带很长的过期时间。
- **更新在多个平面之间不是事务性的。** 先更新 CubeEgress，再更新 CubeVS，最后才写持久化状态，因此中途失败时沙箱所处的状态不会比「新旧策略的并集」更宽松。重放同一个请求即可收敛；Cubelet 重启后会重新应用最后一次成功持久化的策略。

## `from_cube` 如何判断和转发

`from_cube` 是挂在沙箱 TAP ingress 上的 TC eBPF 程序。每个沙箱发出的包都会先进入这里。处理顺序可以理解为下面几个阶段。

```mermaid
flowchart TD
    A[Packet from sandbox TAP] --> B{IPv4?}
    B -->|No, ARP| C[ARP proxy reply]
    B -->|No, other| X[Drop]
    B -->|Yes| D[Lookup sandbox metadata]
    D --> E{Destination is sandbox gateway?}
    E -->|Yes| F[Internal cube-dev path]
    E -->|No| G{Local port-mapping reply?}
    G -->|Yes| H[SNAT to host mapped port and redirect]
    G -->|No| GP{Platform global policy}
    GP -->|Denied| J[TCP RST / Drop non-TCP]
    GP -->|Allowed| I[Sandbox allow_out_v3 then deny_out]
    I -->|Denied TCP| J
    I -->|Denied non-TCP| K[Drop]
    I -->|Allowed| L{TCP + L7_REQUIRED?}
    L -->|Yes| M[Redirect original packet to cube-dev ingress]
    L -->|No| N{UDP DNS query?}
    N -->|Yes| O[DNS allow-list check]
    O --> P[UDP NAT]
    N -->|No| Q[TCP/UDP/ICMP NAT]
    P --> R[Redirect host NIC]
    Q --> R
```

### 1. 非 IPv4 和 ARP

CubeVS 主要处理 IPv4 出网。ARP 请求会由 eBPF 直接构造 ARP reply，使沙箱认为网关存在。其他非 IPv4 包和 IPv4 分片包会被丢弃。

### 2. 访问沙箱网关 / cube-dev

如果目的地址是沙箱网关 `169.254.68.5`，这是内部到 `cube-dev` 的路径，不按普通公网出站策略处理。当前逻辑只允许：

- ICMP echo（ping）。
- TCP 非 SYN 包。

TCP SYN 和其他协议会被丢弃。允许的内部包会被 DNAT 到 `cubegw0_ip`，再重定向到 `cube-dev`。

### 3. 本地端口映射回包路径

对来自已映射沙箱监听端口的 TCP 流量，`from_cube` 仅在存在对应活跃入站端口映射会话时执行端口 SNAT 并重定向到宿主机网卡。会话消失之后（包括超时回收），后续回包会被丢弃。

### 4. 出站网络策略

普通外部流量会先校验平台全局策略（`global_allow_out` → `global_deny_out`）。被全局拒绝的流量会立即拦截（TCP 返回 RST 并清理会话，非 TCP 直接丢弃）。

通过平台全局策略的流量进入沙箱级判断：

1. 用 `(目的 IP, 目的端口, 协议)` 在 `allow_out_v3[ifindex]` 中做 LPM 查找，最长匹配优先：先是 `(ip, port, proto)/56` 精确行（L7 端口或限定端口的条目），然后是旧版本写入的 `(ip, port)/48` L7 行，最后是 `ip/32` 或网段行。
   - 命中且未过期：允许。
   - 如果 value 中有 `NET_POLICY_FLAG_L7_REQUIRED`，该 TCP 连接会进代理。
   - 限定端口的行只放行它的端口和协议；到该主机的其他端口和协议继续走下面的判断。
   - L7 条目只放行 TCP。到同一 IP 的 UDP 和 ICMP，只有在普通 `allow_out` 条目（IP、CIDR 或域名）也覆盖该 IP 时才放行，否则继续走下面的 `deny_out` 判断。
2. 未命中 allow 时，用目的 IP 在 `deny_out[ifindex]` 中做 LPM 查找。
   - 命中：拒绝。
3. allow/deny 都没命中：默认允许。

对于被拒绝的包：

- TCP：CubeVS 会尽量原地构造一个 TCP RST 回给沙箱，所以用户态通常看到的是 `Connection refused` 或连接立即失败，而不是长时间 timeout。
- UDP/ICMP：直接丢弃。

::: tip TCP 非 SYN 无 session 的处理
对 TCP 出站 NAT 来说，只有 `SYN && !ACK && !FIN && !RST` 的首包才能创建新 session。后续 TCP 包必须能在 `egress_sessions` 中查到已有 session。若沙箱发出一个非 SYN 的 TCP 包但没有 session，CubeVS 会返回 TCP RST，而不是为它新建连接。

这个逻辑发生在 `from_cube` 方向。`from_world` 方向只对已有 `ingress_sessions` 做回包反向 NAT，没有命中的包通常放行给内核继续处理，而不是执行出站策略拒绝。
:::

### 5. L7 代理路径

当一个 TCP 包满足下面条件时，CubeVS 不会做普通 SNAT 出网，而是把原始包重定向到 `cube-dev` ingress：

- 命中了 `allow_out_v3` 中的行。
- 命中的 value 带 `L7_REQUIRED` 标记。
- 目的端口是规则的 TCP 端口之一（默认 `80` / `443`）。

随后宿主机 TPROXY 规则会按 `iif cube-dev + dport 80/443` 匹配，把连接交给 CubeEgress。CubeEgress 再根据完整 `rules` 判断 `scheme`、`sni`、`host`、`method`、`path`、`action`、`audit`、`inject`。

### 6. 普通 NAT/session 路径

不需要 L7 的 TCP/UDP/ICMP 会走 CubeVS NAT/session：

- TCP：只有 SYN 首包创建 session；后续包更新 TCP conntrack 状态。
- UDP：首个出站包创建 `UNREPLIED` session，收到回包后进入 `REPLIED`。
- ICMP：只处理 Echo Request，identifier 用作类似端口的 session key。

SNAT 会把沙箱内部源地址 `169.254.68.6` 改写为宿主机可路由的 SNAT IP，并分配动态源端口，然后重定向到宿主机网卡。

## DNS 域名 allow-list 和学习

域名策略是这套机制里最容易误解的部分。CubeVS 并不是直接“允许域名”，因为真实数据包只有目的 IP。它的做法是：**跟踪已配置域名的 DNS A 查询，再把匹配响应中的 A 记录学习成临时 IP allow 条目**。没有配置的域名不会在 DNS 阶段被拦截；它们只是不会创建学习到的 IP allow 条目。

### DNS allow map 的结构

每个沙箱有一个 `dns_allow[ifindex]` inner map。它是 LPM trie，key 是反转后的域名：

| 配置 | 反转 key 思路 | 匹配语义 |
| --- | --- | --- |
| `example.com` | `moc.elpmaxe\0` | 精确匹配 `example.com`。 |
| `*.example.com` | `moc.elpmaxe.` | 匹配子域，例如 `api.example.com`，不匹配 `example.com`。 |

`dns_allow` 只存域名规则和规则自身的标记，例如 `L7_REQUIRED`；只有限定端口条目的域名会写一条只用于跟踪的条目，带 `NET_POLICY_FLAG_PORT_RULE` 标记（学习器从自己的索引读取该域名的端口，不从这个 map 读取）。沙箱级 DNS policy mode 存放在 `ifindex_to_mvmmeta[].dns_policy_flags` 中：

| 模式 | 域名来源 | 查询行为 | 学习行为 |
| --- | --- | --- | --- |
| Off | `allow_out` 和 L7 rules 都没有域名 | DNS 按普通 UDP 出站。 | 不进行 DNS 响应学习。 |
| Track | 至少有一个 `allow_out` 域名（含限定端口的域名）或 L7 rules 域名 | 所有域名都放行；只跟踪命中的已配置域名。 | 命中的 A 记录会学习到 `allow_out_v3`，并保留 L7 标记。 |

`allow_out` 域名和 L7 rule 域名都会开启 DNS 学习。两者都不会把 DNS 本身变成 allow-list，CubeVS 也不再为未命中的域名返回合成 NXDOMAIN。

### DNS 查询阶段

当沙箱发出 UDP/53 查询时，`from_cube` 会尝试解析 DNS payload：

1. 只处理标准、格式正确的 IN A 查询。
2. 解析 QNAME，转成小写，再反转成 LPM trie key。
3. 如果模式为 Off，走普通 UDP NAT。
4. CubeVS 用反转后的 QNAME 匹配域名规则。
5. 如果域名未命中，查询正常走 UDP NAT，但不会创建 pending learning entry。
6. 如果域名匹配，CubeVS 会在 `dns_query_track` 写入一个 pending query，key 包含：
   - sandbox ifindex
   - DNS server IP
   - UDP 源端口
   - DNS ID
   - QNAME hash
7. pending query 的生命周期是 `10` 秒。
8. 查询本身继续走 UDP NAT 发往真实 DNS server。

因此，无关域名的 DNS 解析在普通 UDP 出网可用时仍会成功。在严格域名 allow-list 配置下，无关目标的失败点在后续 IP 连接阶段：由于没有 DNS 学习出的 allow 条目，目的 IP 会被 deny-all 兜底拒绝。

### DNS 响应阶段

DNS 响应从外部回来时，先进入宿主机网卡上的 `from_world`：

1. `from_world` 通过 `ingress_sessions` 找到对应 UDP session。
2. 如果这是 DNS server 端口 `53` 的响应，会先调用 DNS 响应学习逻辑。
3. 只有 `ifindex_to_mvmmeta[].dns_policy_flags` 带 learning flag 时才执行学习，并且响应必须匹配之前 `dns_query_track` 中的 pending query。
4. 只有正向的 IPv4 A 应答可以学习。AAAA / IPv6 不会写入 `allow_out_v3`。
5. 数据面在反向 NAT 之后给应答分类：
   - 对不上已跟踪的查询：转发给沙箱。
   - 跟踪过，但没有可缓存的地址（NXDOMAIN、NODATA、其它非成功 rcode，或 TC=1）：转发给沙箱。客户机必须看到否定结果，也必须看到截断位，解析器才能回退到 TCP。
   - 跟踪过且可以学习：不转发，把帧交给 Cubelet。
6. Cubelet 解析应答，把学到的 IP 按命中规则展开后写入 `allow_out_v3[ifindex]`，`expires_at_ns` 取自 DNS TTL：普通域名写一条 `ip/32` 行，每个 L7 端口写一条带 `L7_REQUIRED` 的 `(ip, port, TCP)/56` 行，每条限定端口的条目写一条 `(ip, port, proto)/56` 行。然后把帧注入沙箱 TAP。注入之前，沙箱看不到这条应答。
7. 应答被分类时，pending query 会被删除。

如果同一个 IP 已经是静态 `allow_out`，DNS 学习不会把它变成会过期的临时条目；静态条目会保持不过期，同时合并 flags。

::: warning Cubelet 是受控域名 DNS 的硬依赖
受控域名是命中 `dns_allow` 规则的名字：`allow_out` 里的域名、L7 的 `host` 或 `sni`、`*.suffix` 通配，以及 `*` 兜底。这类名字上可以学习的正向应答会从内核路径上拿掉，只有 Cubelet 写入 allow 条目并把帧注入回 TAP。

Cubelet 停机期间，这些应答会被丢弃，受控域名的 DNS 失败。装了 `*` 兜底时，所有名字都是受控域名。没有命中任何规则的名字不会被跟踪，DNS 仍走普通 UDP 转发。NXDOMAIN、NODATA、其它非成功应答和截断应答仍由数据面转发。静态 IP/CIDR 规则和已经学到的地址留在内核 map 里，发往这些地址的流量会持续到学习条目的 TTL 到期。受控域名的新解析要等 Cubelet 重新运行才会成功。
:::

### DNS 回收

Cubelet 内置 network runtime / CubeVS 用户态侧有 reaper 定期扫描：

- `allow_out_v3`：删除已经过期的 DNS-learned 临时条目。
- `dns_query_track`：删除超过 `10` 秒仍未收到响应的 pending query。

因此，如果域名 DNS TTL 很短，对应 IP allow 也会较快过期；下一次访问前需要再次 DNS 查询并学习。

::: warning 当前只学习 IPv4 A 记录
动态域名授权路径当前只学习 IPv4 A 记录。IPv6 / AAAA 响应不会进入 `allow_out_v3`，`deny_out` 也仍然是 IPv4/IP-CIDR 策略。
:::

## 哪些流量会进入 CubeEgress

CubeEgress 并不会看到所有出站包。进入 CubeEgress 必须同时满足“网络目标来自 L7 规则”和“端口是 HTTP/HTTPS 透明代理端口”。

| 流量 | 是否进入 CubeEgress | 原因 |
| --- | --- | --- |
| TCP 目的端口 `80`，目的 IP 命中带 `L7_REQUIRED` 的 `allow_out_v3` | 是 | HTTP 需要由 CubeEgress 执行完整 `rules`。 |
| TCP 目的端口 `443`，目的 IP 命中带 `L7_REQUIRED` 的 `allow_out_v3` | 是 | HTTPS 需要由 CubeEgress 根据 SNI/Host 等执行规则。 |
| 到 `rules[].match.port` 自定义端口的 TCP，且该 `(ip, port)` 有 L7 行 | 是 | 同上，按规则的端口和 scheme 处理。 |
| 命中限定端口 `allow_out` 条目（例如 `ip:993:tcp`）的任何流量 | 否 | 普通 L3/L4 透传并做 NAT。 |
| TCP `80/443`，但目的 IP 只来自普通 `allow_out`，没有 L7 标记 | 否 | 只做 L3/L4 放行和 NAT。 |
| TCP 非 `80/443`，即使命中 L7 目标 | 否 | CubeEgress 是 HTTP/HTTPS 透明代理，目前只接管 80/443。 |
| UDP/53 DNS 查询 | 否 | 由 CubeVS DNS 学习逻辑处理。 |
| UDP、ICMP、其他 TCP 端口 | 否 | 走 CubeVS NAT/session。 |
| 到只由 L7 规则放行的 IP 的 UDP/ICMP | 否 | L7 规则只放行 TCP。这类流量按普通 `allow_out`/`deny_out` 判定，在 `allow_internet_access=False` 下，除非普通 `allow_out` 也覆盖该 IP，否则被拒绝。 |
| 命中 `deny_out` 且没有先命中 allow 的流量 | 否 | 在 CubeVS 侧拒绝。 |
| `from_world` 回包 | 否 | 回包方向按 session 做反向 NAT，不做 L7 代理入口判断。 |

::: warning 策略变更：L7 规则只放行 TCP
CubeEgress 是 TCP 透明代理，因此 L7 规则（`rules[].match.host/sni`，包括 DNS 学习到的主机和 `*` catch-all）现在只放行 TCP。此前的版本还会放行到该规则 IP 和端口的 UDP 与 ICMP，且这些流量不经过 CubeEgress，例如 UDP/443 上的 QUIC/HTTP3。

- 在 `allow_internet_access=False` 下，到只由 L7 规则放行的主机的 UDP 和 ICMP 现在会被拒绝。HTTP/3 客户端会回退到 TCP，照常经过 CubeEgress。
- 如果仍需要到这类主机的 UDP 或 ICMP，把它同时写进普通 `allow_out`。这样规则的 TCP 端口仍走 L7 代理，其他端口和协议走普通 SNAT。
- 升级后，Cubelet 在第一次收敛某个运行中沙箱的策略时，会把它已有的 L7 条目改写为只放行 TCP 的形式，通常发生在 Cubelet 重启后不久。改写后不再放行的 UDP 和 ICMP 会话会在此时被作废。
- 对于升级前就在运行的沙箱，在 Cubelet 为其重新挂载新版网络过滤程序之前，其 L7 流量（经 CubeEgress 的 HTTP/HTTPS）可能短暂中断，挂载完成后恢复。新建的沙箱不受影响。
:::

举例：

```python
rules = [
    Rule(
        name="allow_api",
        match=Match(scheme="https", sni="api.example.com", host="api.example.com"),
        action=Action(allow=True),
    )
]
```

这条规则会让 `api.example.com` 被写入 `dns_allow`，并带上 `L7_REQUIRED`。沙箱访问时流程是：

1. 沙箱查询 `api.example.com` 的 A 记录。
2. CubeVS 允许 DNS 查询，并记录 pending query。
3. DNS 响应回来，CubeVS 学习 A 记录，例如 `203.0.113.10/32`，并打上 `L7_REQUIRED`。
4. 沙箱连接 `203.0.113.10:443`。
5. `from_cube` 命中带 L7 标记的 `allow_out_v3` 条目，重定向到 `cube-dev`。
6. TPROXY 把连接交给 CubeEgress。
7. CubeEgress 检查完整规则，决定 allow/deny/audit/inject。

## 常见配置示例

### 示例 1：完全禁止公网

适合纯离线代码执行、数据处理等场景：

```python
from cubesandbox import Sandbox

with Sandbox.create(
    template="tpl_xxx",
    allow_internet_access=False,
) as sb:
    result = sb.commands.run("curl -m 2 https://example.com")
    print(result.stderr)
```

效果：

- CubeVS 安装 `0.0.0.0/0` deny-all。
- 没有显式 `allow_out` 或 L7 目标时，普通外部访问都会被拒绝。
- TCP 通常快速收到 RST；UDP/ICMP 通常被 drop。

### 示例 2：只允许访问固定 IP/CIDR

适合只允许访问固定出口服务、内网服务或指定 DNS server 的场景：

```python
from cubesandbox import Sandbox

with Sandbox.create(
    template="tpl_xxx",
    allow_internet_access=False,
    network={
        "allow_out": [
            "1.1.1.1/32",
            "203.0.113.0/24",
        ],
    },
) as sb:
    sb.commands.run("curl http://1.1.1.1")
```

效果：

- `1.1.1.1/32` 和 `203.0.113.0/24` 写入 `allow_out_v3`。
- `0.0.0.0/0` 在 `deny_out` 中作为兜底拒绝。
- allow 优先级高于 deny，所以这两个目标仍然可访问。

### 示例 3：默认允许公网，但拒绝敏感地址段

适合保留一般公网访问，同时阻断元数据地址或敏感内网：

```python
from cubesandbox import Sandbox

with Sandbox.create(
    template="tpl_xxx",
    allow_internet_access=True,
    network={
        "deny_out": [
            "169.254.169.254/32",
            "10.0.0.0/8",
        ],
    },
) as sb:
    sb.commands.run("curl https://example.com")
```

效果：

- 未命中 deny 的公网目标默认允许。
- 命中 `deny_out` 的目标被拒绝。
- 如果某个目标同时也被 `allow_out` 放行，则 allow 优先。

### 示例 4：只允许访问指定域名

适合“只允许访问某几个域名，但不做 HTTP 请求级检查”的场景：

```python
from cubesandbox import Sandbox

with Sandbox.create(
    template="tpl_xxx",
    allow_internet_access=False,
    network={
        "allow_out": [
            "api.github.com",
            "*.example.com",
        ],
    },
) as sb:
    sb.commands.run("curl https://api.github.com")
```

效果：

- `api.github.com` 和 `*.example.com` 写入 `dns_allow`。
- 允许匹配域名的 DNS A 查询。
- DNS 响应中的 A 记录临时写入 `allow_out_v3`。
- 后续到这些 IP 的 TCP/443 直接 NAT 出网，不进入 CubeEgress，因为普通 `allow_out` 没有 L7 标记。

注意：如果应用跳过 DNS，直接访问域名当前解析出的 IP，而该 IP 尚未通过沙箱 DNS 查询被学习，严格 allow-list 下会被 deny-all 拒绝。

### 示例 5：使用 L7 规则限制 HTTP 方法和路径

适合只允许调用某个 API 的特定路径：

```python
from cubesandbox import Sandbox, Rule, Match, Action

rules = [
    Rule(
        name="allow_deepseek_chat",
        match=Match(
            scheme="https",
            sni="api.deepseek.com",
            host="api.deepseek.com",
            method=["POST"],
            path="/v1/*",
        ),
        action=Action(allow=True, audit="metadata"),
    ),
]

with Sandbox.create(
    template="tpl_xxx",
    allow_internet_access=False,
    network={"rules": rules},
) as sb:
    sb.commands.run("curl -s https://api.deepseek.com/v1/chat/completions")
```

效果：

- `api.deepseek.com` 从 `sni` / `host` 中被抽取为 L7 allow target。
- DNS A 记录学习到的 IP 带 `L7_REQUIRED`。
- TCP/443 进入 CubeEgress。
- CubeEgress 执行 `scheme`、`sni`、`host`、`method`、`path` 的完整匹配。

### 示例 6：L7 deny 返回请求级 403

如果希望对某类 HTTP/HTTPS 请求返回明确的请求级拒绝，而不是网络层 drop，可以写 deny 规则：

```python
from cubesandbox import Sandbox, Rule, Match, Action

rules = [
    Rule(
        name="deny_example_subdomains",
        match=Match(scheme="https", sni="*.example.net"),
        action=Action(allow=False, audit="metadata"),
    ),
]

with Sandbox.create(
    template="tpl_xxx",
    allow_internet_access=False,
    network={"rules": rules},
) as sb:
    sb.commands.run("curl -i https://api.example.net")
```

效果：

- 虽然 `action.allow=False`，但 `*.example.net` 仍会作为 L7 target 下发给 CubeVS。
- 这样 TCP/443 能进入 CubeEgress。
- CubeEgress 匹配 deny 规则后返回请求级 403，并记录审计信息。

如果不把目标送入 CubeEgress，底层网络策略只能 drop/RST，无法产生 HTTP 403。

### 示例 7：混合 L3 allow 和 L7 rules

```python
from cubesandbox import Sandbox, Rule, Match, Action

rules = [
    Rule(
        name="allow_payment_api",
        match=Match(
            scheme="https",
            sni="pay.example.com",
            host="pay.example.com",
            method=["POST"],
            path="/api/payments/*",
        ),
        action=Action(allow=True, audit="full"),
    ),
]

with Sandbox.create(
    template="tpl_xxx",
    allow_internet_access=False,
    network={
        "allow_out": [
            "1.1.1.1/32",        # e.g. DNS resolver or fixed service
            "downloads.example.com",
        ],
        "deny_out": ["203.0.113.0/24"],
        "rules": rules,
    },
) as sb:
    sb.commands.run("curl https://pay.example.com/api/payments/create")
```

效果：

- `1.1.1.1/32` 静态放行，不进 CubeEgress。
- `downloads.example.com` 通过 DNS 学习后放行，不进 CubeEgress。
- `pay.example.com` 通过 DNS 学习后带 `L7_REQUIRED`，TCP/443 进 CubeEgress。
- `203.0.113.0/24` 会被拒绝，除非某个具体 IP 同时先命中了 allow。

## 行为速查表

| 配置 | 目标 | 结果 |
| --- | --- | --- |
| `allow_internet_access=True`，无 `allow_out`/`deny_out`/`rules` | 普通公网 IP | 默认允许，走 NAT。 |
| `allow_internet_access=False`，无 allow | 任意公网 IP | 被 `0.0.0.0/0` 拒绝。TCP RST，非 TCP drop。 |
| `allow_internet_access=False` + `allow_out=["1.1.1.1"]` | `1.1.1.1` | 允许，走 NAT。 |
| `allow_internet_access=False` + `allow_out=["api.example.com"]` | 先 DNS，再访问学习到的 IP | DNS A 响应学习后允许，走 NAT。 |
| `allow_internet_access=False` + `allow_out=["203.0.113.10:993:tcp"]` | `203.0.113.10` | 只放行 TCP 993，走 NAT。其他端口、UDP 和 ICMP 被拒绝。 |
| `allow_internet_access=False` + `allow_out=["imap.example.com:993:tcp"]` | 先 DNS，再访问学习到的 IP | DNS A 响应学习后，只放行到该 IP 的 TCP 993。 |
| `allow_out=["api.example.com:443:tcp"]` + 针对 `api.example.com` 443 的 `rules` | - | 拒绝：透传会绕过 CubeEgress。 |
| `allow_internet_access=False` + `rules` 中有 `sni="api.example.com"` | `api.example.com:443` | DNS 学习出的 IP 带 L7 标记，TCP/443 进入 CubeEgress。 |
| `allow_internet_access=False` + `rules` 中有 `sni="api.example.com"` | `api.example.com` 的 UDP/443（QUIC）或 ICMP | 拒绝：L7 规则只放行 TCP。需要时把 `api.example.com` 加进普通 `allow_out`。 |
| `rules` 只写 `path="/v1/*"`，没有 `host`/`sni` | 严格 allow-list | 可能到不了 CubeEgress，因为 CubeVS 没有网络目标可放行。 |
| `deny_out=["203.0.113.0/24"]` | `203.0.113.10` | 若未先命中 allow，则拒绝。 |
| `allow_out=["203.0.113.10"]` + `deny_out=["203.0.113.0/24"]` | `203.0.113.10` | allow 优先，允许。 |
| `allow_out=["*.example.com"]` | `example.com` | 不匹配。 |
| `allow_out=["*.example.com"]` | `api.example.com` | 匹配。 |

## 观测与排障

### 查看 CubeVS map

`cubevsmapdump` 是宿主机侧查看 CubeVS 业务 map 的工具。发布/安装包会把它安装到正常命令路径中，部署节点上直接使用即可：

```bash
sudo cubevsmapdump --list-maps
sudo cubevsmapdump --map global_allow_out,global_deny_out
sudo cubevsmapdump --map dns_allow_v2,dns_query_track,allow_out_v3,deny_out
sudo cubevsmapdump --ifindex tapxxx --map dns_allow_v2,allow_out_v3,deny_out
```

常用字段：

| 字段 | 含义 |
| --- | --- |
| `global_allow_out` | 节点级平台全局白名单（`global-egress.json` 中的 `spec.allow_out` + 自动展开的 `default_dns_servers` + `operator_allow_out`），仅豁免 `global_deny_out`。 |
| `global_deny_out` | 节点级平台全局黑名单（`global-egress.json` 中的 `spec.deny_out` + `auto_deny_node_local=true` 时追加的节点本地网段），在沙箱策略前逐包校验。 |
| `ifindex_to_mvmmeta[].dns_policy_flags` | 沙箱级 DNS policy mode 的原始 flags。 |
| `ifindex_to_mvmmeta[].dns_learning_enabled` | 表示当前沙箱是否启用 DNS 响应学习。 |
| `dns_allow_v2[].rules[].domain` | 当前沙箱安装的域名策略规则。 |
| `dns_allow_v2[].rules[].l7_required` | 这个域名学习出的 IP 后续是否需要进入 CubeEgress。 |
| `dns_allow_v2[].rules[].port_rule` | 该条目只为限定端口的域名条目跟踪 DNS，本身不放行任何流量。 |
| `dns_allow_v2[].enabled` / `learning_enabled` / `flags` | 兼容展示字段，数据来自 `ifindex_to_mvmmeta`，不是 `dns_allow` 中存储的条目。 |
| `dns_query_track` | 当前正在等待响应的 DNS 查询，通常生命周期很短。 |
| `allow_out_v3[].entries[].expires_at_ns` / `expires_in` | `0` 或空表示静态 allow；非零表示 DNS 学习出的临时条目。 |
| `allow_out_v3[].entries[].cidr` | 行的键：精确行（L7 端口或限定端口的条目）为 `ip/56:port:proto`，旧版 L7 行为 `ip/48:port`，其余为 IP/CIDR。 |
| `allow_out_v3[].entries[].l7_required` | 命中该行的 TCP 流量是否进入 CubeEgress。 |
| `deny_out` | 当前沙箱的 deny CIDR，包括用户配置、内置内部网段或 deny-all。 |

### 查看服务状态

```bash
sudo systemctl status cube-sandbox-cubelet.service
sudo systemctl status cube-sandbox-cube-egress.service
sudo systemctl restart cube-sandbox-compute.target
```

## 平台全局出网策略

平台管理员无需重启 Cubelet，即可通过 `cubeopscli cluster global-egress` 或 CubeOps API（`/api/v1/cluster/network/global-egress-policy`）动态调整全集群的 `global_allow_out` 与 `global_deny_out`：

```bash
# 查看当前策略、revision 与各节点收敛状态
cubeopscli cluster global-egress get

# 通过 PUT 替换 allow_out 豁免列表（可带 --revision 做乐观并发控制）
cubeopscli cluster global-egress set --allow 10.96.0.10:53:udp --allow 10.96.0.10:53:tcp --allow 10.20.0.5:443:tcp --revision 1

# 从 JSON 或 YAML 文件整份更新策略
cubeopscli cluster global-egress set --file policy.yaml --revision 2

# 临时关闭或重新开启全局出网拦截（保留已配置规则，关闭时清空节点侧 BPF map）
cubeopscli cluster global-egress set --enabled=false --revision 3
cubeopscli cluster global-egress set --enabled=true --revision 4
```

使用说明：

- **新装默认关闭，先配规则再开启**：数据库为空时 CubeOps 仅初始化一次默认策略（`enabled` 默认 `false`，可通过 `CUBE_OPS_GLOBAL_EGRESS_ENABLED` / `cubeNode.network.globalEgressPolicy.enabled` 控制；同时预置 14 条 RFC 6890 非公网 `deny_out`、`auto_allow_default_dns: true`、`auto_deny_node_local: true`）。建议安装完成后先通过 `cubeopscli cluster global-egress set` 配好所需的 `allow_out`/`deny_out` 规则，再执行 `--enabled=true` 开启拦截。
- **纯 Pull 收敛**：OpsAgent 默认每 `10s`（`global_egress_reconcile_interval`）从 CubeOps 的 `GET /internal/v1/cluster/network/global-egress-policy` 拉取集群策略并原子写入 `dynamicconf/global-egress.json`；Cubelet 每 `5s` 定时重载该文件热更新 CubeVS eBPF map，并在心跳中上报 `applied_revision` / `last_error`（通过 `/api/v1/nodes` 暴露，并由 `cubeopscli cluster global-egress get` 按需汇总收敛状态）。
- **整份替换 PUT 与乐观锁**：`GET` 返回带版本号的完整策略，`PUT` 整份替换策略并要求传入 `revision`（版本冲突返回 `409 Conflict`）；`cubeopscli cluster global-egress set` 在使用行内参数时会在客户端自动完成读取-修改-写回。
- **显式 `enabled` 开关**：将 `enabled` 设为 `false` 会同时清空 `global_allow_out` 和 `global_deny_out` 两张 BPF map，同时保留数据库与策略文件中的规则，便于灰度切换或紧急回滚。
- **自动放行项**：平台默认 DNS（开启 `auto_allow_default_dns` 时自动放行 53 端口 TCP/UDP）和 `operator_allow_out`（现同时支持 IPv4 CIDR 与 `<ip>:<port>:tcp|udp`、`<ip>:icmp`）会自动加入 `global_allow_out`。
- **两层叠加语义**：`global_allow_out` 仅豁免 `global_deny_out`，沙箱自身的 `allow_out` / `deny_out` 仍然生效；`global_allow_out` 不允许配置 `0.0.0.0/0`。
- **升级与降级提示**：从旧版本升级时初始策略默认 `enabled: false`，不会影响存量私网/VPC 业务；节点 `common.operator_allow_out` 中原有的 `0.0.0.0/0` 或超大规模条目在关闭状态下也不会阻塞 Cubelet 启动，但在开启全局策略前需清理为符合全局白名单约束的配置（不含 `0.0.0.0/0` 且展开后 `<= 4096` 条）。回退到旧版本 Cubelet 前，需先移除 `common.operator_allow_out` 中的端口级条目（旧版仅支持纯 IPv4 CIDR）。
- **新节点冷启动与首次同步窗口**：全新扩容的计算节点在首次启动时本地尚无 `dynamicconf/global-egress.json`，Cubelet 会先以 `enabled: false`（`revision: 0`、两张全局 BPF map 为空）初始化，避免启动阶段强依赖控制面可达性。随后在 OpsAgent 完成首次拉取（默认 `10s` 周期）且 Cubelet 完成对账（默认 `5s` 周期）后自动收敛生效（控制面正常时通常在 15s 内；若 CubeOps 暂不可达则窗口相应延长）。首次同步完成后，规则会立即作用于新建与存量连接，且此后若本地文件在运行时丢失或损坏，节点将保留最后一次生效的 BPF map 并通过心跳上报 `last_error`。若在已开启全局拦截的集群中要求新扩容节点零窗口期，建议先保持新节点隔离/不调度，待 `cubeopscli cluster global-egress get` 显示其达到 `synced` 后再放开调度（或在启动 Cubelet 前预置 `dynamicconf/global-egress.json`）。
- **HostPort 严格有状态连接跟踪**：为修复沙箱利用映射监听端口构造非 SYN 包绕过出网策略（同时影响沙箱级与全局出网策略）的漏洞，CubeVS 现对 HostPort 连接强制启用严格有状态跟踪，**即使全局出网策略关闭（`enabled: false`）也保持生效**。仅入向客户端 `SYN` 可建立 `PORT_MAPPING_PACKET` 会话；若空闲连接超过 3 小时 `tcpCTEstablished` conntrack 超时被 reaper 回收（与普通 SNAT 出网连接一致），后续非 SYN 包将不再无状态重建会话，而是入向回 RST、出向直接丢弃。若业务存在可能连续静默超过 3 小时的 HostPort TCP 长连接，请开启间隔小于 3 小时的 TCP keepalive。

### 运维操作指南

#### 1. 完整 `policy.yaml` 示例与字段说明

使用 `cubeopscli cluster global-egress set --file policy.yaml` 时需提供完整字段：

```yaml
# policy.yaml — 供 `cubeopscli cluster global-egress set --file` 使用的完整策略示例
enabled: true                  # 默认 false（设为 false 会清空节点两张全局 BPF map，但保留已配置规则）
deny_out:                      # 默认 14 条 RFC 6890 非公网 IPv4 CIDR；管理员最多配 512 条
  - 0.0.0.0/8
  - 10.0.0.0/8
  - 100.64.0.0/10
  - 127.0.0.0/8
  - 169.254.0.0/16
  - 172.16.0.0/12
  - 192.0.0.0/24
  - 192.0.2.0/24
  - 192.168.0.0/16
  - 198.18.0.0/15
  - 198.51.100.0/24
  - 203.0.113.0/24
  - 224.0.0.0/4
  - 240.0.0.0/4
allow_out:                     # 默认 []；管理员最多配 512 条；不允许 0.0.0.0/0
  - 10.96.0.10:53:udp          # 端口级 UDP（<ipv4>[/32]:<port>:udp）
  - 10.96.0.10:53:tcp          # 端口级 TCP（<ipv4>[/32]:<port>:tcp）
  - 10.20.0.5:443:tcp          # 内网/VPC 服务放行
  - 10.20.0.5:icmp             # ICMP 放行（<ipv4>[/32]:icmp）
  - 10.200.0.0/24              # IPv4 CIDR 放行（掩码 1..32）
auto_allow_default_dns: true   # 默认 true（自动放行节点 default_dns_servers 的 53 端口 TCP/UDP）
auto_deny_node_local: true     # 默认 true（自动拒绝节点网卡 IP、cube-router NAT IP、沙箱/路由网段）
```

上限说明：`deny_out` 与 `allow_out` 管理员配置各上限 `512` 条；展开自动追加项（默认 DNS、`operator_allow_out`、节点本地网段）后，每张内核 LPM map 上限 `4096` 条。

::: warning `--allow` 与 `--deny` 是整表替换，不是追加
行内参数 `--allow` 和 `--deny` 会**整份替换**对应列表而不是追加——使用时请传入所有要保留的条目（或通过 `--file` 维护完整的 YAML/JSON 文件）。如需显式清空列表，请使用 `--clear-allow` 或 `--clear-deny`：

```bash
cubeopscli cluster global-egress set --clear-allow --revision 2
cubeopscli cluster global-egress set --clear-deny --revision 3
```
:::

#### 2. 三层策略的叠加关系与生效范围

| 策略层级 | 配置入口 | 优先级与作用范围 | 对存量沙箱的影响 |
| --- | --- | --- | --- |
| 节点级 `common.operator_allow_out` | `Cubelet/dynamicconf/conf.yaml`（或 Helm `cubeNode.operatorAllowOut`） | 全局策略开启时自动并入 `global_allow_out`，同时也合入沙箱 `allow_out` | `global_allow_out` 随 Cubelet 热重载立即生效；沙箱侧白名单作用于新建/更新的沙箱 |
| 平台全局策略（`global_allow_out` → `global_deny_out`） | CubeOps API / `cubeopscli cluster global-egress` | 每个数据包**最先**检查；`global_allow_out` 仅豁免 `global_deny_out`，不绕过沙箱 `deny_out` | **立即作用于全部运行中沙箱**（收紧黑名单后，命中规则的存量 TCP 连接会在下一个报文被立刻 RST 踢断） |
| 沙箱级策略（`allow_out_v3` → `deny_out`） | 创建沙箱 / 更新网络策略 API | 仅在通过平台全局策略后才评估，无法绕过 `global_deny_out` | 仅作用于当前沙箱 |

#### 3. 查看备份、更新、核对收敛与回滚流程

```bash
# 1. 查看当前策略、revision 与各节点收敛状态
cubeopscli cluster global-egress get

# 2. 变更前先备份当前 spec，可直接用于 --file 回滚
cubeopscli cluster global-egress get --json | jq '.spec' > backup-spec.json

# 3. 携带当前 revision 乐观锁下发新策略
cubeopscli cluster global-egress set --file policy.yaml --revision 1

# 4. 等待约 15s（OpsAgent 10s 拉取 + Cubelet 5s 对账）后核对各节点收敛状态
cubeopscli cluster global-egress get
```

`cubeopscli cluster global-egress get` 中节点状态含义：

- **`synced`**：节点上报的 `applied_revision` 与集群最新 revision 一致，且 `last_error` 为空。
- **`drifted`**：`applied_revision` 落后于集群最新 revision，或 `last_error` 非空（例如节点存在不兼容的 `operator_allow_out` 或本地策略文件缺失/损坏）。
- **`unknown`**：节点心跳尚未携带全局策略状态（例如尚未升级的旧版 Cubelet，或节点尚未完成首次同步）。

如需回滚，请使用**当前最新**的 `revision` 重新下发备份的 spec（或先快速关闭全局拦截）：

```bash
# 基于当前最新 revision（例如 2 -> 3）回滚到备份的 spec
cubeopscli cluster global-egress set --file backup-spec.json --revision 2

# 或临时关闭全局拦截（清空两张 BPF map，同时保留已配规则）
cubeopscli cluster global-egress set --enabled=false --revision 2
```

回滚与正向更新走完全相同的拉取对账链路（默认 OpsAgent `10s` 拉取 + Cubelet `5s` 对账），执行后同样通过 `cubeopscli cluster global-egress get` 确认所有节点收敛到新 revision 的 `synced`。

#### 4. 初始化配置与滚动升级检查清单

- Helm（`cubeNode.network.globalEgressPolicy.enabled`）与一键安装（`CUBE_OPS_GLOBAL_EGRESS_ENABLED`）**仅在数据库为空时初始化一次默认策略**。后续 Helm 升级或服务重启不会覆盖数据库中的已有策略，日常运维请统一通过 CubeOps / `cubeopscli` 管理。
- 从旧版本滚动升级建议步骤：
  1. 升级控制面与计算节点期间保持 `enabled: false`。
  2. 检查各计算节点 `dynamicconf/conf.yaml` 中的 `common.operator_allow_out`，移除不兼容的 `0.0.0.0/0` 或超限条目（确保 `operator_allow_out + 2 * default_dns_servers + 全局 allow_out <= 4096`）。
  3. 执行 `cubeopscli cluster global-egress get`，确认所有节点升级完成并达到 `synced`（无 `unknown` / `drifted`）。
  4. 通过 `cubeopscli cluster global-egress set` 配置所需内网豁免后，再执行 `--enabled=true` 开启全局拦截。
