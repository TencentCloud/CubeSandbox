# SDK 兼容性 E2E 测试覆盖盘点与优化建议

## 1. 阅读方式与统计口径

本文盘点 `tests/e2e/sdk_compat/cases/` 下的在线兼容性用例。每个共享用例会按
`SDK_E2E_BACKENDS` 参数化；因此“用例函数数”与 pytest 最终 node 数不同。
例如同时选择 `e2b,cubesandbox` 时，支持两个 backend 的一个函数通常产生两个
node。

用以下命令获取当前环境的准确集合：

```bash
cd tests/e2e/sdk_compat
pytest --collect-only -q
SDK_E2E_BACKENDS=e2b,cubesandbox pytest --collect-only -q
```

在线执行前必须加 `--run-e2e`。平台生命周期用例还需要：

```bash
SDK_E2E_PLATFORM_LIFECYCLE=true \
pytest --run-e2e -m "lifecycle and slow"
```

## 2. 当前覆盖清单

### 2.1 Lifecycle

| 文件 | 主要行为 | 能力/前提 | 风险与执行建议 |
| --- | --- | --- | --- |
| `cases/lifecycle/test_create.py` | 创建后的 `info`、Linux command smoke | `lifecycle` | P0/PR gate 候选 |
| `cases/lifecycle/test_connect.py` | connect 既有实例、ID 与文件/命令可用性，以及 running/paused sandbox 的显式 timeout 应用 | `lifecycle`；paused 用例还需 `pause_resume` | P1 |
| `cases/lifecycle/test_create_options.py` | metadata、env vars、timeout 和创建参数后的 command | `lifecycle` | P1 |
| `cases/lifecycle/test_pause_resume.py` | SDK pause、connect resume、文件/env/kernel 状态保留 | `pause_resume`，部分需 Code Interpreter | P1 |
| `cases/lifecycle/test_pause_resume_network.py` | pause/resume 后仍保持出站 deny/allowlist 与限制公网访问 token | `pause_resume` + 网络能力；ingress token 用例需 CubeProxy | P1 + `requires_internet` |
| `cases/lifecycle/test_rollback_clone.py` | rollback 异常/文件系统/kernel 状态，以及默认/并发 clone 和临时快照清理 | `rollback_clone`（仅 CubeSandbox），部分依赖 Code Interpreter | P1 |
| `cases/lifecycle/test_negative_and_timeout.py` | create/connect 目标不存在、删除后 pause、在线更新 timeout | `lifecycle`、`pause_resume`、`set_timeout` | P1 |
| `cases/lifecycle/test_kill.py` | kill 后不可连接、列表移除、重复 kill 终态语义 | `lifecycle` | P1 |
| `cases/lifecycle/test_list_metadata_filter.py` | 沙箱列表 `metadata` 过滤：E2B SDK 双重百分号编码的取值（空格、`/`、非 ASCII、`=`、`&`、`%`）、多 key 取 AND、旧调用方的单层编码（原样、`urlencode`、`quote`；被转义的 `&` 保留在值内）、手工拼 URL 时值内的 `&`/`=` 需双重编码、值不是 key=value 键值对时返回 400（v1 与 v2） | `lifecycle`；SDK 用例仅 `e2b` 后端执行 | P1 |
| `cases/lifecycle/test_list_state_filter.py` | `GET /v2/sandboxes` 的 `state` 逗号多值、任一非法值整体 400、默认列表只含 E2B 可解析状态、paused/running 隔离；E2B SDK `SandboxQuery(state=...)` | `lifecycle`；paused 用例另需 `pause_resume`；SDK 用例仅 `e2b` 后端执行 | P1 |
| `cases/lifecycle/test_auto_lifecycle.py` | 持续业务入站不暂停、空闲自动暂停、手动恢复与已授权流量唤醒、重入、auto-kill、主动 pause 与 timeout 的交互 | `platform_lifecycle`、节点空闲观测、CubeProxy；部分需 Code Interpreter | P1 + `slow`，每日运行 |
| `cases/lifecycle/test_restart_policy.py` | info 中的策略、默认 Never、非法取值拒绝、健康沙箱不重启、guest 崩溃后同 ID 且落盘文件仍在、删除不重启、达到 maxRestarts 放弃、退出码 0 只有 Always 重启、主进程非 0 退出、退避间隔、稳定期清零、退避中暂停、冷启动后暂停再恢复、退避中删除、存活探测失败 | `restart_policy`（仅 CubeSandbox）。随 `--run-e2e` 执行。模板暴露 envd 49983。暂停类另需 `pause_resume` | P1 控制面；崩溃、退出、退避与放弃为 P2/P3 + `slow` |

