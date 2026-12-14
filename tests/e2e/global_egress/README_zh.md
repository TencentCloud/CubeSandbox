# 平台全局出网策略 E2E 测试

覆盖平台全局出网策略从 CubeOps API、`cubeopscli`、OpsAgent、Cubelet 热重载到数据面拦截的端到端测试。

## 测试文件

- `test_framework.py` — 不依赖集群的客户端本地单元测试（直接运行 `pytest` 即可）。
- `test_policy_api.py` — CubeOps GET/PUT 接口、`enabled` 开关、参数校验、基于 `revision` 的乐观并发控制（`409`）与节点收敛。
- `test_cli.py` — `cubeopscli cluster global-egress get|set` 子命令与安全护栏。
- `test_dataplane.py` — 实机沙箱流量验证（全局拒绝优先级、热更新豁免、`enabled=false` 清空 map、存量连接踢断、默认 DNS 解析）。

## 运行前置条件

- 已启动 CubeOps（`:3010`）与 CubeAPI（`:3000`）的集群。
- `CUBE_TEMPLATE_ID` 指向可用模板（`test_dataplane.py` 需要）。
- `cubeopscli` 在 `PATH` 中（`test_cli.py` 需要）。
- 每个写操作用例都会在 teardown 中自动恢复原始全局策略，**请勿使用 `-n` 对同一集群并发执行**。

## 运行方式

仅跑本地单元测试（无需集群）：

```bash
cd tests/e2e/global_egress
python3 -m pytest
```

运行实机全量 E2E：

```bash
cd tests/e2e/global_egress
CUBEOPS_URL=http://127.0.0.1:3010 \
CUBE_API_URL=http://127.0.0.1:3000 \
CUBE_TEMPLATE_ID=tpl-xxxxxxxxxxxxxxxxxxxxxxxx \
python3 -m pytest --run-e2e
```

> 说明：`tests/e2e/sdk_compat` 不会修改集群级全局出网策略。如果在已开启全局拦截的集群上运行依赖内网/节点通信的 `sdk_compat` 用例，请提前配置好所需的 `allow_out` 豁免规则。
