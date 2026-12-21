# 平台全局出网策略 E2E 测试

覆盖平台全局出网黑名单和 DNS 学习服务器 IP 校验从计算节点本地 `Cubelet/dynamicconf/conf.yaml` 热重载到 CubeVS eBPF 数据面（`global_deny_out`、`dns_learn_ipchk`）的端到端测试。

## 测试文件

- `test_framework.py` — 离线验证真实打包 YAML 的改写与恢复、Map 延迟更新、超时和读取失败。安装和升级的策略继承由 `Cubelet/cmd/cubecli/commands/network/stage_config_test.go` 覆盖；容器重复部署由 `deploy/kubernetes/images/scripts/test-cubelet-policy.sh` 覆盖。
- `test_dataplane.py` — 全局黑名单优先级、开关、通过省略列表、`null`、`[]` 或删除策略解除已有拦截、非法热更新及修正、存量 TCP 会话撤销、UDP/TCP/ICMP、DNS 和静态 IP 端口限制。当 `dns_learn_server_ip_check_enabled` 开启时，对未授权解析器的 `/32` 放行只能恢复 UDP/53，不能学习；关闭开关后恢复原有学习路径。可选用例覆盖运维放行、L7 和升级。
- `test_port_limits.py` — 域名及 L7 主机的端口规则八条成功、九条失败。

## 运行前置条件

- **仅在隔离的单节点环境运行。** 测试会原子改写 `common.global_egress_policy`，可能影响该节点所有沙箱的流量。请以 `operator_allow_out: []` 启动，避免原有放行项干扰拦截用例。
- 离线测试需要 `pytest` 和 `PyYAML`。实机测试还需安装 Python SDK 依赖，并有权限在计算节点上执行 `cubevsmapdump --map global_deny_out` 与 `cubevsmapdump --map dns_learn_ipchk`。
- 已启动 Cubelet 与 CubeAPI（`:3000`）。通过 `CUBELET_DYNAMICCONF_PATH` 指定计算节点 `Cubelet/dynamicconf/conf.yaml` 路径（默认 `/usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml`）。
- `CUBE_TEMPLATE_ID` 指向带 Python 3、使用平台 DNS、无预设网络规则的可用模板。平台 DNS 用例会先清空 `global_deny_out`，再用联网沙箱解析 `dns.google` 建立基线。域名放行测试还需访问 TCP/443。未授权解析器用例会把一个不是沙箱解析器、但能应答的 DNS 按 `/32` 放行，并直接向它查询。公网解析器不可达时设置 `GLOBAL_EGRESS_UNAUTHORIZED_DNS`。当 `common.dns_learn_server_ip_check_enabled` 开启时，学习还要求 `allow_out_v3` 中存在静态 `(解析器, 53, UDP)` `/56` 行；仅有 `/32` 解析器放行不够。详见[平台全局出网策略](../../../docs/zh/guide/network-policy.md#平台全局出网策略)。
- 本地流量测试需在计算节点运行，或将 `SDK_E2E_NODE_IP` 设为沙箱能访问的测试机 IPv4。允许沙箱访问测试机临时监听的 TCP/UDP 端口并允许 ICMP 回显。ICMP 用例需要沙箱内有支持 `-e` 的 `iputils ping`。
- 每个写操作用例都会在 teardown 中自动恢复原始 `Cubelet/dynamicconf/conf.yaml`，**请勿使用 `-n` 对同一节点并发执行**。
- CubeAPI 开启认证时设置 `CUBE_API_KEY`。`CUBE_PYTHON_SDK_PATH` 可指定 Python SDK 目录，默认使用仓库的 `sdk/python`。
- 修改前、写入有效配置后和恢复时，测试轮询 `global_deny_out` 直到实际 CIDR 与预期一致，并轮询 `dns_learn_ipchk` 直到与 `common.dns_learn_server_ip_check_enabled` 一致（缺键按 `false`）。`GLOBAL_EGRESS_RELOAD_TIMEOUT` 默认 `30` 秒。非法配置用例会持续检查至少一个完整的 10 秒文件检查周期。`GLOBAL_EGRESS_PROBE_TIMEOUT` 控制优先级用例的 TCP 探测超时（默认 `5` 秒）。

## 运行方式

仅跑本地单元测试（无需集群）：

```bash
cd tests/e2e/global_egress
python3 -m pytest
```

常规实机测试（通过 `-rs` 检查是否因缺少配置文件、模板、测试机 IP 或 `ping` 等跳过用例）：

```bash
cd tests/e2e/global_egress
CUBELET_DYNAMICCONF_PATH=/usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml \
CUBE_API_URL=http://127.0.0.1:3000 \
CUBE_TEMPLATE_ID=tpl-xxxxxxxxxxxxxxxxxxxxxxxx \
python3 -m pytest --run-e2e -rs
```

可在上述环境中分别启用以下专项测试：

- `GLOBAL_EGRESS_UNAUTHORIZED_DNS`：不是模板解析器、且能通过 UDP/53 解析 `dns.google` 的 IPv4 DNS。当 `1.1.1.1`、`8.8.8.8`、`9.9.9.9` 不可达时，供 DNS 学习 IP 校验用例使用。
- `CUBE_CUSTOM_DNS_TEMPLATE_ID`：显式指定 IPv4 DNS、无业务网络规则的模板。首个 IPv4 DNS 需支持通过 UDP/53 解析 `dns.google`，并接受 TCP/53 连接。
- `GLOBAL_EGRESS_DNS_CONTROL_PORT`：该 DNS 服务器上已监听的非 53 TCP 端口。先验证显式放行时可达，再验证自定义 DNS 本身不会授权该端口。
- `GLOBAL_EGRESS_RESTART_HOOK`：本地可执行文件路径，负责重启 Cubelet、保留运行中的沙箱并等待 Cubelet 和 CubeEgress 就绪（无参数，每次超时 120 秒）。此用例临时将 `operator_allow_out` 从 CIDR 收窄为 TCP 端口，验证新旧沙箱、动态替换、全局拒绝和 L7 HTTP 拒绝，最后恢复列表。含清理共调用三次；不设置则不重启。
- `GLOBAL_EGRESS_LEGACY_SANDBOX_ID`：升级前创建、仍在运行且可丢弃的测试沙箱，显式指定的 IPv4 解析器需已记录在 `dnsAllowOutCIDRs`（且已配置域名规则）。测试将其网络策略替换为带域名白名单与默认拒绝的策略，在替换前后验证 UDP/TCP 53。测试**不恢复沙箱策略，也不删除该沙箱**，请在测试后自行清理。
