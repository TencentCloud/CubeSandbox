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
    C -->|L7_REQUIRED TCP rule ports| E[cube-dev]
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

1. **平台全局黑名单（`global_deny_out`）**：在所有沙箱级规则之前生效：
   - 若该节点开启了全局黑名单（`common.global_egress_policy.deny_enabled: true`）且命中 `global_deny_out`，则直接拒绝——覆盖 `operator_allow_out`、沙箱 `allow_out` 及 CubeEgress L7 规则。只有未命中 `global_deny_out` 的流量才进入沙箱策略。
2. **沙箱级 `allow_out_v3`**：查找键是目的 IP、端口和协议，按最长前缀匹配（自动合入节点 `operator_allow_out`；当策略包含域名 `allow_out` 或 L7 域名规则（含 `*`）时，还会自动合入沙箱生效 IPv4 DNS 的 TCP/UDP 53）。命中则允许；如果条目带 `L7_REQUIRED` 标记，该 TCP 连接会被送入 CubeEgress。
3. **沙箱级 `deny_out`**：命中则拒绝。TCP 会尽量返回 RST，非 TCP 直接 drop。
4. **都不命中时默认允许**：除非 `allow_internet_access=false` 已经通过 `deny_out` 安装了 `0.0.0.0/0`。

::: warning 节点级 `operator_allow_out` 对离线沙箱同样生效；DNS 53 端口仅按域名规则按需开放
即使 `allow_internet_access=false`，Cubelet 仍会将节点本地 `common.operator_allow_out` 合入每个沙箱的 `allow_out_v3`（保留 CubeEgress L7 与 `global_deny_out` 优先级）。沙箱生效 IPv4 DNS（`<resolver>:53:udp` 和 `<resolver>:53:tcp`）**仅**在策略包含域名 `allow_out` 条目或 L7 域名规则（含 `*`）时自动写入；纯离线或纯 IP 沙箱不会自动开放 53 端口。需要严格离线隔离时请先核对[平台全局出网策略](#平台全局出网策略)。
:::

## 数量上限

在修改沙箱 eBPF map 之前，CubeVS 会统计由 `allow_out`、`deny_out` 和从 `rules` 抽取出的网络目标生成的最终唯一 map key。超限错误会经 Cubelet、CubeMaster 和 CubeAPI 逐层返回给创建沙箱的调用方。

| 最终 map 计数 | 上限 |
| --- | --- |
| `global_deny_out` / `operator_allow_out`：节点本地列表 | 各 `512` 条 |
| `network.allow_out_v3`：来自 `allow_out`、沙箱生效 IPv4 DNS（配置域名规则时）和 `rules[].match.host/sni` 的 allow 行：每个 IP/CIDR 一行，每个 L7 (host, port) 一行，每条限定端口的条目一行 | `8192` 条 |
| `network.deny_out`：沙箱最终唯一 deny key，含已配置的 deny-all | `8192` 条 |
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

当沙箱策略包含域名 `allow_out` 条目或 L7 域名规则（`match.sni` / 域名 `match.host`，含通配符 `*`）时，Cubelet 会为该沙箱实际生效的每个 IPv4 DNS 解析器（平台默认 `common.default_dns_servers` 或沙箱显式指定的自定义 DNS）自动放行 `<resolver>:53:udp` 和 `<resolver>:53:tcp`，并在后续仍包含域名规则的策略替换时继续保留；纯离线或纯 IP 沙箱不会自动开放 53 端口。这些放行项不额外开放其他端口，也不能覆盖全局黑名单。节点开启 `common.global_egress_policy.deny_enabled: true` 后，请确保 `common.global_egress_policy.deny_out` 不覆盖必需的 DNS 解析器地址。旧沙箱请参阅[升级兼容性](#升级兼容性)。

::: warning `/etc/hosts` 里的名字不能当作域名放进 `allow_out`
模板的 `--host` 和 CubeAPI 的 `hosts` 写的是 `/etc/hosts`。沙箱在本地解析这些名字，不会发出 CubeVS 用来学习地址的 DNS A 查询。把主机名写进 `allow_out`、限定端口的域名条目，或 L7 的 `host` / `sni`，都不会放行到这个目标的流量。

沙箱默认拒绝出网时，需放行地址本身：IPv4、CIDR，或限定端口的 IP，例如 `10.0.0.8:443:tcp`。如果该地址命中已启用的 `global_deny_out`，需先从 `deny_out` 中移除或收窄对应网段。
:::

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
- 静态 IPv4 的 L4 条目不再限制为每个 IP 8 条，仍受沙箱 allow map `8192` 行总上限约束。每个域名最多 8 条限定端口的条目；每个 L7 主机最多 8 个不同的 `(port, scheme)` 组合。
- `deny_out` 不接受限定端口的条目。
- 限定端口的域名条目也是域名条目，同样需要上面的 deny-all 兜底。

在 deny-all 下，限定端口的条目只放开对应的端口和协议，到同一主机的其他端口、其他协议和 ICMP 仍被拒绝。如果同一主机还有普通条目（`203.0.113.10` 或 `imap.example.com`），两条都生效，结果仍是全端口、全协议放行。

这类流量走普通 NAT，不经过 CubeEgress，所以适用于任意 TCP/UDP 协议，包括 IMAPS、SMTPS 和 DNS。HTTP/HTTPS 的策略请用 `rules`。同一主机、同一端口上的 `tcp` 条目和 L7 规则会被拒绝，因为透传会绕过 CubeEgress，例如 `api.example.com:443:tcp` 和针对 `api.example.com` 443 端口的规则同时出现。两者只在运行时才相遇时（例如 L7 域名解析到的 IP 恰好有限定端口的条目），L7 规则优先。

限制：

- 按 IP 生效。`imap.example.com:993:tcp` 放行的是学习到的地址的 TCP 993，同一地址上的其他域名也能通过这个端口访问。
- 域名条目依赖被跟踪的 resolver 返回的 DNS 应答。直接连接从未学习过的硬编码 IP 会被拒绝。
- ICMP 只支持 echo。
- 这种写法是 CubeSandbox 扩展。E2B SDK 会原样透传给 CubeSandbox，但 E2B Cloud 不接受。
- 回滚到不支持该写法的版本时，这些条目会被丢弃。请在回滚前移除不兼容的条目，回滚后核对 DNS 可达性。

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
- `match.host`：HTTP Host。支持域名、`host:port`、单个 IPv4 地址（含 `/32`；不支持更宽的子网 CIDR）、`*.` 通配域名，以及单独的 `*`。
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
    D --> F[Cubelet translates CubeNetworkConfig]
    F --> DNS{Domain / L7 domain rule with IPv4 DNS?}
    DNS -->|Yes| ADD[Add UDP and TCP 53 to AllowOut]
    DNS -->|No| E[Cubelet NetworkRuntime EnsureNetwork]
    ADD --> E
    E --> G[Cubelet runtime cubeVSTapRegistration]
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
- `AllowOut`：合并后的 `allowOut`；当策略包含域名 `allow_out` 或 L7 域名规则时，Cubelet 还会为沙箱生效的每个 IPv4 解析器（平台默认或显式自定义）自动追加 `<ip>:53:udp` 和 `<ip>:53:tcp`。
- `DenyOut`：直接来自用户/模板合并后的 `denyOut`。
- `L7AllowOut`：从每条 `rules[].match.sni` 和 `rules[].match.host` 中抽取。

L7 目标抽取规则：

| 来源 | 处理方式 |
| --- | --- |
| `match.sni` | 只接受合法域名或 `*.` 通配域名；转小写，去掉尾部 `.`；不接受 IP。 |
| `match.host` 为 `host:port` | 去掉端口，只保留 host。 |
| `match.host` 为单个 IPv4（含 `/32`） | 保留为 `/32` 形式的单主机 IP 目标。 |
| `match.host` 为更宽的子网 CIDR（如 `/24`、`/8`） | 被拒绝：L7 规则不支持子网 CIDR，须使用单个主机 IP 或域名。 |
| `match.host` 为域名或 `*.` 通配域名 | 规范化为小写域名目标。 |
| 无效 host/SNI | 不作为 CubeVS 目标下发。 |

例如：

```python
rules = [
    Rule(match=Match(sni="API.Example.COM."), action=Action(allow=True)),
    Rule(match=Match(host="gateway.example.com:8443"), action=Action(allow=True)),
    Rule(match=Match(host="1.2.3.4:443"), action=Action(allow=True)),
    Rule(match=Match(host="198.51.100.10/32"), action=Action(allow=True)),
]
```

会抽取出类似目标：

```text
api.example.com
gateway.example.com
1.2.3.4
198.51.100.10/32
```

更宽的子网 CIDR（例如 `10.0.0.0/24` 或 `10.1.2.3/8`）会在创建/更新策略时被 CubeVS 直接拒绝。

这些目标和普通 `allow_out` 的区别是：它们会带上 `L7_REQUIRED` 标记。

### 4. CubeVS map 写入

Cubelet 内置 network runtime 最终把不同来源写入不同 map：

| 来源 | 写入位置 | 是否带 `L7_REQUIRED` | 作用 |
| --- | --- | --- | --- |
| `allow_out` IPv4/CIDR | `allow_out_v3[ifindex]` | 否 | 允许直接 L3/L4 出网。 |
| `allow_out` 限定端口的 IP（`ip:port:proto`、`ip:icmp`） | `allow_out_v3[ifindex]` 中的 `(ip, port, proto)/56` 精确行 | 否 | 只放行该端口和协议，走普通 NAT。 |
| `allow_out` 限定端口的域名 | `dns_allow[ifindex]` 中的跟踪条目；学习到的 IP 写成 `(ip, port, proto)/56` 行 | 否 | 跟踪匹配的 DNS A 查询，只对学习到的 IP 放行该端口和协议。与普通域名一样需要 deny-all 兜底。 |
| `allow_out` 域名 | `dns_allow[ifindex]` | 否 | 跟踪匹配的 DNS A 查询，并把响应中的 A 记录临时学习到 `allow_out_v3`。要求同时设置 `allow_internet_access=false` 或显式 `deny_out=["0.0.0.0/0"]`，避免未学习 IP 被默认放行。 |
| `rules[].match.host` 单个 IPv4（含 `/32`） | `allow_out_v3[ifindex]` 中的 `(ip, port, TCP)/58` 行 | 是 | 放行到规则端口（默认 80/443）的 TCP，并让它进入 CubeEgress。 |
| `rules[].match.host/sni` 域名 | `dns_allow[ifindex]` | 是 | 跟踪匹配的 DNS A 查询并学习带 L7 标记的 IP；它本身不会影响无关 DNS 名称。 |
| `deny_out` | `deny_out[ifindex]` | 不适用 | 拒绝匹配目的 IP/CIDR 的流量，除非先命中 allow。 |
| 沙箱生效 IPv4 DNS（平台默认或自定义，仅配置域名规则时） | `allow_out_v3[ifindex]` 中的 `(ip, 53, udp/tcp)/56` 行 | 否 | 仅当策略包含域名 `allow_out` 或 L7 域名规则（含 `*`）时自动放行 TCP 和 UDP 53；纯离线或纯 IP 沙箱不会自动写入。 |
| `allow_internet_access=false` | `deny_out[ifindex]` | 不适用 | 写入 `0.0.0.0/0` deny-all。 |

如果同一个单主机 IP（`/32`）既来自普通 `allow_out`，又来自 L7 规则，CubeVS 会同时保留规则端口上的 `L7_REQUIRED` `/58` 行与普通 `/32` 全端口放行行。静态 `allow_out` 条目不过期；DNS 学习出的条目带 `expires_at_ns`，会按 TTL 过期。

## 更新运行中沙箱的策略

`PUT /sandboxes/{sandboxID}/network` 用于替换正在运行的沙箱的出站策略。请求体就是创建时那个 `network` 对象，对**出站字段**的语义是**整体替换而不是增量打补丁**：没传的出站字段会被清空（入站字段的例外见下文）。

```bash
curl -X PUT "$CUBE_API/sandboxes/$SANDBOX_ID/network" \
  -H 'Content-Type: application/json' \
  -d '{"allowInternetAccess": false, "allowOut": ["api.example.com"], "denyOut": ["0.0.0.0/0"]}'
```

::: warning 省略 `allowInternetAccess` 会恢复公网访问
省略该字段会撤销沙箱隐式的 `0.0.0.0/0` 兜底拒绝。若未命中其他拒绝规则，即使只想修改 `allowOut`，也可能重新开放公网和内网访问。全局策略不受本次替换影响。当更新后的策略仍包含域名或 L7 域名规则时，沙箱已记录的 IPv4 DNS 解析器（平台默认或自定义）会继续保留 UDP/TCP 53 放行项；若移除全部域名规则，隐式 DNS 放行也会随之撤销。

这里没有更省事的写法：`denyOut` 同样是没传就清空，所以改用显式的 `"denyOut": ["0.0.0.0/0"]` 也一样得每次都带上。要让沙箱保持隔离，每次更新都必须发送完整的期望策略，其中包括 `"allowInternetAccess": false`。
:::

注意这里策略字段在**顶层**，而不是像创建沙箱那样嵌在 `network` 里。这是为了和 E2B 的更新接口一致，让按任一 SDK 写的客户端都能命中同一个线上格式；E2B 自己的创建接口和我们一样是嵌套的，所以这处不一致来自上游而非我们。`allowPublicTraffic` 和 `maskRequestHost` 是 CubeSandbox 扩展，E2B 的更新 schema 里没有。

入站访问是整体替换规则的例外：`allowPublicTraffic` 和 `maskRequestHost` 属于**创建时锁定**的设置，更新也不会重写运行中沙箱的 CubeProxy 路由记录。更新请求体为了兼容已有的 CubeSandbox 客户端仍然接受这两个字段，但会忽略它们的值 —— 显式传入不会改变任何设置，省略也不会清空。`maskRequestHost` 在更新时仍会做校验，非法值返回 400。规范 spec 保留创建时的设置，因此 fork 和 clone 继承与运行中沙箱一致的入站访问 —— 私有沙箱不会因为一次出站策略更新而产生公开的派生沙箱。resume 继续使用当前的 CubeProxy 路由记录。注意：**只**包含这两个被忽略的扩展字段等同于空请求体，会像 `{}` 一样清空出站规则。

`rules` 两种形状都接受：CubeEgress 的规则数组，或 E2B 的 `{host: [{transform: {headers: {...}}}]}` 映射。数组是规范形式，因为 E2B 的映射表达不了拒绝判决、审计级别，以及除 host 之外的任何匹配条件 —— 把我们的规则塞成那个形状会静默丢掉它们。E2B 的映射会被转换成等价的放行加注入规则，命名为 `e2b-transform-<host>`。

各 SDK 分别暴露为 `sandbox.update_network(...)`（Python）、`sandbox.updateNetwork(...)`（Node）和 `sandbox.UpdateNetwork(...)`（Go），三者都把整份策略作为**一个对象**传入、`allow_internet_access` 包含在其中 —— 和 E2B 的 `update_network` 形状一致。

### 已经建立的连接会怎样

CubeVS 对**每个出站包**都检查 `global_deny_out`，包括已建立的连接。节点应用 `global_deny_out` 变更后，即使沙箱策略版本没变，下一个出站包也按新策略判定。沙箱自身的更新则通过递增 `mvm_meta.policy_version` 触发存量会话的沙箱规则重判。

- **仍然放行且转发路径不变** —— 会话照常继续。
- **不再放行，或判决发生变化**（例如某个 host 在普通 SNAT 和 L7 代理之间切换）—— session 立即作废：出入两个方向的连接跟踪记录都被删掉，因此回包不再投递，该 4 元组也立刻空出来可供重连。TCP 会收到 RST，与这里对其他所有不可达 TCP 报文的处理方式一致，让 guest 立即失败而不是卡在重传上；UDP 和 ICMP 没有可 reset 的东西，直接丢弃。

判决发生变化时选择作废而不是迁移这条流，是因为 SNAT 路径和 L7 路径对回包元组、以及由谁来终结这条 TCP 连接这两件事的理解并不一致。随后的重连会像任何新流一样按新策略判定。

重判是由流量驱动的，不是主动推送的：一条空闲的存量连接要等沙箱下一次在它上面发包时才会被判定。因此一条打开但一直不说话的连接会留在 session 表里，直到它再次发包或按正常超时被回收。

有两点需要提前规划：

- **删掉一个域名会收回它教过的地址。** 更新生效时这些 IP 离开 allow map，除非另一个仍生效的名字还持有同一地址。这只在同时有 deny-all 或其它拒绝规则时才会阻断流量；默认放行时，删掉学习行并不会拒绝这个 IP。
- **快照丢失后接管的行是例外。** 它们从现网 map 抄回，没有 QName，之后撤销域名不会删掉它们，会留到各自的到期时间。接管时把到期时间截到 24 小时，因为旧的内核学习器只限制了 TTL 下限，map 里的行可能带很长的过期时间。带 TTL 的 leftover `/56` 或 `/48` L7 学习行会在每次 load 和 converge 时改写成同 IP、同端口、同 TTL 的 `/58`，快照仍在时也一样，这样 L3 回落仍能看到更短的放行行。这次改写完成前，`/56` 回落查找可能命中残留 L7 行，从而看不到更短的 L3 放行。端口规则 `/56` 行不会被改写。
- **已拦截 L7 连接上的 L3 回落是粘滞的。** CubeVS 在创建 session 时写入回落结论，只在沙箱 `policy_version` 变化时重写。DNS 学习和 DNS TTL 过期不会递增该版本，因此已建立的连接会继续使用拦截当时的回落结论。在该版本变化前，这条连接仍可能继续使用一条本会因 DNS TTL 过期而失效的 L3 放行。Cubelet recover 重新挂上 TAP 程序后，会把残留的 `/56` 和 `/48` L7 行收敛到 `/58`，并且只在这次改写发生时递增 `policy_version`，让已建立的 L7 连接重新打标。
- **更新在多个平面之间不是事务性的。** 先更新 CubeEgress，再更新 CubeVS，最后才写持久化状态，因此中途失败时沙箱所处的状态不会比「新旧策略的并集」更宽松。重放同一个请求即可收敛。普通的 Cubelet 重启会保留当前数据面 Map，不会重放持久化状态文件，因此中途失败后需重试更新请求以收敛。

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
    G -->|No| GP{Platform global denylist}
    GP -->|Denied| J[TCP RST / Drop non-TCP]
    GP -->|No match| I[Sandbox allow_out_v3 then deny_out]
    I -->|Denied TCP| J
    I -->|Denied non-TCP| K[Drop]
    I -->|Allowed| L{TCP + L7_REQUIRED?}
    L -->|Yes| M[Redirect original packet to cube-dev ingress]
    L -->|No| N{UDP DNS query?}
    N -->|Yes| O[Track matching DNS A queries]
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

对来自已映射沙箱监听端口的 TCP 流量，`from_cube` 仅在存在对应活跃入站端口映射会话时执行端口 SNAT 并重定向到宿主机网卡。会话消失之后（包括超时回收），后续回包会被丢弃。关闭全局拒绝也不影响此行为。HostPort 长连接请使用间隔小于 3 小时空闲超时的 TCP keepalive。

### 4. 出站网络策略

普通外部流量会先校验平台全局黑名单（`global_deny_out`）。被全局拒绝的流量会立即拦截（TCP 返回 RST 并清理会话，非 TCP 直接丢弃）。

未命中 `global_deny_out` 的流量进入沙箱级判断：

1. 用 `(目的 IP, 目的端口, 协议)` 在 `allow_out_v3[ifindex]` 中做 LPM 查找，最长匹配优先：先是 `(ip, port, TCP)/58` L7 行，然后是 `(ip, port, proto)/56` 限定端口行或上一版本的 `/56` L7 行，再然后是更旧版本写入的 `(ip, port)/48` L7 行，最后是 `ip/32` 或网段行。`/57` 预留，当前不写入。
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

- 全局规则未作判定，且命中了沙箱 `allow_out_v3` 中的行。
- 命中的 value 带 `L7_REQUIRED` 标记。
- 目的端口是规则的 TCP 端口之一（默认 `80` / `443`）。

CubeVS 会写入 L7 `skb->mark`。随后宿主机 TPROXY 规则按 `-i cube-dev`、TCP 和该 mark 匹配，把连接交给 CubeEgress。CubeEgress 再根据完整 `rules` 判断 `scheme`、`sni`、`host`、`method`、`path`、`action`、`audit`、`inject`。CubeEgress 要求计算节点 Linux 内核版本不低于 **5.4.259**，这样 L7 `skb->mark` 才能在 `bpf_redirect(BPF_F_INGRESS)` 之后保留，供 TPROXY 匹配。详见[出网安全代理 · 宿主机内核](./security-proxy.md#宿主机内核)。

L7 行写在 `/58`，因此不会挡住同一目的地址上更短的 L3 放行。`/57` 预留，当前不写入。CubeVS 拦截 L7 流量时，会把 L3 策略是否本会放行该目的地址记在 ingress session 上。若 CubeEgress 没有命中任何 L7 规则，且请求身份（SNI、Host 或目的 IP）本身不是 L7 目标，就查找这条 ingress session，并按其中的 L3 结果处理：L3 会 SNAT 则放行，否则返回 `403`。回落只执行这次 L3 放行或拒绝，不会再跑 L7 的 `inject`、`method`、`path` 或按规则审计。共享 IP 上，L7 规则只约束它点名的身份。SNI、Host 和目的 IP 都不是 L7 目标的请求，跟随沙箱的 L3 判定。访客可以自行设置 SNI 和 Host，因此这些 L7 动作不是未点名身份的出站边界。这样两个解析到同一 IP 的域名互不影响：`rules` 只放通 `a.vip.com` 时，只要 `allow_out` 已覆盖该共享地址，`b.vip.com` 仍可访问。SNI、Host 或目的 IP 命中任意规则的 `host` 或 `sni`（包括 deny 规则）时，该请求就是 L7 目标。CubeEgress 会忽略请求 Host 和 SNI 上的一个 DNS 尾点，因此 `a.vip.com.` 与 `a.vip.com` 是同一个 L7 身份。规则同时省略 `host` 和 `sni` 时，不会把任何请求当成 L7 目标；如果这段流量因为另一个名字学习了共享 IP 而进入 CubeEgress，未命中规则的请求会按 L3 回落。直连字面 IP，例如 `https://10.99.1.1`，在规则没有点名该 IP 时也不是 L7 目标，同样按 L3 回落。规则里写了 IP 字面量，会关掉该目的 IP 的回落。规则里写了 `*`，会关掉所有请求的回落，包括 IP 字面量。这些请求继续走 L7 路径，不会靠 L3 回落放行。回落位缓存在这条 TCP 连接上：DNS 学习或 TTL 过期不会改变已建立连接的结果，直到 CubeVS 重新给 session 打标。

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
| Track | 至少有一个 `allow_out` 域名（含限定端口的域名）或 L7 rules 域名 | 不按查询名称拦截；只跟踪命中规则的 A 查询。 | 命中的 A 记录会学习到 `allow_out_v3`，并保留 L7 标记。 |

`allow_out` 域名和 L7 rule 域名都会开启 DNS 学习。两者都不会把 DNS 本身变成 allow-list，CubeVS 也不再为未命中的域名返回合成 NXDOMAIN。

### DNS 查询阶段

**开启跟踪不等于放行解析器。** `from_cube` 先检查沙箱 DNS 学习标志、UDP payload 是否足够容纳 DNS 头部（`dns_payload_offset`）和 `global_deny_out`。当 `common.dns_learn_server_ip_check_enabled` 为 true 时，还要求 `allow_out_v3` 中存在静态（`expires_at_ns == 0`）且 `key_prefixlen == 56` 的 `(解析器 IP, 53, UDP)` 行，才会进入查询流水线。`/56` 查找可能回退命中更宽的 `/48` 或 `/32` 行，因此只有存储的 `key_prefixlen` 为 `56` 才允许学习。沙箱 `classify_egress_flow` 仍决定 UDP/53 报文本身能否出网。若跳过学习，查询仍走普通 UDP NAT，DNS 应答仍会回到客户机。在 deny-all 下，解析可能成功，随后连接该 IP 会失败，因为没有写入学习到的放行条目。

允许学习时，`dns_handle_query` 再解析 DNS payload：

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
6. Cubelet 解析应答，把学到的 IP 按命中规则展开后写入 `allow_out_v3[ifindex]`，`expires_at_ns` 取自 DNS TTL：普通域名写一条 `ip/32` 行，每个 L7 端口写一条带 `L7_REQUIRED` 的 `(ip, port, TCP)/58` 行，每条限定端口的条目写一条 `(ip, port, proto)/56` 行。然后把帧注入沙箱 TAP。注入之前，沙箱看不到这条应答。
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

命中已启用 `global_deny_out` 的流量在到达 CubeEgress 前即被拦截。下表及后续示例仅描述交由沙箱策略判断的流量；DNS 示例假设解析器可达。

| 流量 | 是否进入 CubeEgress | 原因 |
| --- | --- | --- |
| TCP 目的端口 `80`，目的 IP 命中带 `L7_REQUIRED` 的 `allow_out_v3` | 是 | HTTP 需要由 CubeEgress 执行完整 `rules`。 |
| TCP 目的端口 `443`，目的 IP 命中带 `L7_REQUIRED` 的 `allow_out_v3` | 是 | HTTPS 需要由 CubeEgress 根据 SNI/Host 等执行规则。 |
| 到 `rules[].match.port` 自定义端口的 TCP，且该 `(ip, port)` 有 L7 行 | 是 | 同上，按规则的端口和 scheme 处理。 |
| 命中限定端口 `allow_out` 条目（例如 `ip:993:tcp`）的任何流量 | 否 | 普通 L3/L4 透传并做 NAT。 |
| TCP `80/443`，但目的 IP 只来自普通 `allow_out`，没有 L7 标记 | 否 | 只做 L3/L4 放行和 NAT。 |
| 未被任何 L7 规则端口覆盖的 TCP 端口（不在默认 `80/443` 且未由 `rules[].match.port` 声明），即使目的 IP 命中 L7 目标 | 否 | CubeEgress 只接管默认 `80/443` 以及通过 `rules[].match.port` 显式声明的 TCP 端口；其他端口回落到普通 L3/L4 `allow_out` / `deny_out` 判定。 |
| UDP/53 DNS 查询 | 否 | 由 CubeVS DNS 学习逻辑处理。 |
| UDP、ICMP、其他 TCP 端口 | 否 | 走 CubeVS NAT/session。 |
| 到只由 L7 规则放行的 IP 的 UDP/ICMP | 否 | L7 规则只放行 TCP。这类流量按普通 `allow_out`/`deny_out` 判定，在 `allow_internet_access=False` 下，除非普通 `allow_out` 也覆盖该 IP，否则被拒绝。 |
| 命中 `deny_out` 且没有先命中 allow 的流量 | 否 | 在 CubeVS 侧拒绝。 |
| `from_world` 回包 | 否 | 回包方向按 session 做反向 NAT，不做 L7 代理入口判断。 |

::: warning 策略变更：L7 规则只放行 TCP
CubeEgress 是 TCP 透明代理，因此 L7 规则（`rules[].match.host/sni`，包括 DNS 学习到的主机和 `*` catch-all）现在只放行 TCP。此前的版本还会放行到该规则 IP 和端口的 UDP 与 ICMP，且这些流量不经过 CubeEgress，例如 UDP/443 上的 QUIC/HTTP3。

- 在 `allow_internet_access=False` 下，到只由 L7 规则放行的主机的 UDP 和 ICMP 现在会被拒绝。HTTP/3 客户端会回退到 TCP，照常经过 CubeEgress。
- 如果仍需要到这类主机的 UDP 或 ICMP，把它同时写进普通 `allow_out`。这样规则的 TCP 端口仍走 L7 代理，其他端口和协议走普通 SNAT。
- 升级后，Cubelet 在第一次收敛某个运行中沙箱的策略时，会把它已有的 L7 条目改写为只放行 TCP 的 `/58` 形式，通常发生在 Cubelet 重启后不久。`AdoptedDynamic` 里带 TTL 的 leftover `/56` 或 `/48` L7 学习行会在每次 load 和 converge 时改写成 `/58`，快照仍在时也一样。改写后不再放行的 UDP 和 ICMP 会话会在此时被作废。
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
2. 到解析器的 UDP/53 已放行，CubeVS 记录 pending query。
3. DNS 响应回来，CubeVS 学习 A 记录，例如把 `203.0.113.10` 写成带 `L7_REQUIRED` 的 `(ip, port, TCP)/58` 行。
4. 沙箱连接 `203.0.113.10:443`。
5. `from_cube` 命中带 L7 标记的 `allow_out_v3` 条目，重定向到 `cube-dev`。
6. TPROXY 把连接交给 CubeEgress。
7. CubeEgress 检查完整规则，决定 allow/deny/audit/inject。

## 常见配置示例

以下示例假设业务流量未命中全局规则。当策略包含域名 `allow_out` 或 L7 域名规则（含 `*`）时，Cubelet 会自动为生效的 IPv4 解析器放行 UDP/53（用于学习）和 TCP/53（用于回退）；纯离线或纯 IP 沙箱不会自动开放 53 端口。若域名解析失败，请检查是否命中已启用的全局黑名单。

### 示例 1：在沙箱内默认拒绝出网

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
- 节点本地 `operator_allow_out` 仍会合入 `allow_out_v3`（受已启用的 `global_deny_out` 约束）；因为本例没有配置域名规则，Cubelet **不会**自动开放沙箱 IPv4 DNS（UDP/TCP 53）。需要完全离线时请先核对节点本地 `operator_allow_out`。
- TCP 通常快速收到 RST；UDP/ICMP 通常被 drop。

### 示例 2：只允许访问固定 IP/CIDR

适合只允许访问固定出口服务或内网服务的场景：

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
- `1.1.1.1/32` 这类 `/32` 放行可以恢复到该地址的 UDP/53。当 `common.dns_learn_server_ip_check_enabled` 为 true 时，DNS 学习仍要求静态 `(解析器 IP, 53, UDP)` `/56` 行。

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
- CubeVS 跟踪发往可达解析器且命中域名规则的 DNS A 查询。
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
- DNS A 记录学习到的 IP 写成带 `L7_REQUIRED` 的 `(ip, port, TCP)/58` 行。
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
            "1.1.1.1/32",        # 固定服务；开关打开后 /32 放行不能授权 DNS 学习
            "downloads.example.com",
        ],
        "deny_out": ["203.0.113.0/24"],
        "rules": rules,
    },
) as sb:
    sb.commands.run("curl https://pay.example.com/api/payments/create")
