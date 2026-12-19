# 出网网络策略

Cube Sandbox 的出网控制是由 **API 校验、模板合并、Cubelet 内置 network runtime 下发、CubeVS eBPF 数据面、CubeEgress 透明代理** 共同完成的一条链路。理解这条链路后，配置 `allow_out`、`deny_out` 和 `rules` 时会更容易判断：某个包会被直接转发、被拒绝，还是按端口牵引进入 CubeEgress 执行 HTTP/HTTPS 策略。

本文重点说明：

- 用户在 SDK / API 中如何配置出网策略。
- `allow_out`、`deny_out`、`rules` 如何被合并和下发。
- CubeVS 在 `from_cube` 方向逐步如何判断、转发、SNAT 或拒绝。
- 静态端口牵引、CubeEgress 按原目的地址转发和 HTTPS 透传的工作机制。
- 哪些流量会进入 CubeEgress，哪些不会。
- 常见场景配置示例和排障方法。

请求级的 L7 行为，例如完整的 HTTP/HTTPS 规则匹配、审计日志、header 注入、TLS CA 等，请继续参考 [出网安全代理（过滤与凭证注入）](./security-proxy.md)。本文只解释“网络层如何把该进代理的流量送进代理”。

## 总体架构

出网流量从沙箱发出后，大致经过下面几层：

```mermaid
flowchart LR
    A[Sandbox process] --> B[TAP device]
    B --> C[CubeVS from_cube]
    C -->|static allow_out_v3 L3/L4| D[SNAT + host NIC]
    C -->|allow_out_v3 TCP steering| E[cube-dev]
    E --> F[Host TPROXY :8080/:8443]
    F --> G[CubeEgress]
    G -->|Original IPv4 and port| H[External service]
    D --> H
```

各组件职责如下：

| 组件 | 主要职责 |
| --- | --- |
| CubeAPI | 校验语法、每沙箱同端口单一 scheme 以及 `allow_out` 域名所需的 deny-all 兜底。 |
| CubeMaster | 将模板里的网络配置和本次创建请求里的网络配置合并，然后调度到 Cubelet 内置 network runtime。 |
| Cubelet 内置网络运行时 | 校验合并后的策略，写入 TAP 映射表，并向 CubeEgress 同步沙箱策略。 |
| CubeVS | 执行全局和沙箱 IP 策略，通过 `allow_out_v3` 牵引指定 TCP 流量，处理 NAT 和会话。 |
| CubeEgress | 根据 HTTP Host 或 HTTPS SNI 选择策略，仅在 `rules` 管辖时解密检查 HTTPS，将放行的流量转发至原目的 IPv4 地址和端口。 |

一个关键点是：**出站策略的主动判断发生在沙箱流量进入 TAP 后的 `from_cube` 方向**。宿主机网卡上的 `from_world` 方向主要处理已有会话的回包反向 NAT 与端口映射流量；它不是出站 allow/deny 的主判断入口。

## 用户可配置字段

创建沙箱时，以下字段共同决定出网行为：

| 字段 | 配置位置 | 生效层 | 含义 |
| --- | --- | --- | --- |
| `allow_internet_access` | `Sandbox.create(allow_internet_access=...)` | CubeVS + CubeEgress | 默认 `true`。设为 `false` 时，直连和代理回退到 IP 策略时都以 `0.0.0.0/0` 作为沙箱兜底拒绝。 |
| `allow_out` | `network["allow_out"]` | CubeVS + CubeEgress | 显式允许的 IPv4、CIDR、L4 IP 限定端口条目（`<ip>:<port>:tcp\|udp`、`<ip>:icmp`），或 DNS 域名（`example.com`、`*.example.com`、`<domain>:<port>:http\|https`）。IP 目标写入 CubeVS `allow_out_v3`；域名目标按端口牵引至 CubeEgress 并按 SNI/Host 校验。 |
| `deny_out` | `network["deny_out"]` | CubeVS + CubeEgress | 沙箱在直连和代理回退到 IP 策略时拒绝的 IPv4 地址或 CIDR。不接受域名或限定端口的条目。 |
| `rules` | `network["rules"]` | CubeVS + CubeEgress | 有序 HTTP/HTTPS 规则。仅明文 HTTP 允许指定 IP Host，此时只牵引该 IP 对应的 TCP 端口。 |

CubeVS 的基础策略优先级是：

1. **节点全局黑名单（`global_deny_out`）**：启用 `deny_enabled` 时，命中即拒绝，优先于运维放行、沙箱放行及 L7 规则。
2. **TCP 先查端口牵引**：若 `allow_out_v3` 命中专用哨兵 `(0.0.0.0, port, TCP)/56`，整个端口都交给 CubeEgress，即使目的 IP 已显式放行。
3. **查真实目的地址**：哨兵未命中或非 TCP 时，按 `allow_out_v3` 最长前缀匹配结果定向牵引或直接 SNAT。
4. **沙箱级 `deny_out`**：命中则拒绝。TCP 会尽量返回 RST，非 TCP 直接 drop。
5. **都不命中时默认允许**：除非 `allow_internet_access=false` 已经通过 `deny_out` 安装了 `0.0.0.0/0`。

沙箱的 IP 授权可在 **CubeEgress 内部**用于放行，但不能绕过匹配的牵引条目。

::: warning 离线沙箱也可能有运维放行项
即使 `allow_internet_access=false`，Cubelet 也会合入节点的 `common.operator_allow_out`。仅有域名规则时才自动添加解析器的 TCP/UDP 53 放行项。两者都不能覆盖全局拒绝或跳过 L7 检查。
:::

## 数量上限

在修改沙箱 eBPF map 之前，CubeVS 会统计由 `allow_out`、`deny_out` 和从 `rules` 抽取出的网络目标生成的最终唯一 map key。超限错误会经 Cubelet、CubeMaster 和 CubeAPI 逐层返回给创建沙箱的调用方。

| 最终 map / 牵引计数 | 上限 |
| --- | --- |
| `global_deny_out` / `operator_allow_out`：节点本地列表 | 各 `512` 条 |
| `network.allow_out_v3`：IP/CIDR、协议及 DNS 放行行、TCP 端口哨兵和指定 IP 的牵引行 | 每沙箱共享 `8192` 条 |
| `network.deny_out`：沙箱最终唯一 deny key，含内置项和已配置的 deny-all | `8192` 条 |

牵引端口数没有单独上限。`198.51.100.1` 与 `198.51.100.1/32` 共用一个键；同一 TCP 端口的多个域名共用一个哨兵。指定 IP 的 L7 规则只写 `(ip, port, TCP)/56`，不会为整个端口添加哨兵。

超限错误会包含最终 map 计数器、实际数量和最大值：

```text
network.allow_out_v3 exceeds maximum entries: got 8193, max 8192
network.deny_out exceeds maximum entries: got 8193, max 8192
```

## 配置语法

### `allow_out`

`allow_out` 用来放行 IP 或域名，支持：

- IPv4 地址，例如 `1.1.1.1`，内部按 `/32` 处理。
- IPv4 CIDR，例如 `203.0.113.0/24`。
- 普通 DNS 域名，例如 `api.example.com`。
- 前缀 `*.` 通配域名，例如 `*.example.com`。

精确地址 `0.0.0.0`（包括 `/32` 和限定端口的写法）保留给 `allow_out_v3` 中的牵引哨兵 `(0.0.0.0, port, TCP)/56`，不能用于 `allow_out`、`match.host` 或 `match.sni`。独立的 `deny_out` 表和 `0.0.0.0/0` 等较宽 CIDR 不受此限制。

通配域名只匹配子域，不匹配 apex 域名：

| 配置 | 匹配 | 不匹配 |
| --- | --- | --- |
| `*.example.com` | `api.example.com`、`a.b.example.com` | `example.com` |
| `example.com` | `example.com` | `api.example.com` |