`platform_lifecycle` 验证节点空闲超时与经 CubeProxy 的流量唤醒。E2B 暂未启用是因为其 SDK
生命周期参数与 CubeAPI 字段尚未对齐，并非 E2B 后端的设计性限制。PR #988
修复该创建参数兼容问题；合并并完成部署验证后，应补充 E2B capability 并将
本组用例纳入双 backend 覆盖。

生命周期覆盖的强项是同时验证控制面 state、文件、kernel 状态和 command 数据面。
主动 pause 后的 auto-kill 用例验证生命周期 timeout 会销毁 paused 实例，
并确认实例已从 sandbox 列表中消失。

### 2.2 Commands

`cases/commands/test_run.py` 覆盖：

- stdout、stderr、非零 exit code；
- 环境变量；
- 特殊字符和多行输出；
- 缺失命令的 `127`；
- command timeout 的错误语义。

这些用例验证 adapter 对命令返回结果的归一化，是最适合作为 P0/P1 基础回归的
数据面测试。

### 2.3 Filesystem

`cases/filesystem/test_read_write.py` 覆盖：

- 文件 write/read round-trip；
- 覆盖写、多行文本和较深路径；
- 较大文本；
- 文件 API 与 shell 双向互操作；
- 读取不存在文件的错误语义；
- 二进制 `bytes` 和 `stream` 读取，包括空文件和 shell 创建的文件。

`cases/filesystem/test_extended.py` 覆盖 SDK 文件 API 的文件和目录元数据、
嵌套及空目录 list、exists、remove、rename 和 mkdir。

`cases/filesystem/test_batch_and_watch.py` 覆盖两个 SDK backend 的批量文件写入，
以及目录 create/write/remove 实时事件。

二进制内容已覆盖 `bytes` 和 `stream` 读取。尚未覆盖非 root 权限行为、
原子替换和并发文件访问。

### 2.4 Run code

`cases/run_code/test_python.py` 覆盖：

- 表达式结果文本；
- stdout 与 stderr 捕获；
- Python 错误和语法错误；
- 创建时环境变量继承与临时 per-call env 覆盖，仅在兼容 template 上设置 `SDK_E2E_RUN_CODE_ENV_INHERITANCE=true` 时启用；
- stateful kernel 变量保留。

这些场景要求 Code Interpreter 能力。它们验证的是框架归一化后的 `CodeResult`，而非单个 SDK 的内部响应格式。环境变量继承用例默认跳过，因为默认 template 不一定提供该行为，必须显式开启。

### 2.5 Network

`cases/network/test_policy.py` 覆盖创建时网络策略：

- `allow_out` 穿透 `deny_out=0.0.0.0/0`；
- deny-all 阻断公共 TCP；
- `allow_internet_access=False` 阻断公共 TCP；
- 禁用公共网络后指定 allowlist 仍可访问；
- 指定 deny target 时其他公共 target 仍可访问；
- 全局拒绝优先于显式放行，其他公网 TCP 仍可达（需通过
  `SDK_E2E_ALWAYS_DENIED_LINK_LOCAL_IP` 或 `SDK_E2E_ALWAYS_DENIED_PRIVATE_IP`
  指定未被拦截时可达的监听地址）；