```

效果：

- `1.1.1.1/32` 静态放行，不进 CubeEgress。DNS 学习服务器 IP 校验打开时，这条 `/32` 放行不能授权学习。
- `downloads.example.com` 通过 DNS 学习后放行，不进 CubeEgress。学习使用沙箱解析器的静态 `/56` UDP/53 放行。
- `pay.example.com` 通过 DNS 学习后带 `L7_REQUIRED`，TCP/443 进 CubeEgress。
- `203.0.113.0/24` 会被拒绝，除非某个具体 IP 同时先命中了 allow。

## 行为速查表

除非另有说明，假设未命中全局规则，也没有其他放行项。域名示例假设解析器可达且沙箱重新发起 UDP A 查询；`allow_out` 中的域名还需要 deny-all 兜底。

| 配置 | 目标 | 结果 |
| --- | --- | --- |
| 节点 `operator_allow_out=["10.20.0.5:443:tcp"]`，沙箱配置 `deny_out=["0.0.0.0/0"]` 和 `10.20.0.5:443` 的 L7 规则 | TCP `10.20.0.5:443` | 走 CubeEgress 代理（`allow_out_v3` 内 L7 规则优先于 `operator_allow_out`）。 |
| 节点 `deny_enabled=true`，全局 `deny_out=["10.0.0.0/8"]`，节点 `operator_allow_out=["10.20.0.5:443:tcp"]` 或沙箱 `allow_out=["10.20.0.5"]` | `10.20.0.5` | 拒绝（`global_deny_out` 始终优先于 `allow_out_v3`）。 |
| `allow_internet_access=False`，使用平台默认或自定义 IPv4 DNS，无域名规则 | 解析器 UDP/TCP 53 | **不会**自动放行（被 `0.0.0.0/0` 拒绝，除非通过 `allow_out` 或 `operator_allow_out` 显式放行）。 |
| `allow_internet_access=False`，含域名 `allow_out` 或 L7 域名规则（含 `*`） | 沙箱生效 IPv4 解析器 UDP/TCP 53 | 自动放行 `<resolver>:53:udp` 与 `<resolver>:53:tcp`，不开放其他端口；节点开启全局黑名单时，需确保 `global_deny_out` 未覆盖该解析器 IP。 |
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
sudo cubevsmapdump --map global_deny_out
sudo cubevsmapdump --map dns_learn_ipchk
sudo cubevsmapdump --map dns_allow_v2,dns_query_track,allow_out_v3,deny_out
sudo cubevsmapdump --ifindex tapxxx --map dns_allow_v2,allow_out_v3,deny_out
```

