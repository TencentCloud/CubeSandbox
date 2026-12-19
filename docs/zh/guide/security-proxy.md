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

域名透传可用 `allow_out`，需要以下控制时使用 `rules`：

- **域名过滤** —— 按 SNI / Host / 方法 / scheme / 路径放行或拒绝
- **凭证注入** —— 自动追加固定 header（典型场景是
  `Authorization: Bearer …`），密钥不进沙箱
- **访问审计** —— 将明文 HTTP 和经 MITM 检查的 HTTPS 请求决策、MITM 证书签发失败事件记录到主机本地的 JSONL 审计日志

上游 `proxy_read_timeout` / `proxy_send_timeout` 为 2h（与 CubeProxy
同量级）。`proxy_connect_timeout` 仍是 10s。

对于需要检查的 `ws://` 和 `wss://`，代理只对初始 HTTP 握手应用 L7 规则，
升级成功后转发 WebSocket 帧。HTTPS 透传时，WSS 初始握手的 HTTP 请求头也保持加密。
两小时超时限制的是相邻读写操作之间的空闲时间，而非总连接时长。

过滤其他升级请求头依赖上游遵守 HTTP 升级协商规则。如果客户端发送了
`Upgrade` 请求头，而上游未经协商就返回 `101 Switching Protocols`，
nginx 仍可能切换为隧道。切换后的流量不会再经过 L7 规则检查。

## 拦截链路

全局策略未判定时，CubeVS **先**在 `allow_out_v3` 查找专用牵引哨兵
`(0.0.0.0, port, TCP)/56`，未命中才查询真实目的地址。
指定 IP 的 L7 规则只生成定向 `/56` 行。TPROXY 按 mark 将流量送往
`CUBE_SANDBOX_NETWORK_CIDR` 对应网关上的监听器：

- **HTTP `0xCE010000` → `:8080`**：检查 Host 头并执行选中的策略。
- **HTTPS `0xCE020000` → `:8443`**：stream 监听器预读 ClientHello SNI，不终止 TLS。
  由域名授权或沙箱 IP 策略放行时，代理原样透传加密字节，保留上游证书和 mTLS。
  由 `rules` 管辖时转至 `127.0.0.1:18443` 做 MITM。仅此内部链路使用
  PROXY 协议（OpenResty 补丁 `0003`）传递沙箱地址和原目的地址。切勿对外暴露此监听器。
  客户端必须信任 CubeEgress CA。代理在执行 HTTP 规则和注入请求头前校验 `Host == SNI`。
  代理不会向上游发送 PROXY 头。

对于 HTTP、HTTPS MITM 和 HTTPS 透传（含独立 IP 授权），CubeEgress 均连接沙箱的原目的 IPv4 地址和端口。
沙箱可以通过 DNS、`/etc/hosts` 或直接指定 IP 选择目的地址。

CubeEgress 不解析域名，也不检查域名是否解析到目的 IP。HTTP `Host` 和
HTTPS 透传的 SNI 只是客户端声明，不能证明目标归属于该域名。
HTTPS MITM 仍按原始 SNI 校验上游证书。

**自定义 TCP 协议必须使用对目标地址未牵引的端口。** IP 放行不会跳过监听器。
HTTP 入口等待 HTTP 请求；HTTPS 入口先预读客户端数据，再连接上游。
如果服务端先发数据，或客户端首包不足以完成预读，连接可能超时，不会自动转为纯 TCP 透传。
即使部分非 TLS 首包能完成预读，也不代表该端口支持通用 TCP 透传。

## 域名过滤

CubeEgress 分开保存有序 `rules`、`allow_out_domains`、`allow_out_ips` 和 `deny_out_ips`。
在适用的 scheme 和端口内，按 Host 或 SNI 比较两组域名匹配：
精确域名优先，其次是后缀最长的通配域名，最后是 `*` 或不限定主机的规则。
**同级由 `rules` 管辖**。这只决定使用哪组策略，不改变规则顺序。
由 `rules` 管辖时，按配置顺序取第一条完整匹配。明确拒绝或无完整匹配时，即使 IP 策略允许也不回退。