- 无公网时 sandbox 内部 command 仍可运行；
- 限制公网 URL 访问时，缺失/错误 token 返回 403，`e2b-traffic-access-token`
  与 `cube-traffic-access-token` 携带正确 token 时均可访问。

`cases/network/test_dns_allow.py`（`network_dns_allow`，仅 CubeSandbox）
在 deny-all 下检查 IPv4 解析和 HTTP Host 或 TLS SNI，不能只看 TCP 是否连通。
精确域名放行不覆盖无关域名；`*.example.com` 放行子域名，拒绝根域名和无关域名。

`cases/network/test_port_scoped_allow.py`（`network_port_scoped`，两种 SDK）
在 deny-all 下用节点本地 TCP、UDP、ICMP 验证主机、端口和协议隔离。创建时拒绝
零地址、非法端口或协议组合，以及带端口且范围大于 `/32` 的子网。HTTPS 用例还需
`network_dns_allow`：匹配的 SNI 透传且不做 MITM，其他域名被拒，解析所得 IP 的
另一 TCP 端口仍被阻断。

`cases/network/test_policy_update.py` 覆盖运行中沙箱的策略原地替换
（`network_dynamic_update`，仅 CubeSandbox）：

- 放通创建时被阻断的目标；
- 保留 `allow_internet_access=False` 并省略 `allow_out` 时撤销原放行；
  替换为空策略则连隐式默认拒绝也会清除；
- 替换 allow list 时访问权限是「转移」而不是「叠加」；
- **被撤销的存量连接会被拆掉**——这一条是本功能与创建时策略的分界线：没有数据面
  重判的话，已经打开的通道会一直沿用创建时的判决；
- **更新后仍放行的存量连接不受影响**——上一条的必要配套，否则一个「任何更新都
  杀光所有 session」的实现也能通过上一条；
- 增加无关 IP 不影响原域名放行；域名策略更新后 DNS 仍可用，守住按需注入的解析器
  TCP/UDP 53 放行条目（仍受全局策略约束）。移除最后一个域名后，用预先解析的
  IPv4 地址验证 L4 撤销，避免将 DNS 失败当作端口被阻断；
- 撤销一个 HTTPS 域名后，其空闲 TLS 连接关闭且新连接被拒，另一个域名仍复用原连接。
  `SDK_E2E_DNS_ALLOW_DOMAIN` 和 `SDK_E2E_DNS_ALLOW_ALTERNATE_DOMAIN` 必须不同，
  且均支持在 443 端口通过 HTTP/1.1 长连接执行 `HEAD /`；
- **clone 继承的是更新后的策略而不是创建时的策略**，这条同时覆盖 read-your-writes：
  clone 在 update 返回后立刻做快照，spec 写入慢于响应就会失败；
- **收紧型 update 之后的 clone 不会更宽松** —— 这是 spec 落后时会静默放大权限的方向；
- clone 继承更新后的精确拒绝规则，覆盖同名域名放行，另一域名仍可达。
  替换克隆的策略时省略 `rules`，原域名恢复可达；
- **更新后的策略能扛过 pause/resume**，因为 pause 打包读的是 Cubelet 自己的 store，
  不是 network runtime 的 state file；
- 反复更新可收敛，守住增量 map diff 不漏删、不重复删。

L4 存量连接相关用例使用 `framework/network_probe.py` 里的 guest 侧 holder，它会
刻意持续向对端发包：被撤销的流是在 guest 下一次发包时才被重判的，光挂着一个
空闲 socket 观察不到任何现象。

`cases/network/test_l7_catch_all.py` 覆盖静态端口牵引下的 `"*"` L7 规则
（`network_l7_egress` + `network_dns_allow`，仅 CubeSandbox）：