常用字段：

| 字段 | 含义 |
| --- | --- |
| `global_deny_out` | 节点 `common.global_egress_policy.deny_enabled: true` 时为显式配置的 `deny_out` 网段，否则为空（省略、`null` 或 `[]` 均不拦截任何网段）；优先于所有沙箱策略（含 `operator_allow_out` 和 L7）。 |
| `dns_learn_ipchk.dns_learn_server_ip_check_enabled` | 节点级 DNS 学习服务器 IP 校验开关。为 `true` 时，跟踪查询前要求命中静态 `allow_out_v3` `/56` 行 `(解析器, 53, UDP)`（`expires_at_ns == 0`）。 |
| `ifindex_to_mvmmeta[].dns_policy_flags` | 沙箱级 DNS policy mode 的原始 flags。 |
| `ifindex_to_mvmmeta[].dns_learning_enabled` | 表示当前沙箱是否启用 DNS 响应学习。 |
| `dns_allow_v2[].rules[].domain` | 当前沙箱安装的域名策略规则。 |
| `dns_allow_v2[].rules[].l7_required` | 这个域名学习出的 IP 后续是否需要进入 CubeEgress。 |
| `dns_allow_v2[].rules[].port_rule` | 该条目只为限定端口的域名条目跟踪 DNS，本身不放行任何流量。 |
| `dns_allow_v2[].enabled` / `learning_enabled` / `flags` | 兼容展示字段，数据来自 `ifindex_to_mvmmeta`，不是 `dns_allow` 中存储的条目。 |
| `dns_query_track` | 当前正在等待响应的 DNS 查询，通常生命周期很短。 |
| `allow_out_v3[].entries[].expires_at_ns` / `expires_in` | `0` 或空表示静态 allow；非零表示 DNS 学习出的临时条目。 |
| `allow_out_v3[].entries[].cidr` | 行的键：L7 端口为 `ip/58:port:tcp`，限定端口条目或上一版本 L7 行为 `ip/56:port:proto`，旧版 L7 行为 `ip/48:port`，其余为 IP/CIDR。 |
| `allow_out_v3[].entries[].l7_required` | 命中该行的 TCP 流量是否进入 CubeEgress。 |
| `deny_out` | 当前沙箱的拒绝网段，含已配置的 deny-all。 |