指定原目的 IP 的 HTTP 规则也视为精确匹配。对于有效 HTTP Host 或 HTTPS 域名 SNI，
只有 `rules` 和域名放行项都不适用时，代理才按原目的 IPv4 地址和 TCP 端口判定。
先查 `allow_out_ips`（含运维放行），命中则允许；再查 `deny_out_ips`，命中则拒绝；均未命中则默认允许。
旧策略缺少 `deny_out_ips` 时，此处只接受显式 IP 授权。

没有有效 SNI 时，只有具备独立 IP 授权且没有规则覆盖该 HTTPS 端口才可透传，不能默认放行。详见[域名放行与规则重叠](./network-policy.md#域名放行与规则重叠)。

CubeEgress 通过版本对账保持 HTTP 与 stream 策略一致。确认更新前，stream worker 主动复核受影响的透传连接，
包括空闲连接，关闭不再符合透传条件的连接。已升级的 WebSocket 隧道中的帧不会被重新检查。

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

with Sandbox.create(allow_internet_access=False, network={"rules": rules}) as sb:
    sb.commands.run("curl -s https://www.example.com")  # → 上游
    sb.commands.run("curl -s https://example.com")      # 拒绝
```

匹配字段（全部可选，多个字段 AND 关系）：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `scheme` | `"http"` / `"https"` | 大小写不敏感。见[自定义 L7 端口](#自定义-l7-端口)。 |
| `port` | int | 要拦截的目的 TCP 端口，`1`–`65535`。必须与 `scheme` 同时设置。 |
| `sni` | string | TLS ClientHello 的 SNI；以 `*.` 开头时表示"任意子域"——`*.example.com` 同时命中 `www.example.com` 和 `foo.bar.example.com`，但**不**命中 apex |
| `host` | string | 匹配 HTTP `Host:` 头（自动去除端口）；通配语义与 `sni` 相同 |
| `method` | 方法列表 | 列表内 OR 关系（`["GET", "POST"]`） |
| `path` | string | 匹配 `ngx.var.uri`；默认精确匹配，或以单个 `*` 结尾的前缀匹配（如 `/v1/*`） |

请求要同时满足所有出现的字段；未出现的字段视作通配。

### 自定义 L7 端口

默认情况下，一条规则拦截经典的 `{80/http, 443/https}` 集合。可选
的 `port` + `scheme` 组合可以收窄或扩展哪个 TCP 端口会被送进代理：

| `port` | `scheme` | 拦截范围 |
| --- | --- | --- |
| 省略 | 省略 | `{80/http, 443/https}` —— 默认集合（向后兼容） |
| 省略 | `"http"` / `"https"` | 仅该 scheme 的默认端口（`http` → 80，`https` → 443） |
| 设置 | `"http"` / `"https"` | 仅拦截指定的 `(port, scheme)`，例如 `tcp/8443` 上的 HTTPS API |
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

with Sandbox.create(allow_internet_access=False, network={"rules": rules}) as sb:
    sb.commands.run("curl -s https://api.internal.example:8443/health")
    sb.commands.run("curl -s http://metrics.internal.example:18080/")
    sb.commands.run("curl -s https://public.example/")  # → 被代理
```

SDK 会提前检查部分格式错误。服务端校验以下约束，包括模板合并后的最终策略：

- 规则名不能为空或仅含空白，且在同一策略中必须唯一。`method` 数组不能包含空字符串；
  `audit` 只能为 `metadata`、`full` 或 `none`；每个注入项的 `header` 和 `secret` 均不能为空。
- HTTPS 检查 Host 与 SNI 是否一致时忽略大小写和单个 DNS 尾点。转发时保留原始 Host 头。
- `port` 必须在 `[1, 65535]`；`scheme` 必须是 `http` 或 `https`（大小写不敏感）。
- `host` 和 `sni` 均可指定域名、`*.` 通配域名或 `*`。仅显式 `scheme=http` 的 `host` 还接受单个非零 IPv4 地址（可带 `/32`），不接受子网 CIDR。
- `sni` 不接受 IP，也不能与 `scheme=http` 同时指定。省略 scheme 和端口时，带 `sni` 的规则仍牵引 80/443，但只可能匹配 HTTPS。
- **每沙箱同端口单 scheme 唯一**：单个沙箱内，所有 `allow_out` 域名
  条目与 `network.rules` 共享同一端口时必须使用同一 `scheme`
  （`http` / `https`）；冲突策略会返回 `400 Bad Request`。
- 牵引行与 IP 放行行共享 `allow_out_v3` 的 `8192` 条容量，没有单独的端口数上限。
- **仅 `allow_out` 域名要求 deny-all**：域名放行项（含自定义端口）必须配合
  `allow_internet_access=False` 或在 `deny_out` 中加入 `0.0.0.0/0`，
  即使同时配置了 `network.rules`。单独配置规则或与 IP 放行项组合时，哪怕
  `host` 或 `sni` 指定了域名，也不要求、更不会自动添加 deny-all。
  详见[默认放行的适用范围](./network-policy.md#default-allow-scope)。

省略 `port` 对 allow 和 deny 规则的含义不同。**allow** 规则省略
`port` 时只匹配对应 scheme 的默认端口。**deny** 规则省略 `port` 时，
还可匹配该主机上由其他规则或域名放行项牵引的端口，仍受显式 `scheme`
限制，本身不会额外牵引这些端口。例如 `deny
host="*.example.com"` 与 `allow host="api.example.com", port=8443,
scheme="https"` 同时存在时，deny 仍会命中
`api.example.com:8443`，最终结果由规则顺序（先命中先生效）决定。
若想放行这个例外，把更具体的 allow 规则放在前面。

::: tip 单层 vs 多层子域
`*.example.com` 不区分子域层数，**所有**结尾命中的子域都算。
若只想放行 `www.example.com` 和 `api.example.com`，请直接列出
这两个域名，不要使用 `*.example.com`。
:::

在 HTTP 阶段拒绝会返回 403；在 stream 阶段拒绝则直接断开连接，不会返回 HTTP 响应。

## 凭证注入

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

明文 HTTP 无法验证对端身份。沙箱可以独立选择目的 IP 和 `Host`。
即使 `Host` 精确匹配可信域名，CubeEgress 也会把注入的凭证发往沙箱选择的原始目的 IP，
不检查该地址是否属于这个域名。HTTPS 透传不注入请求头。

::: warning 优先使用 HTTPS
为注入规则显式指定 `scheme="https"` 和可信的精确域名，让代理校验上游证书。
省略 `scheme` 时规则也可能向明文 HTTP 请求注入凭证。只有通过独立网络控制
将实际可达的目的地址限制在可信服务范围内时，才考虑使用明文 HTTP 注入。
:::

## 访问审计

逐请求审计只覆盖明文 HTTP 和经 MITM 检查的 HTTPS。HTTPS 透传和 stream 阶段的拒绝不会产生 `http_request` 记录。排查 stream 拒绝时请查看 nginx 错误日志。规则的 `action.audit` 接受以下三个值：

| 级别 | 落盘内容 |
| --- | --- |
| `none` | 接受该值，但当前仍记录请求元数据 |
| `metadata`（默认） | 请求 ID、沙箱 ID/IP、目的 IP/端口、HTTP 方法/主机/路径/状态及收发字节、TLS SNI/版本/加密套件、命中规则及决策、耗时（微秒）、脱敏请求头 |
| `full` | 预留 —— 当前等同 `metadata`，未来用于完整请求/响应 body 抓取 |

对于 Cubelet 管理的策略，查到策略后，HTTP 和安全事件记录中的
`sandbox.policy_id` 使用稳定的沙箱 ID。策略查找和 `sandbox.src_ip`
仍使用沙箱 IP。升级 Cubelet 后，已有策略会在下次推送或 CubeEgress
启动引导时使用新的 ID。

日志在主机 `/data/log/cube-egress/access.jsonl`，每行一条事件：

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
    "duration_us": 384000
  },
  "redacted_request_headers": {
    "Content-Type": "application/json"
  }
}
```

没有值的字段会被省略。记录凭证注入时才有 `credentials`，发生安全事件或
上游失败时才有 `security`。`upstream_addr` 和 `upstream_status` 仅在
上游失败时出现在 `security` 中。

同一日志文件还落两类事件，schema 略有不同：

- **`security_event`** —— 用 `reason` 记录 Host/SNI 不一致、请求头注入失败或上游连接失败等事件的原因。
- **`tls_handshake`** —— 仅在 MITM 证书签发失败时发出，不覆盖客户端中途断开等其他握手失败。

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
- **未牵引流量** —— UDP、ICMP 和未命中牵引的 TCP 遵循 CubeVS 直连策略。
  仅放行域名不会开放 QUIC 所用的 UDP/443。

透传仍经过 CubeEgress，但不需要信任其 CA。关闭模板 CA 预置不会跳过 MITM；
客户端若不信任代理 CA，需要检查的 TLS 握手就会失败。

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

数据面按职责拆成 `CubeEgress/lua/` 下的多个模块：

| 文件 | Phase | 作用 |
| --- | --- | --- |
| `cert_signer.lua` | `ssl_certificate_by_lua` | 按 SNI 现场签发 leaf 证书 |
| `init_worker_phase.lua` / `bootstrap.lua` | `init_worker_by_lua`（worker 0）| 启动时从 Cubelet 内置 network runtime 拉取沙箱初始策略 |
| `access_phase.lua` | `access_by_lua`（`:8080` / `:18443`）| HTTP 策略、MITM 的 `Host == SNI` 校验、注入及按原目的地址转发 |
| `stream_phase.lua` | `preread_by_lua` / `log_by_lua`（`:8443`）| HTTPS 按 SNI 分流、透传连接跟踪和本地策略同步 |
| `ipv4.lua` | （模块）| 为策略校验和路由解析 IPv4 地址和 CIDR |
| `policy.lua` / `port_scheme.lua` | （模块）| 内存策略存储（`http`/`stream` 独立 shared dict）与 `(port, scheme)` 匹配 |
| `admin.lua` | `:9091` 上的 `content_by_lua`（`CUBE_EGRESS_ADMIN_PORT`） | 沙箱策略 CRUD API |
| `audit.lua` | `log_by_lua` / `ssl_certificate_by_lua` | 落 JSONL 请求审计与 TLS 握手事件日志 |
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
                                  " sandbox=", ngx.var.cube_client)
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
    listen 127.0.0.1:18443 ssl proxy_protocol;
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

lua 文件是烘进 cube-egress 容器镜像的：

```bash
cd CubeEgress && make build        # 重新构建镜像
sudo systemctl restart cube-sandbox-cube-egress
```

如果想**不重新打镜像**地快速迭代，把本地 `lua/` 目录 bind-mount
进运行中的容器，然后 reload：

```bash
sudo docker run -d --name cube-egress \
  --network=host \
  -v $PWD/CubeEgress/lua:/usr/local/openresty/nginx/lua:ro \
  -v $PWD/CubeEgress/nginx.conf:/usr/local/openresty/nginx/conf/nginx.conf:ro \
  ...其它启动参数...
sudo docker exec cube-egress nginx -s reload
```

### 自定义 phase 里能拿到什么

你的模块跑在 `access_by_lua` 或更靠后的 phase 时，下列东西已经
就绪：

| 来源 | 取法 | 用途 |
| --- | --- | --- |
| `ngx.ctx.cube_decision` | access_phase 留下的决策结构：`rule_name`、`allow`、`audit_level`、`inject_count` | 按命中规则分支 |
| `ngx.var.ssl_server_name` | 握手时记下的原始 SNI | 身份锁定路由 |
| `ngx.var.cube_audit_host` | 匹配 host（SNI > Host header > dst IP）| 端点查找 |
| `ngx.var.cube_client` | 来自透明套接字或内部 PROXY 头的沙箱 IP | 沙箱维度的状态 |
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