- 端口 80 和 443 被静态牵引至 CubeEgress，HTTP/HTTPS 请求由 catch-all 放行；
- 该名字上另一个本来开放的非牵引端口在 L4 层保持阻断；
- 在被牵引的 HTTPS 端口上，直连 IP 且未携带 SNI 时被拒绝；
- 同时命中时，排在 catch-all 前面的规则先执行；
- 创建带凭证注入的 catch-all 规则会被接受。

`cases/network/test_l7_static_port_steer.py` 覆盖每个沙箱的静态端口牵引和跨规则校验
（`network_l7_egress` + `network_l7_custom_port`，仅 CubeSandbox）：

- 创建时拒绝同端口 scheme 冲突，以及未配合 deny-all 的裸域名或带端口域名放行；
- 拒绝零地址目标（`0.0.0.0:80`、`0.0.0.0/32`、SNI `0.0.0.0`）、未指定 scheme
  的 IP Host、HTTPS 下带端口后缀的 IP Host（`192.0.2.7/32:443`）或 IP SNI，
  以及 HTTP 下的通配符 SNI；
- 未放行的 `Host:port` 在 8001 至 8009 九个端口均返回 HTTP 403，证明请求已到达 CubeEgress；
- HTTPS 策略重叠时（`network_dynamic_update`），精确域名优先于通配符，
  长后缀优先于短后缀，通配符优先于兜底。域名放行胜出时必须携带 SNI，
  TLS 透传且不进行 MITM。
  `SDK_E2E_L7_LONGER_WILDCARD_HOST` 默认为 `docs.cloud.google.com`，可指定至少
  四级且访问 `/` 返回 2xx 或 3xx 的 HTTPS 域名。测试先验证精确放行是否可达，
  再比较由该域名生成的两级通配后缀。

`cases/network/test_template_network_merge.py` 验证创建时合并 `allow_out` 与模板的 IP 放行并继承
deny-all，仅用 `rules` 完整替换策略则清除两者。只有 `allow_out` 包含裸域名或
带端口的域名时才要求 deny-all。单独使用 `rules` 或搭配 IP/CIDR 时既不要求
也不会自动添加 deny-all。

域名和策略更新探测使用 `SDK_E2E_DNS_ALLOW_TCP_PORT`（默认 443）及
`SDK_E2E_DNS_ALLOW_SCHEME`（80 默认 `http`，其余默认 `https`）。非标准组合
使用 `<域名>:<端口>:<协议>` 放行。选择 HTTP 时，证书签发者检查使用 443；
撤销域名授权的空闲连接测试始终使用 HTTPS 443。

`cases/network/test_node_local_service.py` 在沙箱所在计算节点执行（需要
`cube-dev` 和 `ip`，可用 `SDK_E2E_NODE_IP` 指定默认路由以外的节点地址）。
在线更新用例使用临时端口和沙箱内的 Python 3（空闲连接用例还用 `mktemp`
创建就绪标记文件）。TLS 用例在测试节点上通过 `openssl req -addext` 生成
仅供探测客户端信任的证书。无需公网 DNS 或外部服务，节点级策略不能覆盖
待测的沙箱策略。

- 通过 TCP/UDP、ICMP 验证节点直连，通过节点 IP 的 HTTP 规则验证 CubeEgress 注入请求头。
- 由无关域名的 HTTPS 规则牵引端口。在线添加沙箱 `/32` `deny_out` 后，
  走 IP 回退的空闲连接必须主动关闭（不再发请求即收到 EOF 或重置），
  新连接握手也应被拒绝。移除拒绝项后恢复透传。
- HTTP 和 HTTPS 分别在同一端口核对服务端看到的源地址：直出时是沙箱 IP，
  仅授权一个域名后变为 `cube-dev` 网段外的代理地址，删除授权并恢复默认
  放行后重新变为原沙箱 IP。本项和上一项依赖默认放行，节点为私网地址时跳过。