### 查看服务状态

```bash
sudo systemctl status cube-sandbox-cubelet.service
sudo systemctl status cube-sandbox-cube-egress.service
sudo systemctl restart cube-sandbox-compute.target
```

## 平台全局出网策略

计算节点在 `Cubelet/dynamicconf/conf.yaml` 中支持三项互补的节点本地出网控制：

- **全局黑名单（`common.global_egress_policy` → `global_deny_out`）**：在所有沙箱策略（含 `operator_allow_out`、沙箱 DNS 放行、用户 `allow_out` 和 CubeEgress L7）**之前**逐包判定，命中即拦截并撤销已有会话。仅当 `deny_enabled: true` 时对 `deny_out` 中显式配置的 IPv4 CIDR（最多 512 条）生效；`deny_enabled: false` 时 `deny_out` 不生效，且省略 `deny_out`、设为 `null` 或 `[]` 均表示无任何 CIDR 生效。默认打包的 `Cubelet/dynamicconf/conf.yaml` 已预填 14 条 RFC 6890 特殊用途 IPv4 网段且 `deny_enabled: false`。系统不会自动将宿主机地址加入黑名单。Cubelet 自动热重载 `common.global_egress_policy` 与 `common.dns_learn_server_ip_check_enabled`，无需重启（校验失败时会拒绝加载并继续保持上一份有效配置）。
- **节点级运维放行（`common.operator_allow_out`）**：在运行时自动合入该节点每个沙箱的 `allow_out_v3`（不持久化为用户策略），最多 512 条，支持 IPv4 CIDR（如 `10.200.0.0/24`）及端口级 IPv4 目标（`<ip>[/32]:<port>:tcp|udp`、`<ip>[/32]:icmp`）。因为写入沙箱级 `allow_out_v3`，**更精确的 CubeEgress L7 规则仍保持优先**（保留凭证注入与审计），且**不会覆盖**已启用的 `global_deny_out`。修改 `common.operator_allow_out` 需重启 Cubelet 生效（新建沙箱与后续动态策略更新会应用最新列表；存量运行中沙箱保持原有 `allow_out_v3` 直至策略更新或重建）。
- **DNS 学习服务器 IP 校验（`common.dns_learn_server_ip_check_enabled`）**：全新安装默认为 `true`。开启后，仅当查询目的地址命中 `allow_out_v3` 中静态（`expires_at_ns == 0`）的 `(解析器 IP, 53, UDP)` `/56` 行时，CubeVS 才学习 DNS 应答。配置了域名策略的沙箱会自动获得生效 IPv4 解析器的这类行；用户或 `operator_allow_out` 配置的 `<ip>:53:udp` 也会授权学习。CIDR 形式的 `operator_allow_out` 可以恢复 UDP/53 出网，但不会授权学习。DNS 学习产生的临时行不能授权学习。缺失该键按 `false` 处理，以便从旧版本升级时保持原有学习路径。Cubelet 将该开关热加载到节点级 `dns_learn_ipchk` map，存量和新增沙箱在下一次查询时立即生效。开启开关不会撤销已经学到的条目。已经跟踪的查询最多还可在 10 秒内被学习。