域名会被转换成小写并去掉尾部的 `.`。只支持合法 DNS 域名；类似 `999.999.999.999` 这种 dotted-decimal 但不是合法 IPv4 的值会被拒绝或忽略。

只有 `allow_out` 中的域名放行项要求 deny-all 兜底，包括 `api.example.com:8443:https` 这样的自定义端口写法。即使同时配置了 `rules`，也必须二选一：

- 设置 `allow_internet_access=false`，CubeVS 会自动把 `0.0.0.0/0` 写入 `deny_out`。
- 或者显式在 `deny_out` 中包含 `0.0.0.0/0`。

域名放行项只牵引已配置的 TCP 端口。deny-all 既防止未牵引的流量默认直出，也防止 CubeEgress 回退到 IP 策略时默认放行。

当沙箱策略包含域名 `allow_out` 条目或 L7 域名规则（`match.sni` / 域名 `match.host`）时，Cubelet 会为该沙箱实际生效的每个 IPv4 DNS 解析器（平台默认 `common.default_dns_servers` 或沙箱显式指定的自定义 DNS）自动放行 `<resolver>:53:udp` 和 `<resolver>:53:tcp`，并在后续带域名规则的策略替换时继续保留；纯离线或纯 IP 沙箱不会自动开放 53 端口。这些放行项不额外开放其他端口，也不能覆盖全局黑名单。节点开启 `common.global_egress_policy.deny_enabled: true` 后，请确保 `common.global_egress_policy.deny_out` 不覆盖必需的 DNS 解析器地址。旧沙箱请参阅[升级兼容性](#升级兼容性)。

::: tip 沙箱 `/etc/hosts` 与原目的地址
模板 `--host` 和 CubeAPI `hosts` 影响沙箱内解析。无论应用使用 DNS、缓存还是 `/etc/hosts`，端口牵引均生效。放行后，CubeEgress 连接应用选择的原目的 IPv4 地址和端口。
:::

#### 限定端口和协议的条目

`allow_out` 条目可以把单个 IPv4 地址限定到 L4 端口和协议，或把域名限定到 HTTP 或 HTTPS 端口：

| 条目 | 放行 |
| --- | --- |
| `203.0.113.10:993:tcp` | 直出 L4：只放行到 `203.0.113.10` 的 TCP 993 |
| `8.8.8.8:53:udp` | 直出 L4：只放行到 `8.8.8.8` 的 UDP 53 |
| `8.8.8.8:icmp` | 直出 ICMP：只放行到 `8.8.8.8` 的 ICMP echo |
| `api.example.com`（裸域名） | 牵引至 CubeEgress `{80/http, 443/https}` |
| `api.example.com:8080:http` | 牵引至 CubeEgress HTTP 监听端口 8080 |
| `api.example.com:8443:https` | 牵引至 CubeEgress HTTPS 监听端口 8443 |

规则：

- **限定端口或协议的 IP 目标**只接受单个 IPv4 地址（可带 `/32`）和 TCP、UDP 或 ICMP，不接受更宽的 CIDR 或 `http`/`https`。
- **带端口的域名目标**仅支持 `<domain>:<port>:http` 或 `<domain>:<port>:https`，拒绝原始 L4 协议（`tcp`、`udp`、`icmp`）。
- 端口是 1-65535 的十进制数，不能有前导 0。协议/scheme 名不区分大小写。
- 域名放行与规则可以重叠。同一沙箱中牵引同一 TCP 端口的所有条目必须使用**同一种 scheme**（`http` 或 `https`），即使目标不同。
- 用户 `allow_out` 中的 `<ip>:<port>:tcp` 不能与指定相同 IP 和端口的 L7 规则同时配置，API 会拒绝该冲突。较宽的 IP/CIDR 放行项不会绕过牵引。
- `deny_out` 不接受限定端口的条目。

**自定义 TCP 协议必须使用对目标地址未牵引的端口**，无论哪一端先发送数据。`<ip>:<port>:tcp` 只授予访问权限，不会取消牵引。例如，裸域名 `api.example.com` 会牵引所有目的地址的 TCP 80 和 443。即使另有 `192.0.2.7:443:tcp` 放行，也不能将该端口用作受支持的通用 TCP 透传端口。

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

沙箱生效的拒绝列表包含五条内置 CIDR：`10.0.0.0/8`、`127.0.0.0/8`、`169.254.0.0/16`、`172.16.0.0/12` 和 `192.168.0.0/16`。该列表用于直连及 [CubeEgress 回退到 IP 策略](#域名放行与规则重叠)的场景，不会再次拦截已由域名或规则放行的流量。独立的 `global_deny_out` 仅由 CubeVS 在牵引前检查。

在 `allow_internet_access=false` 的严格模式下，`0.0.0.0/0` 已经作为兜底拒绝安装到 `deny_out`。这时额外配置更窄的 `deny_out` 通常只是表达意图，不会比 deny-all 更严格；真正需要配置的是要放行的 `allow_out` 或带 `host` / `sni` 的 L7 `rules`。

### `rules`

单独配置 `rules` 或与 IP 放行项组合时，即使 `match.host` 或 `match.sni` 指定了域名，也不要求或自动添加 deny-all。详见[默认放行的适用范围](#default-allow-scope)。CubeEgress 按以下字段执行规则：

- `name`：规则名，用于审计和模板合并。
- `match.scheme`：`http` 或 `https`。
- `match.port`：可选目的端口（`1-65535`）。设置时必须同时设置 `match.scheme`。
- `match.sni`：只接受域名、`*.` 通配域名或 `*`，不接受 IP。`scheme=http` 时不能设置 `sni`。省略 scheme 和端口时仍牵引 80/443，但带 `sni` 的规则只可能匹配 HTTPS；建议显式写 `scheme=https`。
- `match.host`：支持域名、`*.` 通配域名和 `*`。**只有显式指定 `scheme=http` 时才能使用单个非零 IPv4 地址（可带 `/32`）**，例如 `{"host":"192.0.2.7","scheme":"http"}`。省略 scheme 会同时覆盖 HTTPS，因此不接受 IP Host。
- `match.host` 可带端口。后缀必须与 `match.port` 一致，未指定 `match.port` 时必须与显式 scheme 的默认端口一致。例如 `api.example.com:8443` 需要同时指定 `scheme: "https"` 或 `"http"` 和 `port: 8443`。代理用不含端口的主机名匹配。
- `match.method`：HTTP 方法列表，方法之间是 OR。
- `match.path`：默认精确匹配；尾部 `*` 表示前缀匹配，例如 `/v1/*`。
- `action.allow`：`true` 放行，`false` 拒绝。
- `action.audit`：审计级别，例如 `metadata`、`full`、`none`。
- `action.inject`：允许的 HTTP 或解密检查的 HTTPS 请求可选注入请求头。HTTPS 必须满足 `Host == SNI`。HTTPS 透传时不能注入请求头。

多个字段之间是 AND 关系。例如同时设置 `scheme=https`、`sni=api.example.com`、`method=["POST"]`、`path=/v1/*`，表示这些条件都满足才匹配。

要让拒绝规则只作用于一个端口，必须显式设置 `match.port`。例如 `host: "api.example.com:443"`、`scheme: "https"` 未设置 `match.port` 时，如果其他条目把 8443 也牵引到 HTTPS，该拒绝规则同样适用于 8443 上匹配的请求。Host 中的端口仅用于一致性校验，不会收窄未指定端口的拒绝规则，也不会额外牵引其他端口。

### 通配 `*`

`host="*"` 或 `sni="*"` 匹配规则牵引 TCP 端口上的所有 host/SNI。它和 `*.example.com` 不同，后者仍然只匹配子域。

规则写了 `port` + `scheme` 时会牵引该 TCP 端口至 CubeEgress；省略 `port` 时按 scheme 取默认端口（`http` → 80，`https` → 443）；两者都省略则牵引 TCP/80（`http`）和 TCP/443（`https`）。如需拒绝未牵引的流量，可启用 deny-all，另有放行项的除外，例如 `*` 触发的 DNS 自动放行。

`*` 可以带凭证注入，校验与具名主机相同。它可能向每个匹配的主机发送凭证，建议明确指定 HTTPS 域名。

### 域名放行与规则重叠

CubeEgress 分别保存有序 `rules`、域名放行集 `allow_out_domains` 和沙箱 IP 策略（`allow_out_ips` 与 `deny_out_ips`）。HTTP 按 Host 判断；HTTPS 在决定是否解密前先检查 ClientHello SNI。

1. 对适用的端口和 scheme，比较 `allow_out` 域名和 `rules` 各自最具体的匹配：精确域名和指定原目的 IP 的规则优先，其次是后缀最长的 `*.` 通配域名，最后是 `*` 或不限定主机的规则。同级由 `rules` 管辖。此时不检查 HTTP 方法和路径。
2. **精确域名放行优先于更宽的通配规则，包括拒绝规则。** 例如，若 `allow_out` 包含 `docs.example.com`，而 HTTPS 443 上只有一条针对 `*.example.com` 的 POST 拒绝规则，则该域名走 TLS 透传，不解密、不检查 POST，也不执行规则中的请求头注入。需要限制该域名时，应在 `rules` 中明确指定它。
3. 具体程度只决定由哪组策略管辖，**不重排或筛掉 `rules` 中的规则**。由 `rules` 管辖时，按配置顺序取第一条完整匹配，拒绝动作没有额外优先级。例如，在上述通配拒绝规则后追加同端口的 `docs.example.com` 精确允许规则，双方同级后由 `rules` 管辖，POST 仍由排在前面的通配规则拒绝。全部规则均未完整匹配时拒绝，不再回退到域名或 IP 放行。
4. 对于有效的 HTTP Host 或 HTTPS 域名 SNI，**仅当两组策略都不适用时**，CubeEgress 才按**原目的 IPv4 地址和 TCP 端口**判定。先查 `allow_out_ips`（含运维放行），命中则允许；否则查 `deny_out_ips`，命中拒绝网段则拒绝；均未命中则默认允许。若旧策略缺少 `deny_out_ips`，此时只有显式 IP 授权才能放行。

例如，`allow_out=["api.example.com"]`，只有一条拒绝 `host="api.example.com"`、`path="/admin"` 的规则，未指定 `match.port`。

两种写法对 HTTP 80 的结果相同：同名规则与域名放行的具体程度相同，由 `rules` 管辖。`/admin` 命中拒绝规则，`/other` 因没有规则匹配而被拒绝。两者都不会回退到域名放行。未指定端口的拒绝规则还覆盖已被其他条目牵引的同协议自定义端口。

区别在于 HTTPS 443：

- 显式设置 `match.scheme="http"`：该规则不适用，HTTPS 仍按域名透传，不检查路径。
- 省略 `match.scheme`：该规则也适用于 HTTPS，代理先解密再检查路径。`/admin` 和 `/other` 的结果与 HTTP 相同。

如果只想拒绝 `/admin`，请在拒绝规则后追加相同 `host`、相同 scheme 范围且不限制路径的允许规则。允许规则未指定端口时只覆盖默认端口。

HTTPS 没有有效 SNI 时，不能根据域名放行。如果 `rules` 中有任何规则覆盖该 HTTPS 端口，代理无法排除该规则，因此拒绝连接。允许和拒绝规则都算，此时还看不到方法或路径。只有能排除所有规则，且原目的 IP 和端口有独立 IP 授权时，才允许透传。

## 控制面合并与下发流程

从用户请求到 eBPF map 与 CubeEgress，大致流程如下：

```mermaid
flowchart TD
    A[SDK/API request] --> B[CubeAPI validate & map request]
    B --> C[CubeMaster request]
    C --> D[Merge template CubeNetworkConfig]
    D --> E[Cubelet NetworkRuntime EnsureNetwork]
    E --> F[Separate rules, allow_out_domains, allow_out_ips and deny_out_ips]
    F --> G[Sync versioned sandbox policy to CubeEgress]
    E --> H[Build static IP, resolver and steering entries]
    H --> I[CubeVS AddTAPDevice / UpsertTAPDevice]
    I --> J[Validate unique map keys]
    J --> K[allow_out_v3 / deny_out]
```

### 1. CubeAPI 映射和转发

`POST /sandboxes` 从顶层读取 `allow_internet_access`（不是 `allowInternetAccess`），从 `network` 读取 `allowOut`、`denyOut` 和 `rules`。CubeAPI 校验端口和 scheme 语法以及同端口单 scheme 约束。新增 `allowOut` 域名必须在**请求本身**满足 deny-all，即使模板已关闭互联网访问。CubeMaster 还会校验合并后的策略。以下为 Python 示例：

```python
network={
    "allow_out": ["api.example.com"],
    "deny_out": ["0.0.0.0/0"],
    "rules": [...],
}
```

### 2. CubeMaster 与模板合并

如果模板里也带了 `CubeNetworkConfig`，CubeMaster 会把模板配置和用户请求配置合并：

- `allowInternetAccess`：CubeMaster 使用创建请求传入的 `allow_internet_access`，省略时继承模板值。Python、Node 和 Go SDK 仅在该值为 `false` 时发送此字段，通过这些 SDK 传 `true` 不会覆盖模板的 `false`。
- `allowOut`：把请求列表追加到模板列表后，并按字符串去重。
- `denyOut`：把请求列表追加到模板列表后，并按字符串去重。
- `rules`：请求规则排在模板规则之前，按顺序使用第一条匹配的规则。规则名不能为空或仅含空白，合并后必须唯一。使用相同的 `name` 不会覆盖模板规则；CubeMaster 在合并时拒绝重名策略，请求返回 `400`。

合并后的 `CubeNetworkConfig` 会发给 Cubelet 内置 network runtime，在合并后再次校验跨规则不变量，并下发给 CubeEgress 与 CubeVS。

### 3. Cubelet 下发策略并写入映射表

Cubelet 通过本机管理接口（默认 `:9091`）向 CubeEgress 发送带版本的策略。HTTP 与 stream 必须使用一致的策略。域名放行项**不会**追加到 `rules`。裸域名对应 `80/http` 和 `443/https`，带端口的域名只授权指定组合。创建或更新含域名或规则的策略要求 CubeEgress 可用。

Cubelet 为每个 TAP 写入静态条目，不根据 DNS 应答学习地址：

- `allow_out_v3`：IP/CIDR 与 L4 放行项、按需 DNS 放行项及 TCP 牵引行。域名或不限定主机的规则生成端口哨兵，优先于包括 `<ip>:<port>:tcp` 在内的 IP 放行项，CubeEgress 仍独立判断这些授权。指定单个 IP 的 L7 规则则使用精确的 `(IP, port, TCP)/56` 键。用户为同一 IP、同一端口配置 TCP 放行会与该规则冲突，请求将被拒绝；不限定端口的 IP/CIDR 放行或 UDP 放行可以与之共存。
- `deny_out`：IP/CIDR 拒绝项，关闭互联网访问时包含 `0.0.0.0/0`。

下发代理策略时，Cubelet 复用 CubeVS 生效的沙箱拒绝 CIDR 生成 `deny_out_ips`。该字段随现有 `revision` 下发，计入策略 `digest`，管理接口 `PUT` 与启动时的 `GET /v1/policies/dump` 均携带该字段。节点黑名单只同步到 CubeVS 的 `global_deny_out`，不进入沙箱策略。

## 更新运行中沙箱的策略

`PUT /sandboxes/{sandboxID}/network` **整体替换**运行中沙箱的出站策略。所有字段都放在顶层，包括 `allowInternetAccess`（也接受 `allow_internet_access`），不套 `network`。省略的字段会被清空，不从模板或上次策略继承。

```bash
curl -X PUT "$CUBE_API/sandboxes/$SANDBOX_ID/network" \
  -H 'Content-Type: application/json' \
  -d '{"allowInternetAccess": false, "allowOut": ["api.example.com"], "denyOut": ["0.0.0.0/0"]}'
```

::: warning 省略 `allowInternetAccess` 可能恢复公网访问
省略该字段会撤销沙箱隐式的 `0.0.0.0/0` 兜底拒绝。若未命中其他拒绝规则，即使只想修改 `allowOut`，也可能重新开放公网和内网访问。全局策略不受本次替换影响。仅当新策略含域名规则时，Cubelet 才自动放行已记录的 IPv4 解析器的 UDP/TCP 53。

每次替换都要带上 `"allowInternetAccess": false` 或显式的 `"denyOut": ["0.0.0.0/0"]` 才能保留 deny-all。只有替换策略的 `allowOut` 含域名时才强制要求此兜底，单独配置 `rules` 不要求。
:::

`allowPublicTraffic` 和 `maskRequestHost` 是 CubeSandbox 扩展，E2B 的更新 schema 里没有。

`rules` 接受 CubeEgress 的有序规则数组或 E2B 的 `{host: [{transform: {headers: {...}}}]}` 映射。映射会转换成名为 `e2b-transform-<host>` 的放行加注入规则。由于映射不能指定 `scheme`，键只能是域名或通配符，不能是 IP。要使用 IP Host，请改用规则数组并显式指定 `scheme=http`。拒绝动作、审计级别和其他匹配条件也需要使用数组。

各 SDK 都把整份策略作为一个对象传入：`sandbox.update_network(...)`（Python：`allow_internet_access`）、`sandbox.updateNetwork(...)`（Node：`allowInternetAccess`）或 `sandbox.UpdateNetwork(...)`（Go：`AllowInternetAccess`）。

### 已经建立的连接会怎样

CubeVS 对**每个出站包**都检查 `global_deny_out`，包括已建立的连接。节点应用 `global_deny_out` 变更后，即使沙箱策略版本没变，下一个出站包也按新策略判定。沙箱自身的更新则通过递增 `mvm_meta.policy_version` 触发存量会话的沙箱规则重判。

- **仍然放行且转发路径不变** —— CubeVS 保留会话。
- **不再放行，或判决发生变化**（包括代理 scheme 变化，或在 SNAT 和 L7 之间切换）—— CubeVS 在下一个出站包到达时清理双向会话。TCP 尝试返回 RST，UDP 和 ICMP 直接丢弃。

判决发生变化时选择作废而不是迁移这条流，是因为 SNAT 路径和 L7 路径对回包元组、以及由谁来终结这条 TCP 连接这两件事的理解并不一致。随后的重连会像任何新流一样按新策略判定。

仅修改节点黑名单不会主动关闭空闲的代理连接。**沙箱代理策略更新或删除时，CubeEgress 会主动复核 HTTPS 透传连接**，包括空闲连接，无需等待下一个报文。各 worker 按新策略检查转发路径和原目的地址；确认更新前会关闭不再符合透传条件的连接，包括改为必须 MITM 的连接。这不会统一断开 HTTP 或 MITM 连接：后续请求逐次检查，已升级的 WebSocket 帧不再检查。

代理关闭连接与 CubeVS 删除会话是两件事。如果原 L7 会话仍处于 `CLOSE` 或 `TIME_WAIT`，CubeVS 会拒绝立即复用相同源 IP、源端口、目的 IP 和目的端口的 SYN，避免旧连接的迟到报文影响新连接。客户端可换源端口重连，或等待会话回收。`CLOSE` 的超时为 10 秒，`TIME_WAIT` 视主动关闭方而定，最长为 120 秒；回收器每 5 秒扫描一次。新连接按当前策略判定。

### 策略版本与对账

Cubelet 在持久化或下发前先编译 CubeVS 策略，检查最终 map 容量、代理规则及单次代理请求的大小（上限 1 MiB）。预检失败不变更原策略。

对于涉及 CubeEgress 的更新，Cubelet 先检查代理当前状态，再以更高的恢复版本号保存上一次已提交策略，然后写入代理。只有 **HTTP 与 stream 两侧**的沙箱标识（`policy_id`）、版本号（`revision`）和内容摘要（`digest`）均与目标一致，或两侧均确认删除，才更新 TAP。TAP 更新成功后，Cubelet 才提交新策略。该版本独立于 CubeVS 会话重判版本和节点黑名单。

若首次读取代理状态失败，Cubelet 保留原策略和版本。若代理下发、TAP 更新或最终状态写入失败，Cubelet 尝试恢复原策略；原来没有代理策略时则删除新下发的代理策略。补偿并非原子操作：数据面可能暂时不一致，恢复授权也不能重建已关闭的连接。后台重试未完成的恢复，不会重试失败的替换。如仍需变更，请重新提交完整策略。客户端超时或响应丢失时，不能仅凭超时判断节点是否已提交。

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
    GP -->|Denied while deny_enabled| J[TCP RST / Drop non-TCP]
    GP -->|No match| A1{TCP steering sentinel?}
    A1 -->|Yes| M[Mark and redirect to cube-dev ingress]
    A1 -->|No| L{Real destination in allow_out_v3?}
    L -->|Targeted steering| M
    L -->|IP grant| Q[TCP/UDP/ICMP NAT]
    L -->|No| D1{deny_out match?}
    D1 -->|Yes, TCP| J
    D1 -->|Yes, non-TCP| K[Drop]
    D1 -->|No| Q
    Q --> R[Redirect host NIC]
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

1. TCP **先查** `(0.0.0.0, port, TCP)/56`。只有专用牵引哨兵才算命中。普通最长前缀结果（例如 `0.0.0.0/0`）不是哨兵，不能在这一步放行或牵引。
2. 未命中时再查真实的 `(目的 IP, 端口, 协议)`。非 TCP 从这一步开始。指定 IP 的 `/56` 牵引行只重定向该 TCP 目标；否则精确 L4 或最长 IP/CIDR 放行项允许直接 SNAT。
3. 若仍未命中，匹配 `deny_out[ifindex]` 时拒绝，否则默认直接 SNAT。

对于被拒绝的包：

- TCP：CubeVS 会尽量原地构造一个 TCP RST 回给沙箱，所以用户态通常看到的是 `Connection refused` 或连接立即失败，而不是长时间 timeout。
- UDP/ICMP：直接丢弃。

::: tip TCP 非 SYN 无 session 的处理
对 TCP 出站 NAT 来说，只有 `SYN && !ACK && !FIN && !RST` 的首包才能创建新 session。后续 TCP 包必须能在 `egress_sessions` 中查到已有 session。若沙箱发出一个非 SYN 的 TCP 包但没有 session，CubeVS 会返回 TCP RST，而不是为它新建连接。

这个逻辑发生在 `from_cube` 方向。`from_world` 方向只对已有 `ingress_sessions` 做回包反向 NAT，没有命中的包通常放行给内核继续处理，而不是执行出站策略拒绝。
:::

### 5. 静态 L7 代理牵引路径

CubeVS 为牵引报文打标并重定向到 `cube-dev` ingress。宿主机 TPROXY 将 `0xCE010000` 送至 HTTP `:8080`，`0xCE020000` 送至 HTTPS `:8443`。这些是代理监听端口，不是原目的端口。

### 6. 普通 NAT/session 路径

不进入 L7 牵引的 TCP/UDP/ICMP 会走 CubeVS NAT/session：

- TCP：只有 SYN 首包创建 session；后续包更新 TCP conntrack 状态。
- UDP：首个出站包创建 `UNREPLIED` session，收到回包后进入 `REPLIED`。
- ICMP：只处理 Echo Request，identifier 用作类似端口的 session key。

SNAT 会把沙箱内部源地址 `169.254.68.6` 改写为宿主机可路由的 SNAT IP，并分配动态源端口，然后重定向到宿主机网卡。

## 静态 L7 端口牵引与 CubeEgress 域名校验

CubeVS **不再在 eBPF 中执行 DNS 拦截或 IP 学习**。域名策略（`allow_out` 域名与 `network.rules`）完全由 **CubeVS 静态端口牵引 + CubeEgress 协议层强制校验** 端到端实现：

1. **沙箱 DNS 走普通 NAT**：存在域名规则时，Cubelet 为实际使用的 IPv4 解析器放行 UDP/TCP 53。DNS 应答不产生 IP 授权。
2. **HTTP（`:8080`）**：按 Host 判断；由 `rules` 管辖时再检查方法和路径。
3. **HTTPS（`:8443`）**：stream 监听器预读 ClientHello SNI。由域名授权或沙箱 IP 策略放行时，代理原样透传 TLS，保留上游证书和 mTLS。由 `rules` 管辖时，通过条件式 PROXY 协议（OpenResty 补丁 `0003`）转至 `127.0.0.1:18443` 做 MITM，保留客户端与原目的地址。只有 MITM 路径才能检查 `Host == SNI`、检查路径并注入凭证。不会向上游发送 PROXY 头。
4. **上游连接**：对于 HTTP、HTTPS MITM 和 HTTPS 透传（含独立 IP 授权），CubeEgress 均连接沙箱的原目的 IPv4 地址和端口。

::: warning 域名匹配不等于验证目标归属
CubeEgress 不解析域名，也不验证域名是否解析到目的 IP。即使连接的是无关服务器，客户端也能声明获准的 HTTP `Host` 或 HTTPS 透传 SNI，匹配成功不能证明服务器属于该域名。HTTPS MITM 仍按原始 SNI 校验上游证书。
:::

## 哪些流量会进入 CubeEgress

| 流量 | 是否进入 CubeEgress | 原因 |
| --- | --- | --- |
| 命中端口哨兵的 TCP | 是 | 即使同时命中沙箱 IP 放行项。 |
| 命中指定 IP 牵引行的 TCP | 是 | 该行不影响同端口的其他目标。 |
| 未命中牵引的 TCP | 否 | 由 CubeVS 按 IP 放行、拒绝项和默认行为判定。 |
| 发往 DNS 的 UDP/53 | 否 | 沙箱策略放行后走普通 NAT。 |
| UDP/ICMP（含 UDP/443 QUIC/HTTP3） | 否 | L7 端口牵引仅作用于 TCP。CubeVS 按直连 IP 策略判定，启用 deny-all 时拒绝未另行放行的流量。 |
| 被 `global_deny_out` 拒绝的流量 | 否 | 在进入沙箱规则前即被 CubeVS 拒绝。 |
| `from_world` 回包 | 否 | 回包方向按 session 做反向 NAT。 |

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

配合 `allow_internet_access=False` 时，访问流程是：

1. Cubelet 向 CubeEgress 下发规则，在 `allow_out_v3` 写入 HTTPS 哨兵 `(0.0.0.0, 443, TCP)/56`，并在 `deny_out` 写入 `0.0.0.0/0`。
2. 沙箱通过普通 UDP/53 NAT 解析 `api.example.com` 并发起 TCP/443 连接。
3. `from_cube` 命中哨兵，打 mark `0xCE020000` 并重定向到 `cube-dev`。
4. TPROXY 将连接送至 `:8443`，匹配的 HTTPS 规则选择 `127.0.0.1:18443` 上的 MITM。
5. CubeEgress 校验 `Host == SNI` 并匹配规则。连接原目的 IPv4 地址的 443 端口后，代理先校验 `api.example.com` 的上游证书，再转发请求。

## 常见配置示例

以下示例假设业务流量和解析器均未命中节点黑名单。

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
- 纯离线沙箱不自动开放 DNS。请核对节点的 `operator_allow_out`，它仍可放行特定目标。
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

- 两个域名放行项共用 `allow_out_v3` 中 TCP/80 和 TCP/443 的哨兵。CubeEgress 检查 HTTP Host 或 TLS SNI，将放行的流量转发至原目的 IPv4 地址和端口。
- HTTPS 不解密，直接透传。其他域名被拒绝；未牵引且未另行放行的流量由 deny-all 拒绝。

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
    sb.commands.run("curl -s -X POST https://api.deepseek.com/v1/chat/completions")
```

效果：

- `allow_out_v3` 的 TCP/443 哨兵将 HTTPS 送往 `:8443`，规则要求转到内部 MITM。
- CubeEgress 校验 SNI、`Host == SNI`、`method` 和 `path` 后，连接原目的 IPv4 地址和端口并校验上游证书。

### 示例 6：拒绝域名

在 HTTP 阶段拒绝会返回 403，在 stream 阶段拒绝则可能在 HTTP 之前断开连接：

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

- 虽然 `action.allow=False`，但 `(443, https)` 仍会被静态牵引至 CubeEgress。
- SNI 选中 HTTPS 检查。TLS 握手成功后，CubeEgress 匹配 deny 规则，返回 HTTP 403 并记录审计日志。

### 示例 7：混合静态 IP allow、域名 allow 和 L7 rules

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
            "1.1.1.1/32",        # 静态直连 IP 服务
            "downloads.example.com",
        ],
        "deny_out": ["203.0.113.0/24"],
        "rules": rules,
    },
) as sb:
    sb.commands.run("curl -X POST https://pay.example.com/api/payments/create")
```

效果：

- `1.1.1.1/32` 在未牵引端口上允许直接 SNAT。TCP/80 和 TCP/443 上仅在域名授权和 `rules` 都不适用时，CubeEgress 才可使用此授权。
- `downloads.example.com` 在 80 按 HTTP Host 过滤，在 443 按 SNI 透传。
- `pay.example.com` 在 CubeEgress 中由 `allow_payment_api` 判定（TCP/443 仅放行 `POST /api/payments/*`）。
- 直连或代理回退到 IP 策略时，deny-all 已覆盖 `203.0.113.0/24`，除非先命中 IP 放行项。

## 行为速查表

除非另有说明，假设未命中全局规则，也没有其他放行项。域名示例假设已启用 deny-all 且 DNS 可用。牵引不依赖沙箱 DNS 查询。

| 配置 | 目标 | 结果 |
| --- | --- | --- |
| 节点 `operator_allow_out=["10.20.0.5:443:tcp"]`，沙箱对同一目标有 L7 规则 | TCP `10.20.0.5:443` | 仍由 CubeEgress 执行 L7 规则。 |
| 启用全局黑名单 `deny_out=["10.0.0.0/8"]`，运维或沙箱放行 `10.20.0.5` | `10.20.0.5` | 拒绝，节点黑名单优先。 |
| `allow_internet_access=False`，无域名规则 | 默认或自定义 IPv4 解析器 UDP/TCP 53 | 不自动放行。 |
| `allow_internet_access=True`，无 `allow_out`/`deny_out`/`rules` | 普通公网 IP | 默认允许，走 NAT。 |
| `allow_internet_access=False`，无 allow | 任意公网 IP | 被 `0.0.0.0/0` 拒绝。TCP RST，非 TCP drop。 |
| `allow_internet_access=False` + `allow_out=["1.1.1.1"]` | `1.1.1.1` | 命中静态 `allow_out_v3`，走 NAT。 |
| `allow_internet_access=False` + `allow_out=["api.example.com"]` | `api.example.com` 的 TCP/80 或 TCP/443 | CubeEgress 检查 Host 或 SNI，将放行的流量转发至原目的地址。 |
| `allow_internet_access=False` + `allow_out=["203.0.113.10:993:tcp"]` | `203.0.113.10` | 只放行 TCP 993，走 NAT。其他端口、UDP 和 ICMP 被拒绝。 |
| `allow_out=["api.example.com"]` + `api.example.com` 的 HTTPS 规则 | TCP/443 | 双方同级，按 `rules` 判断。路径不匹配则拒绝，不透传。 |
| `allow_out=["api.example.com"]` + `*.example.com` 的 HTTPS 规则 | `api.example.com:443` | 精确放行优先，在 `:8443` 按 SNI 透传。 |
| `allow_internet_access=False` + `rules` 中有 `sni="api.example.com"` | `api.example.com` 的 UDP/443（QUIC）或 ICMP | 拒绝：L7 端口牵引仅作用于 TCP。 |
| `allow_internet_access=True` + `allow_out=["api.example.com"]`，无论是否配置 `rules`（无 deny-all） | - | 返回 `400 Bad Request`（域名放行项要求 deny-all）。 |
| `allow_internet_access=True` + 仅一条 `api.example.com` 的 HTTPS 规则（无 deny-all） | 访问未被拒绝的公网 IP：TCP/443 的 SNI 为 `other.example.com`，另访问 TCP/22 | CubeEgress 默认允许 443 上的 TLS 透传；CubeVS 允许 TCP/22 直出。 |
| 同一条规则 + `deny_out=["203.0.113.0/24"]` | 访问 `203.0.113.10:443`，SNI 为 `other.example.com` | CubeEgress 拒绝，除非沙箱或运维 IP 放行项覆盖该地址和 TCP 端口。 |
| `deny_out=["203.0.113.0/24"]` | `203.0.113.10` | 若未先命中 allow，则拒绝。 |
| `allow_out=["203.0.113.10"]` + `deny_out=["203.0.113.0/24"]` | `203.0.113.10` | `allow_out_v3` 优先，允许。 |
| `allow_out=["*.example.com"]` | `example.com` | 不匹配。 |
| `allow_out=["*.example.com"]` | `api.example.com` | 匹配。 |

## 观测与排障

### 查看 CubeVS map

`cubevsmapdump` 是宿主机侧查看 CubeVS 业务 map 的工具。发布/安装包会把它安装到正常命令路径中，部署节点上直接使用即可：

```bash
sudo cubevsmapdump --list-maps
sudo cubevsmapdump --map global_deny_out
sudo cubevsmapdump --map ifindex_to_mvmmeta,allow_out_v3,deny_out
sudo cubevsmapdump --ifindex tapxxx --map ifindex_to_mvmmeta,allow_out_v3,deny_out
```

常用字段：

| 字段 | 含义 |
| --- | --- |
| `global_deny_out` | 节点 `common.global_egress_policy.deny_enabled: true` 时为显式配置的 `deny_out` 网段，否则为空（省略、`null` 或 `[]` 均不拦截任何网段）；优先于所有沙箱策略（含 `operator_allow_out` 和 L7）。 |
| `ifindex_to_mvmmeta[].policy_version` | 触发会话重判的策略版本，不保存牵引表。 |
| `allow_out_v3` | 检查 TCP 端口哨兵、定向 `/56` 牵引行以及普通 IP/CIDR 或 L4 放行项。 |
| `deny_out` | 生效的沙箱拒绝 CIDR：五条内置项，加上用户配置或关闭互联网访问时的 `0.0.0.0/0`。 |

### 查看服务状态与 CubeEgress 健康检查

`/admin/v1/health` 用于检查进程存活。请使用 `/admin/v1/ready` 检查 HTTP 和 stream 是否都已完成初始化；任一侧未就绪时返回 503。两侧默认通过容器内的 Unix 域套接字同步，不再占用宿主机的 9092 端口。

```bash
sudo systemctl status cube-sandbox-cubelet.service
sudo systemctl status cube-sandbox-cube-egress.service
sudo systemctl status cube-sandbox-cube-egress-net.service
curl -i http://127.0.0.1:9091/admin/v1/health
curl -i http://127.0.0.1:9091/admin/v1/ready
sudo systemctl restart cube-sandbox-compute.target
```

### 在本地验证引流与升级

在支持 eBPF/TC 和 TPROXY 的一次性 Linux Docker 测试机上，从仓库根目录执行：

```bash
make -C CubeEgress test-tproxy IMAGE_TAG=local-test
```

测试使用 `--network none` 的特权容器和独立的 bpffs，以 veth 对模拟虚拟机网卡。它清理旧 DNS 学习条目，保留 TAP 和内核策略表，停止 CubeEgress，在停机期间申请引流第 9 个端口，再启动新的代理进程。测试通过本地 HTTP 服务返回 Cubelet 网络控制器导出的策略，验证以下行为：

- 策略尚未加载时，`/admin/v1/health` 返回 200，`/admin/v1/ready` 返回 503。已引流的 HTTP 请求返回 403，即使目的地址命中独立 CIDR 放行项也不直连。
- **离线失败的更新不会自动生效。** 代理重启并完成对账后，第 9 个端口仍按旧 CIDR 授权走 SNAT。只有显式重试成功后，该端口的流量才改由 CubeEgress 转发至原目的地址。

测试还覆盖 MITM 和按策略撤销连接。可设置 `CUBE_TEST_STREAMS=4096` 增加空闲 HTTPS 透传连接数（默认 16，范围 1–4096）。另有 16 条连接专门验证同一四元组在回收前被拒、回收后按新策略重连。测试不覆盖真实集群滚动升级。

## 平台全局出网策略

计算节点在 `Cubelet/dynamicconf/conf.yaml` 中支持两项互补的节点本地出网控制：

- **全局黑名单（`common.global_egress_policy` → `global_deny_out`）**：在所有沙箱策略（含 `operator_allow_out`、沙箱 DNS 放行、用户 `allow_out` 和 CubeEgress L7）**之前**逐包判定，命中即拦截并撤销已有会话。仅当 `deny_enabled: true` 时对 `deny_out` 中显式配置的 IPv4 CIDR（最多 512 条）生效；`deny_enabled: false` 时 `deny_out` 不生效，且省略 `deny_out`、设为 `null` 或 `[]` 均表示无任何 CIDR 生效。默认打包的 `Cubelet/dynamicconf/conf.yaml` 已预填 14 条 RFC 6890 特殊用途 IPv4 网段且 `deny_enabled: false`。系统不会自动将宿主机地址加入黑名单。Cubelet 自动热重载 `common.global_egress_policy`，无需重启（校验失败时会拒绝加载并继续保持上一份有效配置）。
- **节点级运维放行（`common.operator_allow_out`）**：在运行时自动合入该节点每个沙箱的 `allow_out_v3`（不持久化为用户策略），最多 512 条，支持 IPv4 CIDR（如 `10.200.0.0/24`）及端口级 IPv4 目标（`<ip>[/32]:<port>:tcp|udp`、`<ip>[/32]:icmp`）。这些沙箱授权不会绕过牵引或覆盖已启用的 `global_deny_out`。修改 `common.operator_allow_out` 后需重启 Cubelet；对于已有版本的存量沙箱，还需替换策略或重建沙箱才能应用变更。

::: warning 强烈建议核验后按节点开启全局黑名单保护
是否执行全局黑名单由各计算节点 `Cubelet/dynamicconf/conf.yaml` 中的 `common.global_egress_policy.deny_enabled` 控制，默认为 `false`（关闭时 `global_deny_out` 为空）。开启前请确保 `deny_out` **不覆盖**节点必需访问的 DNS 服务器与 `operator_allow_out` 目标。**强烈建议先在金丝雀节点将 `deny_enabled` 设为 `true`（热重载无需重启 Cubelet），验证通过后再推广到全部节点**。
:::

### 在 `Cubelet/dynamicconf/conf.yaml` 中配置

```yaml
common:
  default_dns_servers:
    - 10.96.0.10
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

修改 `Cubelet/dynamicconf/conf.yaml` 后，文件事件会触发热加载。校验通过后，Cubelet 立即将 `common.global_egress_policy` 同步到 `global_deny_out`。文件检查和 Map 对账各自每 10 秒执行一次，分别兜底漏掉的文件事件、同步失败及 Map 内容漂移。两者独立运行，10 秒不是生效时限。发布或回滚后请核对实际 Map：

```bash
# 1. 修改前备份当前节点配置
sudo cp /usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml /tmp/cubelet-conf.yaml.bak

# 2. 编辑 Cubelet/dynamicconf/conf.yaml 中的 common.global_egress_policy

# 3. 检查本机 eBPF map 实际生效规则
sudo cubevsmapdump --map global_deny_out

# 4. 如需回滚，直接覆盖还原备份文件（自动热生效）
sudo cp /tmp/cubelet-conf.yaml.bak /usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml
```

### 一键部署与 Helm 配置说明

全局黑名单只由各计算节点 `Cubelet/dynamicconf/conf.yaml` 中的 `common.global_egress_policy` 管理。一键部署（含混合部署）、Helm 和容器环境变量均不接受黑名单覆盖参数。

- **升级、容器重建与完整重装**：一键 `--mode=upgrade`、Kubernetes 升级与容器重建均保留原节点完整策略，不与新包逐字段合并（其中一键 `--mode=upgrade` 会同时保留 `common.default_dns_servers` 与 `common.operator_allow_out`，而 `--mode=install` 会将 `conf.yaml` 重置为打包默认值）。仅在没有旧文件或缺少整个策略块时使用打包默认值（关闭，预填 14 条 IPv4 网段）。已有策略中省略 `deny_out`、设为 `null` 或 `[]` 始终不拦截任何网段。只关闭开关并保留列表时，设置 `deny_enabled: false`。
- **新节点和节点替换**：Kubernetes 依赖原节点的 toolbox hostPath，直接启动容器也需持久化配置。策略不会跨节点同步。若要求从首个业务沙箱起执行黑名单，请在允许调度前配置并核对 `sudo cubevsmapdump --map global_deny_out`。回退到不支持该功能的旧版本前请单独备份配置。
- **运维放行列表**：一键部署请直接编辑 `Cubelet/dynamicconf/conf.yaml` 中的 `common.operator_allow_out`（一键 `--mode=upgrade` 会自动保留 `common.global_egress_policy`、`common.default_dns_servers` 与 `common.operator_allow_out`）。直接启动容器支持 `CUBE_SANDBOX_OPERATOR_ALLOW_OUT`（未设置时保留 `conf.yaml` 原值，传入 `""` 或 `"[]"` 清空为 `[]`）。Helm 升级请在 `runtime-values.yaml` 中保留 `cubeNode.operatorAllowOut`，指定新列表即全量替换，使用 `[]` 清空。

### 更换平台 DNS

**使用旧平台 DNS 构建的内存快照模板需要重建。** 从旧快照恢复时，沙箱会沿用快照中的 `/etc/resolv.conf`。即使 Cubelet 已加载新的默认 DNS，用旧模板新建沙箱仍会使用旧地址。

1. **先核对 `deny_out` 覆盖范围。** 在新旧 DNS 并存期间，确保 `common.global_egress_policy.deny_out` 未覆盖新旧任一 IPv4 解析器（在配置域名或 L7 域名规则时，Cubelet 会自动将每个沙箱生效的 IPv4 解析器 TCP/UDP 53 写入沙箱 `allow_out_v3`）。
2. **更新默认 DNS 并重建模板。** 修改各计算节点的 `common.default_dns_servers`，或更新 Helm 的 `cubeNode.dns.sandbox.nameservers`。确认新配置生效后，重建依赖旧平台 DNS 的内存快照模板。要继续继承平台 DNS，构建时不要指定 `--dns`。
3. **验证并切换业务。** 用新模板创建沙箱，检查 `/etc/resolv.conf` 并实际解析业务域名。验证通过后，将业务切换到新模板，逐步替换仍使用旧 DNS 的沙箱。
4. **最后下线旧解析器。** 确认不再使用旧模板，且运行中或暂停后可能恢复的沙箱均不再依赖旧 DNS，再下线旧解析器；如需在节点层面显式阻断旧解析器 IP，可将其 `/32` 加入 `common.global_egress_policy.deny_out`。

## 从 v0.9.0 及之前版本升级（全局黑名单影响与生产升级方案） {#upgrade-from-v0-9-0}

新版本引入了由各计算节点本地 `Cubelet/dynamicconf/conf.yaml`（`common.global_egress_policy`）管理、Cubelet 在 eBPF 数据面强制执行的**平台全局出网黑名单（`global_deny_out`）**，并扩展了节点本地 `common.operator_allow_out` 以同时支持 IPv4 CIDR 和端口级 IPv4 目标。建议在升级前评估以下影响并按生产分阶段方案推进。

### 全局黑名单与节点放行的行为变化

| 维度 | `v0.9.0` 及之前 | 新版本 | 生产影响与注意点 |
| --- | --- | --- | --- |
| **沙箱 DNS 授权** | 沙箱配置域名或 L7 域名规则时，Cubelet 将节点默认 DNS 加入沙箱 `allow_out_v3` | 仅域名放行项或域名规则触发对生效 IPv4 解析器（默认或自定义）的 UDP/TCP 53 自动放行 | 开启 `deny_enabled: true` 前，核对 `common.global_egress_policy.deny_out` 不覆盖节点必需访问的解析器 |
| **节点本地 `operator_allow_out`** | `common.operator_allow_out` 支持 IPv4 CIDR 并合入每个沙箱的 `allow_out_v3`（不绕过 L7） | 全新安装与升级均支持；新增 `<ip>[/32]:<port>:tcp\|udp` 和 `<ip>[/32]:icmp` 端口级规则，继续合入沙箱级 `allow_out_v3`（不绕过 L7） | 开启 `deny_enabled: true` 前，确保 `deny_out` 排除必需的 `operator_allow_out` 目标 |
| **全局黑名单生效时机** | 仅依赖内置非公网网段或沙箱级策略 | 各节点本地 `common.global_egress_policy` 仅对显式配置的 `deny_out` 网段生效（打包 `conf.yaml` 默认预填 14 条 RFC 6890 网段；省略/`null`/`[]` 均为空），并由 `deny_enabled` 控制是否执行（默认 `false`） | 升级期各节点默认不开启黑名单，支持**按单节点金丝雀灰度**热开启，降低全集群一刀切风险 |

### 节点本地 `operator_allow_out` 与沙箱 DNS 放行行为

#### 1. 节点本地 `operator_allow_out`

- **全新安装与升级均支持**：在 `Cubelet/dynamicconf/conf.yaml`（或 Helm `cubeNode.operatorAllowOut`）配置最多 `512` 条 IPv4 CIDR 或端口级目标（`<ip>[/32]:<port>:tcp|udp`、`<ip>[/32]:icmp`）。
- **生效时机**：Cubelet 启动时读取列表，在创建沙箱、替换策略或迁移无版本的旧策略时合入。已安装的授权以 `operatorAllowOut` 独立于用户策略保存。重启和更新失败后的恢复会重放该快照，包括已从节点配置中移除的授权。
- **与 L7 及全局黑名单的优先级**：
  - 因为合入沙箱级 `allow_out_v3`，CubeEgress L7 规则继续保持优先（若 `operator_allow_out` 某条 TCP 端口规则与沙箱 L7 规则重合同一 `(ip, port)`，自动让位于 L7）。
  - 开启 `common.global_egress_policy.deny_enabled: true` 后，`global_deny_out` 优先于沙箱级 `allow_out_v3`（含 `operator_allow_out`）。请合理收窄 `deny_out` 网段，避免覆盖需要通过 `operator_allow_out` 访问的 IPv4 地址。

#### 2. 沙箱 DNS 放行（平台默认 DNS 与自定义 DNS）

- Cubelet 在沙箱创建时将生效的 IPv4 DNS（平台 `common.default_dns_servers` 或自定义解析器）记录在 `dnsAllowOutCIDRs` 中。仅当 `allow_out` 含域名或 `host` / `sni` 指定域名（含 `*`）时，才自动将 `<ip>:53:udp` 与 `<ip>:53:tcp` 写入沙箱级 `allow_out_v3`。同时省略 `host` 和 `sni` 的规则本身不触发 DNS 放行。替换策略时移除最后一个域名目标会撤销隐式授权。IPv6 DNS 会跳过不写入。
- 放行粒度**仅限 UDP 53 和 TCP 53**，不会放通 DNS 宿主机上的其他端口。若业务同时访问该 IP 的其他服务端口（如 `80`/`443`），请通过 `operator_allow_out` 或沙箱 `allow_out` 显式放行。
- 因为 `global_deny_out` 优先于沙箱级 `allow_out_v3`，节点开启 `deny_enabled: true` 时需确保 `common.global_egress_policy.deny_out` 不覆盖必需访问的 DNS 解析器 IP。

### 升级兼容性

#### 默认放行的适用范围 {#default-allow-scope}

与 `v0.9.0` 一样，只要 `allow_out` 不含域名，新建或替换含 `rules` 的策略就不要求 deny-all。**同一份配置在新版中可能牵引更多流量。**

- **未牵引的流量**仍由 CubeVS 按 IP 放行和拒绝项判定，均未命中时默认放行。指定 IP Host 的 HTTP 规则只牵引该 IP 和端口，本身不会牵引同端口的其他目的地址。
- **已牵引的流量**具有有效 HTTP Host 或 HTTPS 域名 SNI 时，只有 `rules` 和域名放行项都不适用才回退到沙箱 IP 策略。由 `rules` 管辖后，明确拒绝或没有规则完整匹配均不再回退。HTTPS 无有效 SNI 时，必须有显式 IP 授权且无规则覆盖该 HTTPS 端口才能透传。

例如，开启互联网访问，只配置一条 TCP/443 上 `sni="api.example.com"` 的 HTTPS 规则。在 `v0.9.0` 中，若 `other.example.com` 的目的 IP 不在该规则通过 DNS 学到的地址中，连接可能默认直出。新版会牵引**所有目的地址**的 TCP/443。SNI 为 `other.example.com` 时，未被拒绝的公网 IP 仍可访问，但改为经代理透传 TLS；`10.0.0.8` 等私网地址则需要显式 IP 授权。牵引端口不支持任意 TCP 协议。

::: warning 从 DNS 学习版本升级是单向迁移
配套升级 Cubelet、CubeVS 和 CubeEgress。使用 `CubeEgress/Dockerfile` 构建的镜像，其中 OpenResty 包含 `0003`（按连接启用 PROXY 协议）、`0004`（关闭失去授权的透传连接）和 `0005`（透明监听不可用时阻止启动）补丁。只替换 Lua 文件不足以完成升级。

如果 `nginx -t` 报 `setsockopt(IP_TRANSPARENT)` 失败，请检查内核是否支持透明代理，以及容器启动进程是否具备 `CAP_NET_ADMIN` 或 `CAP_NET_RAW`。普通监听套接字无法接收 TPROXY 引流的流量。

如果策略尚无版本号，或 TAP 元数据丢失，Cubelet 在恢复引流前会先清理旧授权。依赖代理的沙箱临时拒绝外部出站，直到 HTTP 和 stream 都确认目标策略；期间已有连接可能中断。纯 IP 策略可直接恢复。

恢复时会移除旧的 `域名:端口:tcp`、`域名:端口:udp` 和 `域名:icmp` 放行项，保留合法的 IP 授权（包括 `IP:icmp`）。不会将原始 TCP 自动视为 HTTP 或 HTTPS。升级前请核对策略和模板，按实际应用选择协议，或显式按 IP 和协议放行。不支持回滚至 DNS 学习版本。

恢复其他条件合法的旧 `rules` 时，Cubelet **不会自动补上 deny-all**。Clone 或快照恢复不会仅因 `rules` 缺少 deny-all 而失败。节点迁移不会改写 CubeMaster 保存的创建规格。若其中仍有旧域名 L4 授权，校验仍可能失败。此时请在克隆或创建快照前，完整替换运行中沙箱的策略并核对已保存的规格。

升级前还要检查 `rules`：IP Host 必须显式指定 `scheme=http`，SNI 不接受 IP，明文 HTTP 不能指定 SNI。需要检查 HTTPS 路径时请使用证书覆盖的域名。仅需放行 TCP 时可使用 `allow_out` 的 `192.0.2.7:443:tcp` 写法，但它不会检查 HTTP 内容。

如果剩余策略仍无法编译，例如违反上述组合限制或同一端口混用 HTTP 和 HTTPS，Cubelet 不会跳过单条规则，而是对该沙箱安装 `deny_out=["0.0.0.0/0"]`，清理其代理策略并记录 `quarantining incompatible policy`。其他沙箱可继续恢复。原配置仅保存在该沙箱状态的 `quarantinedPolicy` 中，不参与下发；请按日志中的沙箱 ID 修正配置并提交完整替换策略。单纯重启不会解除隔离。

若 CubeEgress 启动时记录 `rejecting invalid policy for`，它会撤销对应沙箱的旧授权。对已隔离的版本化策略，重放相同版本不能恢复授权；请通过 Cubelet 下发修正后的完整策略，确保 `revision` 高于被隔离的版本。版本冲突或策略存储故障仍会阻止 CubeEgress 就绪。
:::

- **节点本地 `operator_allow_out` 与 L7 规则**：一键升级（`--mode=upgrade`）会在覆盖前备份旧 `Cubelet/dynamicconf/conf.yaml` 并自动保留 `common.global_egress_policy`、`common.default_dns_servers` 和 `common.operator_allow_out`（`--mode=install` 会重置为安装包默认值）；Helm 升级请在 values 中保留 `cubeNode.operatorAllowOut`。更精确的 L7 规则仍走 CubeEgress。可按需将原有宽 CIDR 收窄为 `<ip>:<port>:tcp|udp` 或 `<ip>:icmp`。
- **存量沙箱的 DNS 放行**：启动时重放已保存的 IP 授权，迁移时即使移除了最后一个旧域名，解析器授权也可能保留。完整替换时，Cubelet 根据新策略中的域名目标重新计算隐式 UDP/TCP 53 授权，使用 `dnsAllowOutCIDRs` 记录的解析器，列表为空时回退到节点默认 DNS。
- **HostPort 长连接**：`v0.9.0` 及之前版本可以在收到后续流量时重建已超时回收的端口映射会话。新版要求客户端重新建立 TCP 连接，即使 `global_deny_out` 为空也一样。需要长时间保持空闲连接时，请将 TCP keepalive 的首次探测时间和探测间隔设为小于 3 小时，并确保客户端能够断线重连。

### 生产升级方案（`v0.9.0` 及之前 → 新版本）

生产环境严格遵循**「先盘点配置 → 再分批滚动计算节点（保持 `deny_enabled: false`）→ 最后按节点灰度开启黑名单」**三阶段推进。即使关闭节点黑名单，策略迁移期间连接仍可能中断。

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
   - 检查本机 eBPF Map：`sudo cubevsmapdump --map global_deny_out` 与 `Cubelet/dynamicconf/conf.yaml` 一致；
   - 实测业务链路：确认离线沙箱没有隐式 DNS 放行项，再添加域名规则验证域名解析及 CubeEgress L7 代理/凭证注入。验证本机 `operator_allow_out` 目标可达，并抽检存量恢复沙箱连通性。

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
