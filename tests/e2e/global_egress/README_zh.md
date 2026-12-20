# 平台全局出网策略 E2E 测试

覆盖平台全局出网黑名单从计算节点本地 `Cubelet/dynamicconf/conf.yaml` 热重载到 CubeVS eBPF 数据面（`global_deny_out`）拦截的端到端测试。

## 测试文件

- `test_framework.py` — 离线验证真实打包 YAML 的改写与恢复、Map 延迟更新、超时和读取失败。安装和升级的策略继承由 `Cubelet/cmd/cubecli/commands/network/stage_config_test.go` 覆盖；容器重复部署由 `deploy/kubernetes/images/scripts/test-cubelet-policy.sh` 覆盖。
- `test_dataplane.py` — 全局黑名单优先级、开关、通过省略列表、`null`、`[]` 或删除策略解除已有拦截、非法热更新及修正、存量 TCP 会话撤销、UDP/TCP/ICMP、按需 DNS 放行、L7 和超过八个端口的静态 IP 放行。可选用例覆盖运维放行、自定义 DNS 和升级。
  牵引 HTTP 用例要求拦截前和解除后均返回 200 且回显注入标记。命中 `global_deny_out` 时只接受传输层错误（`ERROR:`），即使返回 HTTP 403 也判为失败。
- `test_port_limits.py` — 动态更新域名放行和 L7 规则后，验证九个端口均被牵引。

## 运行前置条件

- **仅在隔离的单节点环境运行。** 测试会原子改写 `common.global_egress_policy`，可能影响该节点所有沙箱的流量。请以 `operator_allow_out: []` 启动，避免原有放行项干扰拦截用例。
- 离线测试需要 `pytest` 和 `PyYAML`。实机测试还需安装 Python SDK 依赖，并有权限在计算节点上执行 `cubevsmapdump --map global_deny_out`。
- 已启动 Cubelet 与 CubeAPI（`:3000`）。通过 `CUBELET_DYNAMICCONF_PATH` 指定计算节点 `Cubelet/dynamicconf/conf.yaml` 路径（默认 `/usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml`）。
- `CUBE_TEMPLATE_ID` 指向带 Python 3、使用平台 DNS、无预设网络规则的可用模板。平台 DNS 用例会先清空 `global_deny_out`，再用联网沙箱解析 `dns.google` 建立基线。首个 IPv4 解析器需响应 UDP/53 并接受 TCP/53 连接。离线沙箱仅在有域名策略时自动放行这两个端口，全局拒绝仍优先。域名放行测试要求 `GET https://example.com/` 返回 2xx 或 3xx。撤销授权后，验证沙箱在该连接中使用的目标 IPv4 地址的 TCP/443 已被阻断。
- 本地流量测试需在计算节点运行，或将 `SDK_E2E_NODE_IP` 设为沙箱能访问的测试机 IPv4。允许沙箱访问测试机临时监听的 TCP/UDP 端口并允许 ICMP 回显。ICMP 用例需要沙箱内有支持 `-e` 的 `iputils ping`。
- 修改 `Cubelet/dynamicconf/conf.yaml` 的用例会备份并在 teardown 中自动恢复原始配置，**请勿使用 `-n` 对同一节点并发执行**。
- CubeAPI 开启认证时设置 `CUBE_API_KEY`。`CUBE_PYTHON_SDK_PATH` 可指定 Python SDK 目录，默认使用仓库的 `sdk/python`。
- 修改前、写入有效配置后和恢复时，测试轮询 `global_deny_out` 直到实际 CIDR 与预期一致。`GLOBAL_EGRESS_RELOAD_TIMEOUT` 默认 `30` 秒。非法配置用例会持续检查至少一个完整的 10 秒文件检查周期。`GLOBAL_EGRESS_PROBE_TIMEOUT` 控制优先级用例的 TCP 探测超时（默认 `5` 秒）。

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

- `CUBE_CUSTOM_DNS_TEMPLATE_ID`：显式指定 IPv4 DNS、无业务网络规则的模板。首个 IPv4 DNS 需支持通过 UDP/53 解析 `dns.google`，并接受 TCP/53 连接。
- `GLOBAL_EGRESS_DNS_CONTROL_PORT`：该 DNS 服务器上已监听的非 53 TCP 端口。先验证显式放行时可达，再验证自定义 DNS 本身不会授权该端口。
- `GLOBAL_EGRESS_RESTART_HOOK`：本地可执行文件路径，负责重启 Cubelet、保留运行中的沙箱并等待 Cubelet 和 CubeEgress 就绪（无参数，每次超时 120 秒）。此用例临时将 `operator_allow_out` 从 CIDR 收窄为 TCP 端口。已有沙箱在替换策略前保留旧授权，克隆和新建沙箱仅获取当前授权。用例还验证全局拒绝和 L7 HTTP 拒绝，最后恢复列表。含清理共调用三次；不设置则不重启。
- `GLOBAL_EGRESS_LEGACY_SANDBOX_ID`：升级前创建、仍在运行且可丢弃的测试沙箱，需已配置域名策略，显式指定的 IPv4 解析器已记录在 `dnsAllowOutCIDRs`。测试将其网络策略替换为 `allow_out: ["dns.google"]` 加默认拒绝（deny-all，不使用 `rules`），在替换前后验证 UDP/TCP 53。测试**不恢复沙箱策略，也不删除该沙箱**，请在测试后自行清理。

### 更新失败、重启及克隆

仅在**专用单计算节点**上执行 `python3 -m pytest --run-e2e -k test_policy_recovery_and_clone`，需能同时容纳父沙箱和两个克隆。未指定 `GLOBAL_EGRESS_RECOVERY_HOOK` 时跳过。该变量指向本地可执行文件，调用形式为 `HOOK 操作 父沙箱ID`（每次超时 120 秒）：

- `stop-egress`：确认节点上只有该父沙箱，暂停其他调度并等待 CubeEgress 停止。
- `start-egress`：确保 CubeEgress 就绪并恢复调度。即使 `stop-egress` 失败也会在 `finally` 中调用，须支持重复执行。
- `restart-cubelet`：再次检查隔离条件，在不重建沙箱的前提下重启 Cubelet，确认进程已更换，等待两个服务就绪并恢复调度。

异常时由钩子负责恢复服务及调度。需安装 `openssl`，并允许通过 `cubevsmapdump` 读取 `allow_out_v3`、读取 Cubelet 快照（`CUBELET_NETWORK_STATE_DIR`，默认 `/dev/shm/cubelet/network-runtime/state`）、bootstrap 快照（`CUBE_EGRESS_BOOTSTRAP_URL`，默认 `http://127.0.0.1:9998/v1/policies/dump`）及 CubeEgress 管理接口（`CUBE_EGRESS_ADMIN_URL`，默认 `http://127.0.0.1:9091`）。

更新失败后，代理恢复、Cubelet 重启及第一次克隆均应保留旧策略。显式重试只应递增一次版本，第二个克隆继承新策略，第一个克隆不受影响，重复提交应保持幂等。用例核对 API、落盘状态、bootstrap、HTTP/stream 版本、TAP 引流和本地 HTTP/HTTPS 流量。