::: warning 强烈建议核验后按节点开启全局黑名单保护
是否执行全局黑名单由各计算节点 `Cubelet/dynamicconf/conf.yaml` 中的 `common.global_egress_policy.deny_enabled` 控制，默认为 `false`（关闭时 `global_deny_out` 为空）。开启前请确保 `deny_out` **不覆盖**节点必需访问的 DNS 服务器与 `operator_allow_out` 目标。**强烈建议先在金丝雀节点将 `deny_enabled` 设为 `true`（热重载无需重启 Cubelet），验证通过后再推广到全部节点**。
:::

### 在 `Cubelet/dynamicconf/conf.yaml` 中配置

```yaml
common:
  default_dns_servers:
    - 10.96.0.10
  # DNS 学习要求命中解析器的静态 allow_out_v3 /56 行。全新安装默认 true；缺失该键按 false。
  dns_learn_server_ip_check_enabled: true
  # 节点本地运维放行（合入每个沙箱的 allow_out_v3，修改后需重启 Cubelet）。
  # 不绕过 CubeEgress L7，不覆盖 global_deny_out。
  operator_allow_out:
    - 10.200.0.0/24            # IPv4 CIDR，所有端口和协议
    - 10.0.0.123:123:udp       # 端口级 UDP（<ipv4>[/32]:<port>:udp）
    - 10.0.0.80:443:tcp        # 端口级 TCP（<ipv4>[/32]:<port>:tcp）
    - 10.0.0.80:icmp           # ICMP 放行（<ipv4>[/32]:icmp）
  # 节点本地全局黑名单（热重载写入 global_deny_out，无需重启 Cubelet）。
  global_egress_policy:
    deny_enabled: true         # 默认 false（为 false 时 deny_out 不生效）
    # 仅对显式配置的 IPv4 CIDR 生效（最多 512 条）；省略、null 或 [] 均不拦截任何网段。
    # 默认 conf.yaml 预填 14 条 RFC 6890 网段且 deny_enabled: false。
    # 请确保 deny_out 不覆盖必需访问的 DNS 解析器与 operator_allow_out 目标。
    deny_out:
      - 169.254.0.0/16
      - 172.16.0.0/12
      - 192.168.0.0/16
```