- 端口仅由域名授权牵引、没有规则覆盖时，即使默认拒绝，显式 IP/TCP 放行
  仍允许不带 SNI 的 HTTPS 连接经代理透传。

`cases/network/test_l7_egress.py` 在另一域名的规则牵引的 443 端口上固定同一个
公网 IPv4，验证默认 TLS 透传、添加 `/32` 拒绝后阻断、再添加匹配的 TCP 放行后
恢复透传。该规则端口仍拒绝无 SNI 的连接。有效 HTTP Host 或 HTTPS 域名 SNI
不受规则和域名授权管辖时，CubeEgress 优先匹配沙箱 IP/TCP 放行，其次匹配沙箱
拒绝（含内置私网拒绝，`allow_internet_access=False` 等价于拒绝 `0.0.0.0/0`），
其余默认放行。全局拒绝仅由 CubeVS 执行。

同一文件还验证域名精确度相同时选择 `rules`，
即使后续规则的域名更精确，也按原顺序执行第一条完全匹配的规则。
进入规则后，显式拒绝或路径未命中都不会回退至 `allow_out` 或默认公网放行。
还验证请求头注入、MITM 签发者及 HTTPS Host 与 SNI 不一致时返回 HTTP 403。
精确路径与末尾 `*` 前缀规则匹配去掉查询串的规范化 URI。
域名拒绝须收到 HTTP 403 或 TLS 握手拒绝；客户端编码错误、DNS 失败和超时均不算。
`SDK_E2E_DNS_ALLOW_BLOCKED_DOMAIN`（默认 `example.org`）应指向授权范围外的
可达站点，避免把上游握手失败误判为策略拒绝。

`cases/network/test_l7_custom_port.py` 验证 HTTP 默认端口 80，拒绝指定端口却省略
scheme 或使用子网作为 Host 的规则。分别用 IP 和 `echo.example.test` 作为
Host 请求同一本地 HTTP 服务，核对回显的 Host 和注入标记。HTTPS 用例单独核对
MITM 签发者，仅对瞬时错误启动新 curl 进程重试，失败时报告各次结果。

`cases/framework/test_l7_egress_retry.py` 是本地 `framework` 测试，不是实机 E2E。
通过回环服务和 mock 验证重试预算（传输错误、502/504 重试，403 和成功响应不重试）、
拒绝判定、DNS 失败处理、授权与探测的 scheme/端口一致性及 curl 逐次诊断。

`cases/lifecycle/test_pause_resume_network.py` 覆盖 SDK pause + connect resume
后同一批创建时策略仍生效：

- `allow_internet_access=False` 与 `deny_out=0.0.0.0/0` 仍阻断出站；
- allowlist（禁用公网 + `allow_out`）仍只放行列出的 target；
- 限制公网访问在 resume 后仍要求 traffic access token（覆盖 CubeProxy
  HostIP 改写路径）。

当前以可配置的公共 TCP endpoint 验证 L3/L4 出站策略。仅依赖公网的用例带
`requires_internet`，运行器没有稳定公网时应使用
`SDK_E2E_SKIP_INTERNET_TESTS=true` 跳过。

### 2.6 Templates

`cases/templates/test_alias.py` 覆盖 list/get/build/delete 和 alias 生命周期。
此外会使用 writable layer 大小、暴露端口、HTTP probe 和环境变量构建模板，
并从 CubeAPI 返回的模板详情中校验这些高级参数。模板操作仅支持 CubeSandbox。

`cases/mcp/test_mcp_gateway.py` 在两个后端上覆盖与 E2B 兼容的 `mcp` 创建参数：
经 CubeProxy 列出并调用工具、Token 缺失或错误时返回 `401`、`connect` 后重新获取
Token、暂停/恢复、克隆（仅 CubeSandbox）、`mcp` 格式错误时 CubeAPI 返回 `400`，
以及服务名未知时 SDK 报错。用例依赖基于 `examples/mcp-gateway/template/Dockerfile`
构建的模板，通过 `SDK_E2E_MCP_TEMPLATE_ID` 指定（默认别名 `mcp-gateway`）。该模板不存在时，
整组用例跳过，不影响其他用例。

