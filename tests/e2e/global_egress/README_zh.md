# 平台全局出网策略 E2E 测试

覆盖平台全局出网策略从 CubeOps API、`cubeopscli`、OpsAgent、Cubelet 热重载到数据面拦截的端到端测试。

## 测试文件

- `test_framework.py` — 不依赖集群的客户端本地单元测试（直接运行 `pytest` 即可）。
- `test_policy_api.py` — 双列表 GET/PUT 接口、各 512 条上限、版本冲突（`409`）与节点实际生效条数。
- `test_cli.py` — `cubeopscli cluster global-egress get|set`、列表替换与清空、`.spec` 恢复、版本冲突和操作警告。
- `test_dataplane.py` — 全局放行覆盖两级拒绝及 L7、同一 TCP 连接的保留和重置、UDP/TCP 协议隔离、ICMP 回显、DNS 授权与撤销、域名学习（含 L7）、静态 IP 动态更新超过八个端口、八条端口规则与自定义 DNS 共存。
- `test_port_limits.py` — 域名及 L7 主机的端口规则八条成功、九条失败。

## 运行前置条件

- **仅在隔离测试集群运行。** 测试会替换全局策略（含 DNS 放行项），可能暂时放行或阻断所有沙箱的流量。设置 `GLOBAL_EGRESS_TEST_ALLOW_ALL=1` 还会测试覆盖全部沙箱出网限制的 `0.0.0.0/0`。
- 已启动 CubeOps（`:3010`）与 CubeAPI（`:3000`）。默认 OpsAgent 每 10 秒拉取，Cubelet 每 5 秒检查 JSON 文件。收敛检查要求测试开始时的健康节点在验证时仍健康，且所有健康节点都已应用目标版本、无错误。
- `CUBE_TEMPLATE_ID` 指向带 Python 3、使用平台 DNS、无预设网络规则的可用模板。平台 DNS 用例在修改策略前先用联网沙箱解析 `dns.google`；若基线失败，请检查报错中的实际解析器、当前全局策略及 DNS 服务。域名放行测试还需访问 TCP/443，L7 测试需要 CubeEgress。
  若[更换平台 DNS](../../../docs/zh/guide/network-policy.md#更换平台-dns) 后基线仍显示旧地址，请重建默认内存快照模板并将 `CUBE_TEMPLATE_ID` 指向新模板。构建时不要指定 `--dns`，否则测试的是自定义 DNS 授权。
- 本地流量测试需在计算节点运行，或将 `SDK_E2E_NODE_IP` 设为沙箱能访问的测试机 IPv4。允许沙箱访问测试机临时监听的 TCP/UDP 端口并允许 ICMP 回显。ICMP 用例需要沙箱内有支持 `-e` 的 `iputils ping`。存量 TCP 测试使用本地 HTTP/1.1 服务，不依赖外部服务。
- `cubeopscli` 在 `PATH` 中（`test_cli.py` 需要）。
- 每个写操作用例都会在 teardown 中自动恢复原始全局策略，**请勿使用 `-n` 对同一集群并发执行**。
- `CUBEOPS_USERNAME` / `CUBEOPS_PASSWORD` 用于 CubeOps 登录（默认 `admin` / `admin`），CubeAPI 开启认证时设置 `CUBE_API_KEY`。`CUBE_PYTHON_SDK_PATH` 可指定 Python SDK 目录，默认使用仓库的 `sdk/python`。
- `GLOBAL_EGRESS_CONVERGE_TIMEOUT` 控制版本收敛等待时间（默认 45 秒）；`GLOBAL_EGRESS_PROBE_TIMEOUT` 控制优先级用例的 TCP 探测超时（默认 5 秒）。

## 运行方式

仅跑本地单元测试（无需集群）：

```bash
cd tests/e2e/global_egress
python3 -m pytest
```

常规实机测试（通过 `-rs` 检查是否因缺少 CLI、模板、测试机 IP 或 `ping` 等跳过用例）：

```bash
cd tests/e2e/global_egress
CUBEOPS_URL=http://127.0.0.1:3010 \
CUBE_API_URL=http://127.0.0.1:3000 \
CUBE_TEMPLATE_ID=tpl-xxxxxxxxxxxxxxxxxxxxxxxx \
python3 -m pytest --run-e2e -rs
```

可在上述环境中分别启用以下专项测试：

- `CUBE_CUSTOM_DNS_TEMPLATE_ID`：显式指定 IPv4 DNS、无业务网络规则的模板。首个 IPv4 DNS 需支持通过 UDP/53 解析 `dns.google`，并接受 TCP/53 连接。
- `GLOBAL_EGRESS_DNS_CONTROL_PORT`：该 DNS 服务器上已监听的非 53 TCP 端口。先通过全局放行确认服务可达，再验证自定义 DNS 本身不会授权该端口。
- `GLOBAL_EGRESS_TEST_ALLOW_ALL=1`：**仅限可销毁的隔离集群**。验证 CLI 警告和全局 `/0` 放行前、生效时、撤销后的实际 IPv4 流量。

> `tests/e2e/sdk_compat` 不会修改全局策略。请先核对集群的 DNS 放行项，并避免全局放行覆盖沙箱拒绝或 L7 测试目标，即使节点本地 `common.global_egress_deny_enabled` 为 `false` 也一样。`test_dataplane.py` 中的全局黑名单数据面用例要求测试节点开启 `common.global_egress_deny_enabled: true`。