`deny_out` 仅支持严格 IPv4 CIDR（不支持域名或端口）。`operator_allow_out` 支持 IPv4 CIDR 及单个地址的协议/端口规则（`<ipv4>[/32]:<port>:tcp|udp`、`<ipv4>[/32]:icmp`）。请谨慎在 `deny_out` 中使用 `0.0.0.0/0`：开启黑名单后将拒绝全部 IPv4 出网流量。

### 备份、热更新与核验

修改 `Cubelet/dynamicconf/conf.yaml` 后，文件事件会触发热加载。校验通过后，Cubelet 立即将 `common.global_egress_policy` 同步到 `global_deny_out`，并将 `common.dns_learn_server_ip_check_enabled` 同步到 `dns_learn_ipchk`。文件检查和 Map 对账各自每 10 秒执行一次，分别兜底漏掉的文件事件、同步失败及 Map 内容漂移。两者独立运行，10 秒不是生效时限。发布或回滚后请核对实际 Map：

```bash
# 1. 修改前备份当前节点配置
sudo cp /usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml /tmp/cubelet-conf.yaml.bak

# 2. 编辑 Cubelet/dynamicconf/conf.yaml 中的 common.global_egress_policy
#    和/或 common.dns_learn_server_ip_check_enabled

# 3. 检查本机 eBPF map 实际生效规则
sudo cubevsmapdump --map global_deny_out
sudo cubevsmapdump --map dns_learn_ipchk

# 4. 如需回滚，直接覆盖还原备份文件（自动热生效）
sudo cp /tmp/cubelet-conf.yaml.bak /usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml
```

### 一键部署与 Helm 配置说明

全局黑名单只由各计算节点 `Cubelet/dynamicconf/conf.yaml` 中的 `common.global_egress_policy` 管理。一键部署（含混合部署）、Helm 和容器环境变量均不接受黑名单覆盖参数。

- **升级、容器重建与完整重装**：一键 `--mode=upgrade`、Kubernetes 升级与容器重建均保留原节点完整策略，不与新包逐字段合并（其中一键 `--mode=upgrade` 会同时保留 `common.default_dns_servers`、`common.operator_allow_out` 与 `common.dns_learn_server_ip_check_enabled`；旧文件缺少 DNS 学习开关时写入 `false`，以保持原有学习路径。`--mode=install` 会将 `conf.yaml` 重置为打包默认值，含 `dns_learn_server_ip_check_enabled: true`）。仅在没有旧文件或缺少整个策略块时使用打包默认值（关闭，预填 14 条 IPv4 网段）。已有策略中省略 `deny_out`、设为 `null` 或 `[]` 始终不拦截任何网段。只关闭开关并保留列表时，设置 `deny_enabled: false`。
- **新节点和节点替换**：Kubernetes 依赖原节点的 toolbox hostPath，直接启动容器也需持久化配置。策略不会跨节点同步。若要求从首个业务沙箱起执行黑名单，请在允许调度前配置并核对 `sudo cubevsmapdump --map global_deny_out`。回退到不支持该功能的旧版本前请单独备份配置。
- **运维放行列表**：一键部署请直接编辑 `Cubelet/dynamicconf/conf.yaml` 中的 `common.operator_allow_out`（一键 `--mode=upgrade` 会自动保留 `common.global_egress_policy`、`common.default_dns_servers`、`common.operator_allow_out` 与 `common.dns_learn_server_ip_check_enabled`）。直接启动容器支持 `CUBE_SANDBOX_OPERATOR_ALLOW_OUT`（未设置时保留 `conf.yaml` 原值，传入 `""` 或 `"[]"` 清空为 `[]`）。Helm 升级请在 `runtime-values.yaml` 中保留 `cubeNode.operatorAllowOut`，指定新列表即全量替换，使用 `[]` 清空。

### 更换平台 DNS

**使用旧平台 DNS 构建的内存快照模板需要重建。** 从旧快照恢复时，沙箱会沿用快照中的 `/etc/resolv.conf`。即使 Cubelet 已加载新的默认 DNS，用旧模板新建沙箱仍会使用旧地址。

1. **先核对 `deny_out` 覆盖范围。** 在新旧 DNS 并存期间，确保 `common.global_egress_policy.deny_out` 未覆盖新旧任一 IPv4 解析器（在配置域名或 L7 域名规则时，Cubelet 会自动将每个沙箱生效的 IPv4 解析器 TCP/UDP 53 写入沙箱 `allow_out_v3`）。
2. **更新默认 DNS 并重建模板。** 修改各计算节点的 `common.default_dns_servers`，或更新 Helm 的 `cubeNode.dns.sandbox.nameservers`。确认新配置生效后，重建依赖旧平台 DNS 的内存快照模板。要继续继承平台 DNS，构建时不要指定 `--dns`。
3. **验证并切换业务。** 用新模板创建沙箱，检查 `/etc/resolv.conf` 并实际解析业务域名。验证通过后，将业务切换到新模板，逐步替换仍使用旧 DNS 的沙箱。
4. **最后下线旧解析器。** 确认不再使用旧模板，且运行中或暂停后可能恢复的沙箱均不再依赖旧 DNS，再下线旧解析器；如需在节点层面显式阻断旧解析器 IP，可将其 `/32` 加入 `common.global_egress_policy.deny_out`。