### 2.7 Concurrency

`cases/concurrency/test_isolation.py` 目前覆盖两个 sandbox 同路径不同内容的文件
隔离，第二个实例通过 `managed_control_sandbox` 创建和清理。

它证明了基础实例隔离，但不等于并发压力、资源竞争或多 worker 安全性验证。

### 2.8 Volume

`cases/volume/` 覆盖 Volume Plugin CRUD、sandbox 绑定/解绑和绑定期间禁止删除。它还验证同一个 Volume 可以在一个沙箱中保持读写，同时在另一个沙箱中以只读方式挂载，包括正常读取，以及 create、write、rename、delete 均被拒绝。这些用例仅适用于 CubeSandbox，默认使用 S3 driver，随 `--run-e2e` 执行，除非设置 `SDK_E2E_VOLUME_PLUGIN=false`。

`cases/volume/test_private_data.py` 要求 **CubeAPI、CubeMaster、Cubelet >= 0.8.0**
及支持 `private_data` 的插件。创建卷使用测试 adapter 的 HTTP client，不验证
SDK 的新增创建方法。它新增以下用例定义：

| 用例 | 断言 | 额外前提 |
| --- | --- | --- |
| 同卷读回 | sandbox 1 写入并 `sync` 后退出，sandbox 2 挂载原卷 ID 精确读回；create/GET/list 不返回 `private_data`，且 list 确实包含目标卷 | 有效的 `SDK_E2E_VOLUME_CRED_REF` |
| 兄弟 prefix 删除隔离 | 在 `a/`、`b/` 写入不同内容，停止 writer，要求 DELETE A=204、GET A=404，再由新 sandbox 挂载原 B 读回 | 有效的 `SDK_E2E_VOLUME_CRED_REF` |
| raw v2 输入拒绝 | 超过 1024 UTF-8 字节的 ASCII/多字节输入、真实 NUL、真实非 BMP 返回 400，不回显完整输入且 GET 查不到预留记录 | 不要求凭证引用；沿用当前仅 BMP 的 API 契约 |

`SDK_E2E_VOLUME_CRED_REF` 未设置或仅空白时，只跳过两个动态挂载用例。
四个 raw 输入检查仍运行，仍要求上述 v2 平台。
已设置但无效的引用、HTTP 错误或挂载失败均使测试失败。Controller 和实际运行
sandbox 的 Cubelet 主机都需配置该引用，并能访问已存在的平台默认桶。
`SDK_E2E_VOLUME_PREFIX` 是可选的相对测试根，未设置或仅空白时用 `sdk-e2e/`；
每个用例追加独立 UUID 和兄弟后缀。runner 无需对象存储密钥、额外 MinIO 凭证
或对象存储 SDK。
原有 Volume capability 和插件禁用门控继续生效。依赖插件的用例还会探测所选
driver，并在 driver、其配置文件或 Volume API 不存在时跳过；raw API 输入检查
发生在 CubeAPI 向插件分发之前，因此绕过该探测。

`cases/framework/test_volume_api_adapter.py` 离线验证 legacy/v2 路由、opaque
输入原样透传、无 fallback、raw 错误响应、凭证门控和局部清理行为。在线用例先
停止所有 sandbox 再删除卷，报告清理错误；Create 传输失败的结果未知，诊断中
标明需检查的唯一名称和 prefix。收集成功或 skip 不代表 live E2E 通过。新 sandbox
不保证跨节点或宿主 FUSE 冷缓存，也不直接验证对象数量、完整清桶或其他 S3 服务。

## 3. 覆盖边界

当前 suite 主要验证 Python SDK 的同步常用路径和 CubeSandbox/E2B 兼容表面：

