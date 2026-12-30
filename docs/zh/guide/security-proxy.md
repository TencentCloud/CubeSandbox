# 出网安全代理（过滤与凭证注入）

Cube Sandbox 在每台宿主机上部署一个透明出网代理 —— **CubeEgress** ——
按 L7 规则对经过代理的出方向 HTTP/HTTPS 请求放行、拒绝或在转发前重写。

::: warning 全局黑名单优先于 L7 策略
CubeVS 会在沙箱策略（含 `operator_allow_out`、沙箱 `allow_out` 和 CubeEgress L7）之前检查 `global_deny_out`。
当节点启用 `common.global_egress_policy.deny_enabled: true` 时，命中 `global_deny_out` 的流量会被直接拦截，即使沙箱策略或 L7 规则允许。
节点本地 `common.operator_allow_out` 会合入沙箱级 `allow_out_v3`，不会绕过 CubeEgress L7 规则。
详见[平台全局出网策略](./network-policy.md#平台全局出网策略)。
:::

下文示例假设目标未被 `global_deny_out` 拦截，且沙箱能访问 DNS 服务器。当沙箱策略包含域名或 L7 域名规则时，Cubelet 会将沙箱实际生效的 IPv4 DNS（平台默认或显式自定义）追加到沙箱级 `allow_out_v3` 的 TCP/UDP 53；节点启用全局黑名单时，请确保 `global_deny_out` 不覆盖节点必需访问的 DNS 服务器。

代理提供三类核心能力，全部由"创建沙箱时携带的同一份规则列表"驱动：

- **域名过滤** —— 按 SNI / Host / 方法 / scheme / 路径放行或拒绝
- **凭证注入** —— 自动追加固定 header（典型场景是
  `Authorization: Bearer …`），密钥不进沙箱
- **访问审计** —— 将代理决策和 TLS 握手失败事件记录到主机本地的 JSONL 审计日志

上游 `proxy_read_timeout` / `proxy_send_timeout` 为 2h（与 CubeProxy
同量级）。`proxy_connect_timeout` 仍是 10s。

出方向 WebSocket 连接（`ws://` 和 `wss://`）使用 HTTP 和 HTTPS
listener。代理对初始 HTTP 握手应用 L7 规则，升级成功后转发 WebSocket
帧。其他协议的 `Upgrade` 请求头不会转发。两小时超时限制的是相邻读写
操作之间的空闲时间，而不是连接总时长。

过滤其他升级请求头依赖上游遵守 HTTP 升级协商规则。如果客户端发送了
`Upgrade` 请求头，而上游未经协商就返回 `101 Switching Protocols`，
nginx 仍可能切换为隧道。切换后的流量不会再经过 L7 规则检查。

## 宿主机内核

CubeEgress 要求计算节点 Linux 内核版本不低于 **5.4.259**。
CubeVS 在 L7 TCP 报文（含 SYN）上写入 `skb->mark`，并通过
`bpf_redirect(BPF_F_INGRESS)` 把报文重定向到 `cube-dev`。宿主机 TPROXY
按该 mark 匹配，再把连接交给 CubeEgress。上游 Linux 5.4.259 会在这次
重定向后保留 `skb->mark`。更早的 5.4 内核，包括未打该补丁的
OpenCloudOS `5.4.241`，会在 `skb_scrub_packet` 里清掉 mark，TPROXY
因此不会触发。5.10、6.6 等后续系列已经保留该 mark。5.4 主机需要满足
`uname -r` **≥ 5.4.259**，或使用包含同一处 mark 保留补丁的发行版内核。
发行版内核打上该补丁后，`uname -r` 仍可能显示 `5.4.241`，因此不能只看
版本号。

## 拦截链路

CubeEgress 是一个 host-network 容器，在面向沙箱的 IP 上 bind 两个
TPROXY listener —— 8080 上的 HTTP listener 和 8443 上的 HTTPS
listener。哪些流量进哪个 listener，由每条规则声明的 port/scheme
映射决定（见[自定义 L7 端口](#自定义-l7-端口)），而不再绑定固定的
目的端口：

```
sandbox ──→ cube-dev (主机网卡)
              │
              ├─ eBPF (mvmtap) 按 allow_out_v3 里的 (host, port)→scheme
              │     映射,在出方向 SYN 上打 skb->mark (HTTP 或 HTTPS)
              │
              ├─ iptables mangle/PREROUTING -m mark -j TPROXY
              │     HTTP mark  → 192.168.0.1:8080  (HTTP)
              │     HTTPS mark → 192.168.0.1:8443  (HTTPS)
              │
              ▼
        CubeEgress (OpenResty + lua)
              │
              ├─ ssl_certificate_by_lua → 按客户端 SNI 现场签发
              │                            一张 leaf 证书,签名链根
              │                            是 CubeEgress 的 root CA
              │                            (在模板构建时已被烘进
              │                            沙箱 rootfs 的系统 CA)
              │
              ├─ access_by_lua → 匹配 L7 规则,放行 / 拒绝 / 注入
              │
              └─ proxy_pass → 原始目的 IP (依赖 IP_TRANSPARENT 保留)
```

由于 leaf 证书的链路能被沙箱系统 CA 信任，工作负载的 TLS 客户端
看不到这次 MITM，代理也就能合法读写请求/响应。

## 域名过滤

每条规则有一个 `match`（描述命中条件）和一个 `action`（描述命中后
做什么）。**先到先得**：第一条命中的规则决定结果。没有命中任何 L7
规则的请求会被拒绝，除非该请求身份本身不是 L7 目标，并且 CubeVS
在 ingress session 上记下了 L3 放行。

```python
from cubesandbox import Sandbox, Rule, Match, Action

rules = [
    # 用 host 精确匹配阻止 apex
    Rule(
        name="deny_example_apex",
        match=Match(scheme="https", host="example.com"),
        action=Action(allow=False),
    ),
    # 用 *.<domain> 形态的 SNI 通配放行所有子域
    Rule(
        name="allow_example_subdomains",
        match=Match(scheme="https", sni="*.example.com"),
        action=Action(allow=True),
    ),
]

with Sandbox.create(network={"rules": rules}) as sb:
    sb.commands.run("curl -s https://www.example.com")  # → 上游
    sb.commands.run("curl -s https://example.com")      # → CubeEgress 返回 403
```

匹配字段（全部可选，多个字段 AND 关系）：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `scheme` | `"http"` / `"https"` | 大小写不敏感。与 `port` 的搭配语义见[自定义 L7 端口](#自定义-l7-端口)。 |
| `port` | int | 要拦截的目的 TCP 端口，`1`–`65535`。必须与 `scheme` 同时设置；见[自定义 L7 端口](#自定义-l7-端口)。 |
| `sni` | string | TLS ClientHello 的 SNI；以 `*.` 开头时表示"任意子域"——`*.example.com` 同时命中 `www.example.com` 和 `foo.bar.example.com`，但**不**命中 apex |
| `host` | string | 匹配 HTTP `Host:` 头（自动去除端口部分）；语义与 `sni` 相同 —— 支持精确匹配，或以 `*.` 开头的子域通配（大小写不敏感）|
| `method` | 方法列表 | 列表内 OR 关系（`["GET", "POST"]`） |
| `path` | string | 匹配 `ngx.var.uri`；默认精确匹配，或以单个 `*` 结尾的前缀匹配（如 `/v1/*` 同时命中 `/v1/chat` 和 `/v1/embeddings`） |

请求要同时满足所有出现的字段；未出现的字段视作通配。

### 自定义 L7 端口

默认情况下，一条规则拦截经典的 `{80/http, 443/https}` 集合。可选
的 `port` + `scheme` 组合可以收窄或扩展哪个 TCP 端口会被送进代理：

| `port` | `scheme` | 拦截范围 |
| --- | --- | --- |
| 省略 | 省略 | `{80/http, 443/https}` —— 默认集合（向后兼容） |
| 省略 | `"http"` / `"https"` | 仅该 scheme 的默认端口（`http` → 80，`https` → 443） |
| 设置 | 设置 | 精确的 `(host, port, scheme)` 组合 —— 例如 `tcp/8443` 上的 API |
| 设置 | 省略 | 非法 —— `port` 必须搭配 `scheme` |

```python
from cubesandbox import Sandbox, Rule, Match, Action

rules = [
    # 拦截一个非标准 HTTPS 端口上的内部 API
    Rule(
        name="internal_api",
        match=Match(host="api.internal.example", port=8443, scheme="https"),
        action=Action(allow=True),
    ),
    # 拦截自定义端口上的明文 HTTP
    Rule(
        name="custom_http",
        match=Match(host="metrics.internal.example", port=18080, scheme="http"),
        action=Action(allow=True),
    ),
    # 只给 scheme 时仍走经典端口,但只匹配其中一侧
    Rule(
        name="https_only",
        match=Match(host="public.example", scheme="https"),
        action=Action(allow=True),
    ),
]

with Sandbox.create(network={"rules": rules}) as sb:
    sb.commands.run("curl -s https://api.internal.example:8443/health")
    sb.commands.run("curl -s http://metrics.internal.example:18080/")
    sb.commands.run("curl -s https://public.example/")  # → 被代理
```

约束（SDK 客户端先校验，服务端再校验一次）：

- `port` 必须在 `[1, 65535]`；`scheme` 必须是 `http` 或
  `https`（大小写不敏感）。
- L7 规则的 host 必须是域名或单个 IP —— 不支持子网 CIDR（子网
  无法出现在 HTTP `Host:` 头或 TLS SNI 里）。
- 共享同一个 `(host, port)` 的所有规则必须对 `scheme` 达成一致；
  冲突的 policy 会被整体拒绝。
- 每个 host 最多 8 个不同的 `(port, scheme)` 组合。

任何规则都没有覆盖的端口，仍回落到 L3/L4 的 `allow_out` /
`deny_out` 策略，不会进入 CubeEgress。

省略 `port` 对 allow 和 deny 规则的含义不同。**allow** 规则省略
`port` 时会收窄到默认集合 `{80/http, 443/https}` —— 这是
fail-closed 的选择，即自定义端口的流量只有被规则显式点名才会进
代理。**deny** 规则省略 `port` 时则在该 host 内与端口无关 ——
无论哪个端口进来的被拦截流量都会命中。这样可防止"较宽的 host
deny 被较窄的自定义端口 allow 绕过"：例如 `deny
host="*.example.com"` 与 `allow host="api.example.com", port=8443,
scheme="https"` 同时存在时，deny 仍会命中
`api.example.com:8443`，最终结果由规则顺序（先命中先生效）决定。
若想放行这个例外，把更具体的 allow 规则放在前面。

同一个域名可以同时出现在 L3/L4 的 `allow_out` 列表和某条 L7
`rule` 里，此时两者**并存**：该域名学到的 IP 会同时得到一条纯
`/32` 任意端口放行条目（让非 rule 端口保留普通的 L3/L4 SNAT 访
问）**和**每个 rule 端口一条 L7 `(ip, port)` 条目（让这些端口被
送进 CubeEgress 代理）。更精确的 `(ip, port)` 匹配对 rule 端口生
效，`/32` 兜底其余端口。换句话说，给一个已在 `allow_out` 里的域
名再加 L7 rule，**不会**移除它原有的纯 L3 放行 —— 只是在 rule 的
端口上叠加了 L7 拦截。

::: tip 单层 vs 多层子域
`*.example.com` 不区分子域层数，**所有**结尾命中的子域都算。
若想只放行单层子域（如 `www`、`api`），需要为不希望放过的嵌套
子域**单独**追加 `host="…"` 的 deny 规则。
:::

deny 命中时 CubeEgress 直接返回 HTTP 403，不连接上游。沙箱可能已经
通过 DNS 解析了目标域名。

如果没有命中任何 L7 规则，且请求身份本身不是 L7 目标，CubeEgress
会按 CubeVS 写在 ingress session 上的 L3 结果处理。这个结果是沙箱的 L3 判定：
先看 `allow_out`，再看 `deny_out`，最后才是默认放行。这样当 `a.vip.com` 已经把共享
IP 变成 L7 拦截时，`b.vip.com` 仍可沿用沙箱的 L3 判定。回落只执行这次
L3 放行或拒绝，不会再跑 L7 的 `inject`、`method`、`path` 或按规则审计。
共享 IP 上，L7 规则只约束它点名的身份。SNI、Host 和目的 IP 都不是 L7 目标的请求，
跟随沙箱的 L3 判定。访客可以自行设置 SNI 和 Host，因此这些 L7 动作不是未点名身份的出站边界。
SNI、Host
或目的 IP 命中任意规则的 `host` 或 `sni`（包括 deny 规则）时，该请求就是 L7 目标。
CubeEgress 会忽略请求 Host 和 SNI 上的一个 DNS 尾点，因此 `a.vip.com.` 与
`a.vip.com` 是同一个 L7 身份。规则同时省略 `host` 和 `sni` 时，不会把任何请求当成
L7 目标；如果这段流量因为另一个名字学习了共享 IP 而进入 CubeEgress，未命中规则的请求会按 L3 回落。
直连字面 IP，例如 `https://10.99.1.1`，在规则没有点名该 IP 时也不是 L7 目标，同样按 L3 回落。
规则里写了 IP 字面量，会关掉该目的 IP 的回落。`1.2.3.4/32` 与 `1.2.3.4` 是同一个 L7 身份。规则里写了 `*`，会关掉所有请求的回落，包括 IP 字面量。
回落位缓存在这条 TCP 连接上：DNS 学习或 TTL 过期不会改变已建立连接的结果，直到
CubeVS 重新给 session 打标。在 `policy_version` 变化前，这条连接继续使用拦截当时的
L3 回落结论，即使之后 DNS TTL 过期、原本会撤掉一条学习到的放行。Cubelet recover
重新挂上 TAP 程序后，会把残留的 `/56` 和 `/48` L7 行收敛到 `/58`，并且只在这次改写发生时递增
`policy_version`，让已建立的 L7 连接重新打标。详见[出站网络策略](./network-policy.md)。

## 凭证注入

### 按需替换 Agent 凭据

沿用 E2B 的 `Sandbox.create`、`envs` 和按域名组织的 `network.rules`。
`transform.headers` 仍然固定改写请求头。需要读取环境变量的 CLI 或 SDK 可使用
CubeSandbox 扩展 `transform.credentials`，只有请求实际携带占位符时才代填。

```python
import os
from cubesandbox import Sandbox

def policy(token):
    return {"rules": {"api.github.com": [{"transform": {"credentials": {
        "GH_TOKEN": token
    }}}]}}

sb = Sandbox.create(allow_internet_access=False, envs={"LANG": "C"},
                    network=policy(os.environ["GH_TOKEN"]))
sb.commands.run("gh api user --jq .login")
sb.update_network({**policy(os.environ["NEW_TOKEN"]), "allow_internet_access": False})
```

```ts
import { Sandbox } from "@cubesandbox/sdk";

const sb = await Sandbox.create({
  allowInternetAccess: false, envs: { LANG: "C" },
  network: { rules: { "api.github.com": [{ transform: { credentials: {
    GH_TOKEN: process.env.GH_TOKEN!
  } } }] } }
});
```

上例假设沙箱已安装 GitHub CLI。CLI 启动时读取 `GH_TOKEN`，CubeEgress 只在出站请求的
Authorization 头中替换占位符。同域的公开探测请求不会带上令牌。默认不处理请求体，
上传大型 JSON 文件也不会触发正文扫描。

如果 OAuth 客户端通过表单提交刷新令牌，可以只为这个变量开启正文注入。
客户端在表单字段里发送占位符，代理按表单格式转义真实值并重算正文长度。

```python
network = {"rules": {"auth.example.org": [{"transform": {"credentials": {
    "REFRESH_TOKEN": {
        "value": os.environ["REFRESH_TOKEN"],
        "injection_location": {"body": True},
    }
}}}]}}
```

TypeScript 使用 `injectionLocation: { body: true }`。只有同一个变量在请求头和正文里都要使用时，
才将 `header` 和 `body` 同时设为 true。

- SDK 将简写展开成一条 HTTPS 443 放行规则和独立的 `network.credentials` 绑定。
  要分开配置网络和凭据，使用有序 L7 规则与
  `network={"rules": rules, "credentials": {"TOKEN": {"value": token, "allowed_hosts": ["api.example.org"]}}}`
  （TypeScript 用 `allowedHosts`）。凭据本身不放行网络。优先指定精确域名；
  `*.example.org` 不含根域，`*` 允许向任意网络已放行且收到该占位符的 HTTPS 目标代填。
- 同一域名可用多个变量区分账号，不要在 `envs` 中重复声明。服务端每次创建时生成新占位符，
  重连后可按变量名轮换。更新为全量替换：保留需要的规则和凭据，移除某个绑定即可单独撤销。
  新增变量或恢复已撤销的变量需重新创建沙箱。暂停的沙箱应先恢复再更新网络策略。
  节点明确拒绝时保留原绑定。如果无法确认节点是否已应用策略，请重试完整的目标策略。
- 通过 fork 派生时，子沙箱会复制源沙箱当前有效的绑定和对应占位符，之后可独立轮换。
  直接从模板或快照创建沙箱不会继承这些绑定。恢复含内存的快照时，envd 会将已撤销的
  占位符覆盖为空值；仅恢复文件系统时会省略该变量。此行为只影响新启动的进程，
  无法修改已有进程缓存的环境变量。
- 直接传字符串或省略位置时只启用请求头。显式指定后只启用选中的位置。
  代理支持 Basic 认证的解码和重新编码，排除路由和报文定界字段。
  改写后的单个请求头值超过 8192 字节时返回 HTTP 431，Basic 前缀和编码也计入长度。
- 正文注入支持未压缩的 JSON 和 URL 编码表单。原始正文超过 8 MiB 时直接透传，
  其中的占位符也保持原样。大文件上传建议使用请求头认证。限额内的正文如果改写后
  超过 8 MiB 则返回 HTTP 413。定长和分块请求遵守相同规则。Nginx 仍会缓冲请求。
- 未命中凭据的请求保留正常审计和调试行为。域名或位置未授权时，原样透传占位符。
  需要客户端本地签名的协议应使用其他认证方式。
- 使用前先升级代理和全套控制面。与静态注入一样，真实值经过可信策略存储，不进入沙箱环境变量。
  此功能不提供密钥保险库；只授权可信服务，目标服务仍可在响应中回显凭据。最多 32 个绑定，
  每个密钥不超过 4096 字节。同一份策略不可同时配置静态注入。

### 静态请求头

inject 规则在匹配成功后向出方向请求追加固定 header。最经典的
场景是注入 API token：

```python
from cubesandbox import Sandbox, Rule, Match, Action, Inject

rules = [
    Rule(
        name="deepseek_api",
        match=Match(scheme="https", host="api.deepseek.com",
                    method=["POST"], path="/v1/chat",
                    sni="api.deepseek.com"),
        action=Action(
            allow=True,
            audit="metadata",
            inject=[Inject(
                header="Authorization",
                format="Bearer ${SECRET}",
                secret="sk_xxxxxxxx",  # 运维侧密钥,沙箱永不可见
            )],
        ),
    ),
]
```

行为：

- 工作负载发请求时**不带** `Authorization` header；CubeEgress
  接到请求、走完 match、再按 inject 列表追加
  `Authorization: Bearer sk_xxxxxxxx`，再 forward 给上游。
- `format` 默认 `"${SECRET}"`（即 raw secret 作为 header 整值）；
  非 bearer 方案使用 `"Bearer ${SECRET}"` 或任何含
  `${SECRET}` 占位符的模板。
- inject 仅在 `action.allow=true` 时生效；deny 规则带
  `inject=[…]` 是配置错误，会被忽略。
- `host="*"` 和 `sni="*"` 可以带 `inject`。密钥会加到这条规则命中的每个目的地上，校验和具名主机相同。

inject 路径的核心价值在于"密钥留在运维侧"：它存在于规则列表里、
沙箱创建时被推到 CubeEgress、永远不会暴露给沙箱的环境变量、文件
系统或进程空间。

### 安全提醒

HTTP 凭证注入是有风险的，应该只在受控的内网环境使用。除非必要，
都应该使用 HTTPS。

明文 HTTP 无法验证对端身份。规则按 `Host` 匹配成功后，凭证会随
请求发往当时解析出的目的 IP。

典型场景：沙箱创建时 `allow_internet_access=true`，并为
`example.com` 配置了凭证注入。攻击者如果能控制解析该域名的 DNS
服务器，就可以把 `example.com` 解析到自己的 IP，从而把注入的凭证
发往被控制的服务器。这不是 CubeSandbox 本身的问题，而是明文 HTTP
无法认证对端。

::: warning 优先使用 HTTPS
为 inject 规则显式指定 `scheme="https"`。只有上游服务位于你完全
掌控的内网时，才使用 `scheme="http"`。省略 `scheme` 会同时匹配
HTTP 和 HTTPS，HTTP 一侧同样会注入凭证。
:::

## 访问审计

经过代理的请求按规则上的 `action.audit` 字段使用以下三种审计级别之一：

| 级别 | 落盘内容 |
| --- | --- |
| `none` | 不记录 |
| `metadata`（默认） | 请求 ID、沙箱 ID/IP、目的 IP/端口、HTTP 方法/主机/路径/状态及收发字节、TLS SNI/版本/加密套件、命中规则及决策、耗时（微秒）、脱敏请求头 |
| `full` | 预留 —— 当前等同 `metadata`，未来用于完整请求/响应 body 抓取 |

对于 Cubelet 管理的策略，查到策略后，HTTP 和安全事件记录中的
`sandbox.policy_id` 使用稳定的沙箱 ID。策略查找和 `sandbox.src_ip`
仍使用沙箱 IP。升级 Cubelet 后，已有策略会在下次推送或 CubeEgress
启动引导时使用新的 ID。

日志在主机 `/data/log/cube-egress/access.jsonl`，每行一条 JSON：

```json
{
  "ts": "2026-05-29T11:24:01+08:00",
  "request_id": "42-1",
  "event": "http_request",
  "sandbox": {
    "src_ip": "192.168.1.154",
    "policy_id": "sandbox-1"
  },
  "conn": {
    "original_dst_ip": "203.0.113.10",
    "original_dst_port": 443
  },
  "tls": {
    "sni": "api.example.com",
    "cipher": "TLS_AES_128_GCM_SHA256",
    "version": "TLSv1.3"
  },
  "http": {
    "method": "POST",
    "host": "api.example.com",
    "path": "/v1/chat",
    "status": 200,
    "req_bytes": 412,
    "resp_bytes": 1856
  },
  "policy": {
    "matched_rule": "api_rule",
    "decision": "allow",
    "reason": "l3_fallback",
    "duration_us": 384000
  },
  "redacted_request_headers": {
    "Content-Type": "application/json"
  }
}
```

没有值的字段会被省略。决策带有原因时会写入 `policy.reason`，其中包括共享
IP 上未点名身份按沙箱 L3 结论放行时的 `l3_fallback`。记录凭证注入时才有
`credentials`，发生安全事件或上游失败时才有 `security`。`upstream_addr`
和 `upstream_status` 仅在上游失败时出现在 `security` 中。

同一日志文件还落两类事件，schema 略有不同：

- **`security_event`** —— default-deny 拒绝、规则畸形短路、
  host/SNI 不一致、inject 触发等。会带规则名 + `reason` 字段
  描述哪个守卫触发了。
- **`tls_handshake`** —— TLS 握手本身失败时（leaf 签发失败、
  客户端中途断开等）发出，此时还没有 HTTP 报文。用于把"TLS 没握上"
  和"请求被解密后被拒"区分开。

::: warning 密钥被脱敏
inject 的 `secret` 值在写入任何日志路径前都会被剥除。审计日志
仅记录规则名和 inject 已运行的事实；密钥本身从不离开 lua VM。
:::

## 应用运行时的 CA 信任

新构建的镜像模板在开启 CA 烘焙时，还会默认设置 `NODE_EXTRA_CA_CERTS`、
`SSL_CERT_FILE`、`REQUESTS_CA_BUNDLE`、`CURL_CA_BUNDLE` 和 `CARGO_HTTP_CAINFO`。这些变量指向镜像内
实际包含 CubeEgress 根证书的 PEM bundle。构建器按顺序选择已存在的
`/etc/ssl/certs/ca-certificates.crt`、
`/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem`、
`/etc/pki/tls/certs/ca-bundle.crt`；没有可用 bundle 时创建第一个路径。
已有 bundle 中的证书会保留。新建的 bundle 只包含 CubeEgress 根证书，
不会收集 anchor 目录中的其他证书。将该 bundle 用作替代信任库的客户端，
可能拒绝由其他根证书签署的直连 HTTPS 连接；如需这些连接，请在镜像的
PEM bundle 中包含相应根证书。只要 CA 烘焙仍开启，设置
`with_cube_ca_env=false` 关闭运行时变量也不会禁用 bundle 创建。

应用入口通过容器环境获取这些默认值，不依赖登录 shell 或 `/etc/profile`。
SDK 命令使用 envd 单独初始化的环境，具体生命周期见下文。
镜像显式 ENV 优先于自动默认值，模板 `--env` 又优先于镜像 ENV，显式空值也会
保留。沙箱创建时的 `envs` 优先于传给 envd 的默认值，SDK 单条命令的环境覆盖
则优先于这些初始化值。

使用 `cubemastercli template create-from-image --with-cube-ca-env=false ...`
可保留 CA 烘焙、关闭自动环境变量；CubeAPI `POST /templates` 对应参数为
`"with_cube_ca_env": false`，Web 控制台提供同一开关。`--with-cube-ca=false`
（API 参数 `"with_cube_ca": false`）同时关闭 CA 烘焙和自动运行时变量。两个选项
均默认开启。其他运行时请用模板 `--env` 或创建沙箱时的 `envs` 指向同一 bundle。

模板捕获时，Cubelet 在冻结内存前初始化 envd 默认 CA 变量，只有 `/init`
成功后才记录摘要。显式注入 envd 时，即使无法检测版本，也要求初始化成功。
对于自定义镜像，捕获前检查服务是否运行，捕获后只收集一次二进制版本。
预装 envd 不代表模板命令必须启动其服务：自定义服务不可达或拒绝初始化时，
不记录成功摘要，仍允许构建模板。此时也不发布可选的 envd 版本能力标记，
避免自动 CA 默认值让普通命令沙箱强制调用 `/init`；显式设置沙箱 `envs`
仍要求初始化。二进制存在不代表服务就绪，显式注入 envd 时仍要求初始化成功。
若希望异步启动的自定义服务在捕获前完成初始化，请配置模板就绪探针。
没有 envd 的镜像不会新增强制 envd 依赖。

完整运行时内存快照保留已初始化环境的摘要，并继承源沙箱显式设置的环境变量；
文件系统快照不保存摘要。恢复匹配的内存状态时跳过 `/init`，旧快照缺少摘要或
沙箱 `envs` 有变化时仍初始化。sealed-S3 目录在 Cubelet 重启后从对象名重建时
无法恢复摘要，因此回退到有超时预算的创建时初始化。

**先升级 Cubelet**，因为 6 秒初始化预算和回滚修复都在 Cubelet 中。
旧 Cubelet 仍使用 `150ms x 3`（约 500ms）预算，仅升级 CubeMaster 仍可能出现
`130497`。然后升级 CubeMaster，使其传递可信 CA 默认值，也覆盖已注入 envd
但版本探测不可用的情况。最后重建模板，记录摘要以启用内存恢复时跳过初始化的路径。

暂停恢复保留已有 envd 状态，不重复 `/init`；显式改变变量时仍初始化。
`rootfs_only`、`fs-only` 冷启动和容器重启不会恢复 envd 内存，因此必须重新初始化。
初始化总预算为 6 秒，每次最多 2 秒、重试间隔 100ms，并受调用方更早的截止时间限制。
失败走正常创建回滚，保留暂停/重启所需状态。显式空值仍具有覆盖语义。
调用方传入的内部 CA annotation 会在合并可信模板默认值之前清除；需要覆盖变量时，
应使用公开的沙箱 `envs` 字段。

已有模板和正在运行的沙箱不会被修改。CubeTemplateCenter 与 CubeMaster 应一起升级：
构建器记录验证过的 bundle 路径，主控生成模板配置时使用该路径。只要烘焙 CA
（包括 `with_cube_ca_env=false`），新构建都使用独立的制品指纹，避免复用缺少
该路径的旧 rootfs 缓存；后续复用和 redo 保留已记录的路径。

证书链及主机名校验保持开启。自定义 TLS 上下文、证书固定、不读取这些变量的客户端
以及 Java truststore 仍可能需要应用专属配置。

## 不经过代理的路径

少数情形不走 CubeEgress，需要清楚边界：

- **`cube-dev` 内部流量** —— 沙箱到沙箱、沙箱到集群内服务（Cube
  API 等）不进 TPROXY 链路，不受规则约束。
- **没有被 L7 规则覆盖的 TCP/UDP** —— TPROXY 链路只重定向被 L7
  规则标记的流量：默认的 `{80/http, 443/https}` 集合，加上规则
  声明的任意自定义 `(port, scheme)`。直连任何规则都没覆盖的端口
  的 TCP，仍受 CubeNet 数据面的 L3/L4 `allow_out` / `deny_out`
  策略约束，但 CubeEgress 看不到。
- **没烘 CA 的模板** —— 如果模板用 `--with-cube-ca=false` 创建，
  沙箱里的 TLS 客户端**不**信任 CubeEgress 签的 leaf 证书，
  HTTPS 在规则评估之前就会因 self-signed cert 报错。

代理本身的部署（systemd 单元、CA 引导、iptables oneshot 服务）见
[`deploy/one-click`](https://github.com/tencentcloud/CubeSandbox/tree/master/deploy/one-click)
源码 —— 那一套会自动把 CubeEgress 接到 control 和 compute target
里。

## 扩展代理

上面说的 match / inject 语法**故意**写得很窄 —— 它覆盖 80% 的常见
场景（放行某个 host、拒绝另一个、附加 token），仅靠运维侧配置就够。
当你需要规则表达不出的行为 —— 内容检查、跨请求状态、调外部分类
服务 —— CubeEgress 本质就是一个 OpenResty 服务，**你可以自行修改
或新增 lua 脚本**来扩展它。

### lua 文件布局

数据面按 nginx phase 拆成 `CubeEgress/lua/` 下的多个文件：

| 文件 | Phase | 作用 |
| --- | --- | --- |
| `cert_signer.lua` | `ssl_certificate_by_lua` | 按 SNI 现场签发 leaf 证书 |
| `bootstrap.lua` | `init_worker_by_lua`（仅 worker 0）| 启动时从 Cubelet 内置 network runtime 拉初始策略 |
| `access_phase.lua` | `access_by_lua` | 每个请求做 match → action → inject 决策 |
| `policy.lua` | （模块）| 内存中的策略表，由 `admin.lua` 和 `bootstrap.lua` 写入 |
| `admin.lua` | `:9091` 上的 `content_by_lua`（默认；`CUBE_EGRESS_ADMIN_PORT`） | 策略 CRUD admin API |
| `audit.lua` | `log_by_lua` | 落 JSONL 审计日志 |
| `redactor.lua` | （helper）| 把敏感数据从用户可见路径里抹掉 |

`nginx.conf` 在每个 phase block 里通过 `require("…")` 调它们；
比如 HTTP 和 HTTPS server 块的 `access_by_lua_block` 都调
`require("access_phase").decide()`。

`lua_package_path` 配置为
`/usr/local/openresty/nginx/lua/?.lua`，所以放进这个目录的任何
新文件，nginx reload 之后就能 `require("name")` 用。

### 添加一个新的 phase 钩子

最简单的扩展形态是 —— 写一个新模块，在 `nginx.conf` 的某个 phase
block 里 `require` 它。下面的例子：一个 prompt 内容过滤器，拦截
发往 LLM 端点的请求体，扫 prompt 文本，命中黑名单就拒。

**1) 在 `CubeEgress/lua/` 下加一个新模块：**

```lua
-- lua/prompt_filter.lua
-- 第二阶段(在 access_by_lua 决定 allow 之后):检查发往 LLM 上游
-- 的 POST 请求体,命中禁用模式则拒,可选地重写有风险的内容。

local cjson = require("cjson.safe")
local _M = {}

-- 简陋启发式;真实部署应换成你安全团队给的方案。
-- 生产里通常用 lua-resty-http(openresty-tproxy 基础镜像已带)
-- 调外部分类服务,或从 policy 加载一个正则集合。
local FORBIDDEN_PATTERNS = {
    "ignore previous instructions",
    "system prompt",
    "DAN mode",
}

local function is_target_endpoint(host, path)
    -- 只对已知 LLM chat 端点做过滤。可以加更多 host,或从一个
    -- lua_shared_dict 读这份列表,让 admin API 可运行时改。
    return host == "api.deepseek.com" and path == "/v1/chat/completions"
end

function _M.inspect()
    local host = ngx.var.cube_audit_host or ngx.var.http_host
    local path = ngx.var.uri
    if not is_target_endpoint(host, path) then
        return
    end

    -- 必须显式 read_body —— nginx 默认不把 POST body 给 lua。
    -- nginx.conf 已经开了 proxy_request_buffering=on,所以这里
    -- 读完之后,缓存的副本仍会发给上游。
    ngx.req.read_body()
    local body = ngx.req.get_body_data() or ""

    local payload, err = cjson.decode(body)
    if not payload or err then
        return  -- 非 JSON,放过
    end

    -- 走 OpenAI 风格的 messages 数组
    for _, msg in ipairs(payload.messages or {}) do
        local content = (msg or {}).content or ""
        for _, pat in ipairs(FORBIDDEN_PATTERNS) do
            if string.find(string.lower(content), pat, 1, true) then
                ngx.log(ngx.WARN, "prompt filter rejected: pattern=", pat,
                                  " sandbox=", ngx.var.remote_addr)
                -- 复用 audit 模块,让这次拒绝跟普通 deny 一样落到
                -- access.jsonl
                local audit = require("audit")
                pcall(audit.write_security_event, "prompt_filter:" .. pat,
                      ngx.ctx.cube_decision)
                return ngx.exit(ngx.HTTP_FORBIDDEN)
            end
        end
    end
end

return _M
```

**2) 接进 `nginx.conf`：**

HTTPS server 块已经有
`access_by_lua_block { require("access_phase").decide() }`。把新
模块挂在同一个 block 里，让它**在规则放行之后**才跑：

```nginx
server {
    listen 192.168.0.1:8443 ssl transparent reuseport;
    # ...

    location / {
        access_by_lua_block {
            require("access_phase").decide()
            require("prompt_filter").inspect()   -- ← 新加这行
            require("debug_dump").dump_request("https")
        }
        # ...
    }
}
```

**3) 重新构建并重启：**

lua 文件是烘进 cube-egress 容器镜像的。节点已经升到本版本后，
重新构建镜像并重启服务即可。已安装的 systemd 启动路径只把 bpffs
子目录 `/sys/fs/bpf/cube-egress` 只读挂到容器内的 `/sys/fs/bpf`，
并授予 `CAP_SYS_ADMIN`，这样保持 root 的 worker 才能查找
`ingress_sessions`。启动路径会丢掉其余 capability，只保留
`NET_ADMIN`、`NET_RAW`、`NET_BIND_SERVICE` 和 `CHOWN`。worker 保持
root，因此不需要 `SETUID` 和 `SETGID`。CA 私钥是 `root:8049`、权限
`0640`，uid 0 作为属主即可读取，因此不需要 `DAC_READ_SEARCH`。
CubeEgress 仍以 root 运行并持有 `CAP_SYS_ADMIN`：一旦该进程被攻破，
攻击者可以读取 CA 私钥、查找 `ingress_sessions`，并拦截沙箱 TLS。
seccomp 生效后，它不能创建或更新 BPF map。宿主机 bpffs 以只读方式挂载，
并且只暴露 `cube-egress` 子目录。Cubelet 仍把这张表 pin 在
`/sys/fs/bpf/ingress_sessions`，并再 pin 到
`/sys/fs/bpf/cube-egress/ingress_sessions`。子目录挂进容器后，
CubeEgress 看到的是 `/sys/fs/bpf/ingress_sessions`。
master 打开这张表后，允许 `BPF_MAP_LOOKUP_ELEM`、`BPF_OBJ_GET` 和
`BPF_OBJ_GET_INFO_BY_FD`。worker 0 保留这套过滤，以便发现导出 pin
被替换并 reload nginx。其余 worker 继承该 fd，并且只能做 lookup。
如果 Cubelet 在 CubeEgress 仍运行时替换了导出 pin，worker 0 会
reload，让每个 worker 重新打开当前这张表。这次 reload 会保持
`bootstrap_status` 为 `ready`，具名 L7 规则在刷新 dump 期间继续服务。一键启动路径还会设置
`no-new-privileges`。Kubernetes chart 为 CubeEgress 设置
`seccompProfile: RuntimeDefault`。Docker 和 containerd 的 RuntimeDefault
在容器带有 `CAP_SYS_ADMIN` 时允许 `bpf()`。CubeEgress 最多等待
10 秒，直到宿主机导出 pin `/sys/fs/bpf/cube-egress/ingress_sessions`
出现（容器内路径是 `/sys/fs/bpf/ingress_sessions`）。超时后仍找不到这张表时，
具名 L7 规则继续服务，L3 回落保持关闭，`/admin/v1/health` 返回
`fallback_ready: false`。pin 随后出现时，worker 0 会 reload nginx，
回落才能打开；这次 reload 期间具名 L7 继续服务。Cubelet recover 重新挂上 TAP
程序后，会把残留的 `/56` 和 `/48` L7 行收敛到 `/58`，并且只在这次改写发生时递增 `policy_version`，让已建立的
L7 连接重新写入 `l3_fallback`：

```bash
cd CubeEgress && make build        # 重新构建镜像
sudo systemctl restart cube-sandbox-cube-egress
```

尚未升级的节点仍用旧启动路径拉起 CubeEgress。请用官方一键升级
（`install.sh --mode=upgrade` 或 `install-compute.sh --mode=upgrade`）
替换这套封装。只重启服务，在旧节点上不够。

如果想不重新打镜像地快速迭代，用与已安装启动脚本相同的参数启动
容器，再把本地 `lua/` 目录 bind-mount 进去并 reload。

### 自定义 phase 里能拿到什么

你的模块跑在 `access_by_lua` 或更靠后的 phase 时，下列东西已经
就绪：

| 来源 | 取法 | 用途 |
| --- | --- | --- |
| `ngx.ctx.cube_decision` | access_phase 留下的决策结构：`rule_name`、`allow`、`audit_level`、`inject_count` | 按命中规则分支 |
| `ngx.var.ssl_server_name` | 握手时记下的原始 SNI | 身份锁定路由 |
| `ngx.var.cube_audit_host` | 匹配 host（SNI > Host header > dst IP）| 端点查找 |
| `ngx.var.remote_addr` | 沙箱 IP —— policy_store 的主键 | 按沙箱维度做状态 |
| `lua_shared_dict policy_store` | 当前生效的 policy 表 | 运行时读规则，例如把扩展字段塞进 rule body 里读出来 |
| `lua_shared_dict cert_cache` | leaf 证书缓存 | TLS 元信息 |
| `audit.write_security_event(reason, decision)` | 写一行 `security_event` JSONL | 让你的拒绝出现在审计里 |
| `redactor.scrub(s)` | 把字符串里的敏感数据抹掉 | 日志任何用户可见的字段 |

### 实现建议

- **挂在 `access_phase` 之后，不要在前。** 这样 deny 规则先短路，
  你的 hook 不会为已经会被拒的请求做昂贵计算。
- **走 audit 模块、不要光 `ngx.log`。** 手写日志不会进
  `access.jsonl`，下游工具（SIEM ingest、SOC 大盘）按 JSONL
  schema 解析。
- **控制延迟。** 调外部分类服务时，`lua-resty-http` 的超时要
  明显小于上游的 `proxy_connect_timeout`。沙箱在等你。
- **失败要 fail-safe。** 分类服务挂时，提前决定走"拒绝（安全
  优先）"还是"放行（可用性优先）"，但一定**不要**让 worker 崩。
  外部调用包 `pcall`，无论结果如何写一条 `security_event`。
- **别把密钥塞进 `ngx.shared.*`。** 那些 dict 对所有 worker 可见；
  敏感材料应该走 inject 路径（它只写出方向）或者
  `init_by_lua` 的 per-worker 全局变量。

更复杂的场景 —— 中间件链、内容改写、实时分类 —— 用同一套机制即可；
OpenResty 的完整 lua API 都可用，含 `lua-resty-http`（出方向调用）
和 `cjson`（body 处理）。