## 从 v0.9.0 及之前版本升级（全局黑名单影响与生产升级方案） {#upgrade-from-v0-9-0}

新版本引入了由各计算节点本地 `Cubelet/dynamicconf/conf.yaml`（`common.global_egress_policy`）管理、Cubelet 在 eBPF 数据面强制执行的**平台全局出网黑名单（`global_deny_out`）**，以及 **DNS 学习服务器 IP 校验**（`common.dns_learn_server_ip_check_enabled`），并扩展了节点本地 `common.operator_allow_out` 以同时支持 IPv4 CIDR 和端口级 IPv4 目标。建议在升级前评估以下影响并按生产分阶段方案推进。

### 全局黑名单与节点放行的行为变化

| 维度 | `v0.9.0` 及之前 | 新版本 | 生产影响与注意点 |
| --- | --- | --- | --- |
| **平台默认 DNS 授权** | 沙箱配置域名或 L7 域名规则时，Cubelet 将节点默认 DNS 加入沙箱 `allow_out_v3` | 保持与 `v0.9.0` 一致的按需门控：仅在配置域名或 L7 域名规则时为生效 IPv4 解析器写入 UDP/TCP 53 放行项（纯离线/纯 IP 沙箱不开通 53 端口） | 保持离线与纯 IP 沙箱与 `v0.9.0` 一致的隔离面；开启 `deny_enabled: true` 前，核对 `common.global_egress_policy.deny_out` 不覆盖节点必需访问的解析器 |
| **节点本地 `operator_allow_out`** | `common.operator_allow_out` 支持 IPv4 CIDR 并合入每个沙箱的 `allow_out_v3`（不绕过 L7） | 全新安装与升级均支持；新增 `<ip>[/32]:<port>:tcp\|udp` 和 `<ip>[/32]:icmp` 端口级规则，继续合入沙箱级 `allow_out_v3`（不绕过 L7） | 节点默认 `deny_enabled: false` 时，`operator_allow_out` 保持与 `v0.9.0` 一致的行为，**升级不断网**；开启 `deny_enabled: true` 前，确保 `deny_out` 排除必需的 `operator_allow_out` 目标 |
| **全局黑名单生效时机** | 仅依赖内置非公网网段或沙箱级策略 | 各节点本地 `common.global_egress_policy` 仅对显式配置的 `deny_out` 网段生效（打包 `conf.yaml` 默认预填 14 条 RFC 6890 网段；省略/`null`/`[]` 均为空），并由 `deny_enabled` 控制是否执行（默认 `false`） | 升级期各节点默认不开启黑名单，支持**按单节点金丝雀灰度**热开启，降低全集群一刀切风险 |
| **DNS 学习服务器 IP 校验** | 任意可达解析器都可以写入 `allow_out_v3` | 全新安装默认 `dns_learn_server_ip_check_enabled: true`。升级时旧文件缺键写入 `false` | 升级后节点继续按旧路径学习，直到运维把该键改成 `true` 并核对 `dns_learn_ipchk` |

### 节点本地 `operator_allow_out` 与沙箱 DNS 放行行为

#### 1. 节点本地 `operator_allow_out`

- **全新安装与升级均支持**：在 `Cubelet/dynamicconf/conf.yaml`（或 Helm `cubeNode.operatorAllowOut`）配置最多 `512` 条 IPv4 CIDR 或端口级目标（`<ip>[/32]:<port>:tcp|udp`、`<ip>[/32]:icmp`）。
- **生效时机**：Cubelet 启动时读取列表。普通重启不会改写存量沙箱的 `allow_out_v3`，包括已从配置中撤销的放行项。新建沙箱、动态更新或重新安装沙箱策略（如迁移旧版 network-agent 状态）时才合入当前列表，不写入调用方策略。
- **与 L7 及全局黑名单的优先级**：
  - 因为合入沙箱级 `allow_out_v3`，CubeEgress L7 规则继续保持优先（若 `operator_allow_out` 某条 TCP 端口规则与沙箱 L7 规则重合同一 `(ip, port)`，自动让位于 L7）。
  - 开启 `common.global_egress_policy.deny_enabled: true` 后，`global_deny_out` 优先于沙箱级 `allow_out_v3`（含 `operator_allow_out`）。请合理收窄 `deny_out` 网段，避免覆盖需要通过 `operator_allow_out` 访问的 IPv4 地址。

#### 2. 沙箱 DNS 放行（平台默认 DNS 与自定义 DNS）

- Cubelet 在沙箱创建时将生效的 IPv4 DNS（包括平台 `common.default_dns_servers` 与请求显式指定的自定义 DNS）持久化记录在状态文件的 `dnsAllowOutCIDRs` 中；当策略包含域名 `allow_out` 或 L7 域名规则（含通配符 `*`）时，自动以 `<ip>:53:udp` 与 `<ip>:53:tcp` 写入沙箱级 `allow_out_v3`。纯离线（`allow_internet_access=false` 且无域名规则）和纯 IP 沙箱不开通 53 端口；IPv6 DNS 会跳过不写入。
- 放行粒度**仅限 UDP 53 和 TCP 53**，不会放通 DNS 宿主机上的其他端口。若业务同时访问该 IP 的其他服务端口（如 `80`/`443`），请通过 `operator_allow_out` 或沙箱 `allow_out` 显式放行。
- 因为 `global_deny_out` 优先于沙箱级 `allow_out_v3`，节点开启 `deny_enabled: true` 时需确保 `common.global_egress_policy.deny_out` 不覆盖必需访问的 DNS 解析器 IP。

### 升级兼容性