- 已验证：创建、查询、命令、文本和二进制文件读取、Python code、pause/resume、kill、
  部分自动生命周期、基本出站策略、两实例文件隔离；
- 未验证：异步 SDK、流式输出、template/snapshot/metadata 完整 API、
  非 root 文件权限、完整 HTTP/HTTPS/L7/UDP-DNS 网络语义、取消与资源限制、真实并发
  负载、多节点故障恢复。

这不是缺陷清单本身；是否增加用例取决于 API 契约成熟度、环境可重复性和 CI
预算。下方优先级按“影响兼容性正确性与回归发现能力”排序。

## 4. 推荐补充用例

### P0：阻止兼容性假阳性

| 主题 | 建议用例 | 预期收益 | 建议位置 |
| --- | --- | --- | --- |
| Adapter contract | 为每个 adapter 建立 hermetic contract 测试：参数映射、结果归一化、异常映射、unsupported capability | 避免只有在线环境才能发现 adapter 回归 | `tests/e2e/sdk_compat/tests/` 或 adapter 邻近单测目录 |
| 清理语义 | running、paused、resume 失败、REST fallback、重复 teardown 的单测 | 防止在线 suite 泄漏实例 | `framework/cleanup` 单测 |
| Preflight | 缺失 SDK/key、health 异常、模板不存在/非 READY | 将配置错误提前到 session 开始 | `framework/preflight` 单测 |
| 关键 lifecycle 终态 | auto-kill 后 connect、command、list、REST 查询的一致终态断言 | 防止“请求失败但实例仍泄漏” | `cases/lifecycle/` |
| 报告数据契约 | JSONL schema、trace 截断、敏感字段脱敏、文件长度摘要 | 保证失败诊断可被 CI 消费且不会泄露 secret | `framework/trace`、`framework/reporting` 单测 |

### P1：每日兼容性与真实环境覆盖

| 主题 | 建议用例 | 预期收益 | 建议位置 |
| --- | --- | --- | --- |
| 生命周期竞争 | pause 与 timeout 同时发生、resume 请求重入、kill 与 resume 竞争 | 定位状态机与分布式锁问题 | `cases/lifecycle/` |
| 生命周期时间语义 | timeout 刷新、手动 pause 后 timeout、manual connect 后新 idle 周期、endAt 漂移边界 | 验证 lifecycle contract 而非单次状态 | `cases/lifecycle/` |
| 文件系统 | 非 root 权限、原子替换、并发文件访问 | 扩大 SDK 文件 API 兼容表面 | `cases/filesystem/` |
| 命令 | 工作目录、用户切换、信号/取消、输出截断、大输出与 timeout 后资源释放 | 捕获 process/stream 清理问题 | `cases/commands/` |
| Run code | 多单元异常后 kernel 是否可继续、超时、资源超限、富结果与图表、语言参数 | 验证解释器韧性 | `cases/run_code/` |
| Network DNS/UDP | 域名 allow/deny、DNS 解析失败、UDP DNS 请求响应 | 不能用 TCP 结果代替 DNS/UDP 策略 | `cases/network/` |
| Network HTTP/HTTPS | HTTP host/path/method、HTTPS SNI 与证书、代理行为 | 验证真实应用流量 | `cases/network/` |
| 双实例 | 同时 create/run/kill，多实例文件/环境/网络隔离 | 发现 ID、session 或网络规则串扰 | `cases/concurrency/` |

### P2：平台、性能与发布资格