- **节点本地 `operator_allow_out` 与 L7 规则**：一键升级（`--mode=upgrade`）会在覆盖前备份旧 `Cubelet/dynamicconf/conf.yaml` 并自动保留 `common.global_egress_policy`、`common.default_dns_servers`、`common.operator_allow_out` 和 `common.dns_learn_server_ip_check_enabled`（`--mode=install` 会重置为安装包默认值）；Helm 升级请在 values 中保留 `cubeNode.operatorAllowOut`。更精确的 L7 规则仍走 CubeEgress。可按需将原有宽 CIDR 收窄为 `<ip>:<port>:tcp|udp` 或 `<ip>:icmp`。
- **计算节点内核：** CubeEgress 要求计算节点 Linux 内核 **≥ 5.4.259**。见[出网安全代理 · 宿主机内核](./security-proxy.md#宿主机内核)。
- **Cubelet 与 CubeEgress 一起升级：** 本版本把 L3 回落结论写在 `ingress_sessions` 上，CubeEgress 只读这张表。这张表由 CubeVS 写入，CubeEgress 只做查找。Cubelet 仍把 `ingress_sessions` pin 在 `/sys/fs/bpf/ingress_sessions`，并把同一张表再 pin 到 `/sys/fs/bpf/cube-egress/ingress_sessions`。CubeEgress 只挂这个子目录；挂进容器后，这张表的路径是 `/sys/fs/bpf/ingress_sessions`。Kubernetes 上升级时，同一次计算节点变更里应用新 chart，并更新 `images.nodeInit`、`images.cubelet` 和 `images.cubeEgress`，这样子目录挂载和 node-init 目录才会生效。同一节点上的 Cubelet 和 CubeEgress 要在同一次变更里升级。只升级其中一个时，共享 IP 的 L3 回落不会按新路径生效。CubeEgress 最多等待 10 秒，直到宿主机导出 pin `/sys/fs/bpf/cube-egress/ingress_sessions` 出现。超时后仍找不到这张表时，具名 L7 规则继续服务，L3 回落保持关闭，`/admin/v1/health` 返回 `fallback_ready: false`。pin 随后出现时，worker 0 会 reload nginx。Cubelet recover 重新挂上 TAP 程序后，会把残留的 `/56` 和 `/48` L7 行收敛到 `/58`，并且只在这次改写发生时递增 `policy_version`，让已建立的 L7 连接重新打标。这次收敛完成前，残留 `/56` 或 `/48` L7 行可能在 `/56` 回落查找里挡住更短的 L3 放行。一键升级（`--mode=upgrade`）会随节点安装包一起替换 CubeEgress 启动脚本，不需要手工安装这个文件。
- **存量沙箱的 DNS 放行**：普通重启保留已安装的策略。后续动态替换包含域名规则的策略时，Cubelet 为状态文件 `dnsAllowOutCIDRs` 记录的解析器保留 UDP/TCP 53 放行项（对尚未记录 `dnsAllowOutCIDRs` 的更旧版本沙箱回退使用节点默认 DNS）。
- **HostPort 长连接**：`v0.9.0` 及之前版本可以在收到后续流量时重建已超时回收的端口映射会话。新版要求客户端重新建立 TCP 连接，即使 `global_deny_out` 为空也一样。需要长时间保持空闲连接时，请将 TCP keepalive 的首次探测时间和探测间隔设为小于 3 小时，并确保客户端能够断线重连。

### 生产升级方案（`v0.9.0` 及之前 → 新版本）

生产环境按**「先盘点配置 → 再分批滚动计算节点（保持 `deny_enabled: false`，DNS 学习开关仍为 `false`）→ 按节点灰度开启黑名单 → 按节点灰度打开 DNS 学习服务器 IP 校验」**推进，确保升级期间业务平滑过渡。

#### 阶段 0：升级前盘点与策略设计（只读，不改动线上）

1. **检查各计算节点旧配置**：
   - **Kubernetes（Helm）**：备份原 release 的 `values.yaml`，核对 `cubeNode.operatorAllowOut` 及 `cubeNode.dns.sandbox.nameservers`（为空时核对 `followNodeDns` 及各节点实际 `/etc/resolv.conf`）。
   - **一键部署 / 混合部署计算节点**：核对 `/usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml` 中的 `common.default_dns_servers` 与 `common.operator_allow_out`。
2. **合理规划 `deny_out`**：
   - 确保 `deny_out` 覆盖宿主机、云元数据地址（`169.254.169.254/32`）及管控面网段，同时排除必需的 DNS 解析器 IP 及 `operator_allow_out` 共享服务目标；
   - 可按需将 `operator_allow_out` 宽网段收窄为 `<ip>:<port>:tcp|udp` 或 `<ip>:icmp`。
3. **确认过渡期默认开关**：保持计算节点 `common.global_egress_policy.deny_enabled: false`。

#### 阶段 1：分批金丝雀 / 蓝绿升级计算节点

建议先选 **1 台或少量金丝雀节点**验证通过，再按蓝绿批次推进：

1. **按部署形态执行单批升级**：
   - **Kubernetes**：使用 `nodeRollout.nodeSelector` 或 `nodeRollout.nodes` 按批滚动（高敏业务推荐先 `cubeopscli node isolate` 排空再滚动，参见 [Kubernetes 升级指南](./kubernetes/upgrade.md#计算节点蓝绿--分批滚动升级推荐)）。
   - **混合部署 / 多节点**：逐批执行 `cubeopscli node isolate` → 等待排空 → 节点执行 `sudo ./install-compute.sh --mode=upgrade --yes`。
   - **单机一键部署**：执行 `sudo ./install.sh --mode=upgrade --yes`（升级前自动将旧 `conf.yaml` 备份至 `<安装目录>/.backup/upgrade-<时间戳>/`）。
2. **自行编译要求**：编译 Cubelet 前请执行 `make -C CubeNet/cubevs gen`，同步更新内嵌 eBPF 对象和 Go 绑定。
3. **单批验收（全部通过后再推进下一批）**：
   - 检查节点健康与就绪：`cubeopscli node list --json` 确认本批节点 `ReportedReady=true`、`Healthy=true`；
   - 检查本机 eBPF Map：`sudo cubevsmapdump --map global_deny_out` 与 `common.global_egress_policy` 一致，`sudo cubevsmapdump --map dns_learn_ipchk` 与 `common.dns_learn_server_ip_check_enabled` 一致；
   - 实测业务链路：在本批节点上创建受限（`allow_internet_access=False`）且带域名规则的沙箱验证域名解析、验证本机 `operator_allow_out` 目标可达、验证依赖 CubeEgress 的 L7 代理/凭证注入正常生效，并抽检存量恢复沙箱连通性。

#### 阶段 2：按节点金丝雀灰度开启黑名单保护与回滚预案

1. **备份配置并核对 `deny_out`**：确认目标节点的 `common.global_egress_policy.deny_out` 未覆盖本节点必需访问的平台 DNS 与 `operator_allow_out` 目标。
2. **先在 1 台金丝雀节点热开启黑名单**：
   - 在灰度节点的 `Cubelet/dynamicconf/conf.yaml` 中将 `common.global_egress_policy.deny_enabled` 设为 `true`。Kubernetes 请修改宿主机 toolbox 目录下的文件。无需重启 Cubelet。
   - 执行 `sudo cubevsmapdump --map global_deny_out` 核对实际生效条目。
3. **金丝雀验收通过后扩量至全集群**：
   - 验证沙箱访问受保护目标（如云元数据地址 `169.254.169.254`、宿主机/控制面私网地址）已被拦截；
   - 验证平台 DNS、公网访问与 `operator_allow_out` 服务保持畅通；
   - 确认无误后，分批将其余计算节点开启 `deny_enabled: true`。
4. **快速回滚**：
   - 将问题节点 `Cubelet/dynamicconf/conf.yaml` 的 `common.global_egress_policy.deny_enabled` 改回 `false`（或恢复备份文件），用 `sudo cubevsmapdump --map global_deny_out` 确认已回滚，无需重启 Cubelet。

#### 阶段 3：按节点金丝雀灰度打开 DNS 学习服务器 IP 校验

升级时若旧文件缺少该键，会写入 `false`。域名策略沙箱会继续按旧路径学习，直到打开校验。

1. **核对解析器放行**：配置了域名策略的沙箱已经为生效 IPv4 解析器写入静态 `(解析器 IP, 53, UDP)` `/56` 行。`1.1.1.1/32` 这类 CIDR 放行可以恢复 UDP/53，但不能授权学习。
2. **先在 1 台金丝雀节点热打开校验**：
   - 在灰度节点的 `Cubelet/dynamicconf/conf.yaml` 中将 `common.dns_learn_server_ip_check_enabled` 设为 `true`。无需重启 Cubelet。
   - 执行 `sudo cubevsmapdump --map dns_learn_ipchk`，确认开关已打开。
3. **金丝雀验收通过后扩量至全集群**：
   - 使用平台解析器和域名 `allow_out` 规则的沙箱仍可解析并连接。
   - 对非沙箱解析器做 `/32` 放行后，UDP/53 可以恢复；在 deny-all 下连接解析出的 IP 会失败，因为学习被跳过。
   - 确认无误后，分批将其余计算节点设为 `dns_learn_server_ip_check_enabled: true`。
4. **快速回滚**：
   - 将问题节点的 `common.dns_learn_server_ip_check_enabled` 改回 `false`，用 `sudo cubevsmapdump --map dns_learn_ipchk` 确认。无需重启 Cubelet。已经学到的条目保留到 TTL 到期。