| 主题 | 建议用例 | 预期收益 | 建议位置 |
| --- | --- | --- | --- |
| L7 策略 | rule 优先级、header 注入、audit、deny/allow 覆盖 | 覆盖当前 L3/L4 之外的策略平面 | `cases/network/` |
| 多节点 | sandbox 被调度到不同 compute node 时的 create/connect/pause/resume | 发现模板与路由不一致 | `cases/lifecycle/` 或新 `scheduling/` |
| 规模 | 固定小并发（例如 5/10）create-command-kill，统计失败和清理残留 | 及早发现资源竞争且控制 CI 成本 | `cases/concurrency/` |
| 故障注入 | CubeProxy 暂时不可达、CubeAPI 5xx、网络 target 波动 | 验证错误分类和报告质量 | 专用 chaos 环境 |
| 长运行 | 多次 auto-pause/resume 循环、磁盘写入后的状态保留、持续 idle timer 刷新 | 发布前发现资源泄漏和状态漂移 | `p3` lifecycle suite |

## 5. 框架优化建议

### 5.1 P0：为框架本身建立离线测试层

现状：`framework/` 和 `adapters/` 的正确性大多依赖在线 E2E 间接覆盖。
建议：增加纯 Python contract/unit tests，并将其纳入默认 PR gate。
收益：adapter 参数、等待、清理、preflight、trace 脱敏等回归无需真实 cluster
即可定位；在线 P0 可更小、更稳定。

### 5.2 P0：定义并版本化报告 schema

现状：JSONL 是诊断输出，但事件字段主要由代码约定。
建议：在 `framework/reporting.py` 旁定义 event schema/version，给每类事件写
schema 单测，并在报告中写入 schema version。
收益：CI、HTML 转换器和后续分析工具可以稳定消费报告，字段变更可控。

### 5.3 P1：将外部依赖探测升级为“可执行前提”

现状：网络 target、CubeProxy admin、模板与 Code Interpreter 的可用性部分依赖
运行时失败或 skip。
建议：为 `requires_internet`、Code Interpreter 与网络 target 增加可选的
session preflight；失败时记录明确原因、target 和建议，而不是由业务断言报错。
收益：减少“环境不通”伪装成“策略错误”的噪声。

### 5.4 P1：完善等待与重试诊断

现状：平台等待已使用退避轮询，但失败结果只保留最后状态。
建议：等待 helper 记录有界状态时间线（状态、时间、异常、list 结果），并把它
作为 assertion failure 和 JSONL 字段的一部分。
收益：快速判断是“未触发”“停在过渡态”“API 不可达”还是“状态与列表不一致”。

### 5.5 P1：提供标准化 peer sandbox fixture

现状：第二实例通过 `managed_control_sandbox` 手工创建，适合少数用例。
建议：在确认并发场景增长后提供 `sdk_peer_sandbox` 或工厂 fixture，支持 N 个
命名 peer、统一 metadata 和 cleanup。
收益：减少多实例用例重复代码，避免异常路径资源泄漏。

### 5.6 P2：CI 执行矩阵显式化

现状：README 描述 smoke/P0/P1/P2 范围，但未在本目录定义可审计的测试矩阵。
建议：以 CI workflow 或版本化配置明确以下 job：离线 framework 单测、
CubeSandbox P0、双 SDK P1、网络专用、平台生命周期每日、P3 长运行。
收益：测试成本、环境要求、owner 和失败升级路径透明，避免 marker 失去执行约束。

### 5.7 P2：并行执行准入

现状：pytest-xdist 已安装，但平台生命周期、共享公网 target 和环境容量对并发
敏感。
建议：在 CI 明确哪些 marker 可 `-n auto`，哪些必须串行；为并发 job 限制
sandbox 数量并在报告中记录 worker ID。
收益：缩短常规回归时间，同时避免 lifecycle/network 的偶发竞争。

## 6. 推荐实施顺序

1. 先补 trace/reporting、preflight、cleanup、adapter 的离线单测；
2. 再扩展 lifecycle 终态和时间语义、网络 DNS/HTTP/HTTPS；
3. 建立标准 peer fixture 后增加小并发隔离；
4. 最后进入多节点、故障注入和 P3 长运行覆盖。

每新增一项，应在 [用例编写指南](case-authoring.md) 更新范式，并在本文
“当前覆盖清单”中更新文件、前提和执行等级。
