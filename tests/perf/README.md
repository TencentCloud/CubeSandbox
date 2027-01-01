# 性能测试

`tests/perf` 提供以下性能测试。

- `cubebench.sh delete-bench` 使用 Python SDK 测量固定存量下的并发删除性能。
- `cubebench.sh`：通用性能测试，覆盖冷启动、部署密度、快照、回滚、克隆、暂停和恢复，生成 Markdown 报告。
- `cubebench_jfs_local.py` / `cubebench_jfs_cross_node.py` / `cubebench_jfs_report.py`：在控制节点本机执行 JuiceFS 本地与跨节点生命周期测试，并将 JSON 渲染为 Markdown 表格。
- `cubebench_cubestor_local.py` / `cubebench_cubestor_cross_node.py` / `cubebench_cubestor_report.py`：在控制节点本机执行 Cubestor 本地与跨节点生命周期测试，并将 JSON 渲染为 Markdown 表格。

请在仓库根目录执行本文命令。性能测试应在专用测试集群运行，不要与生产负载混用。

## 通用性能测试 `cubebench.sh`

### 前置条件

运行 3.x 测试前先构建测试镜像：

```bash
make -C examples/cube-bench
```

4.x 测试需要 `python3-venv`，脚本会在临时虚拟环境中安装本仓库的 Python SDK。运行机还需要能访问 CubeAPI、CubeProxy 和 CubeMaster，并安装 `cubemastercli`。

测试会创建大量沙箱。应按 `cubebench.sh` 文件开头的说明提高各 Cubelet 节点的 `host.quota`，否则结果可能受调度配额限制。

> **警告：** `run` 会在每项测试前删除集群所有节点上的全部现有沙箱，但不会删除模板。脚本默认要求交互确认；仅应在确认可清空的测试集群使用 `-y` 或 `CUBE_BENCH_YES=1`。

### SDK 并发删除

`delete-bench` 单独执行，不加入 `run`。它只删除本次创建并取得 ID 的沙箱，不调用集群清空命令。请在专用集群上使用已就绪的模板，先检查配额和内存余量。

```bash
# 预览执行计划，无需安装 SDK 或连接集群
bash tests/perf/cubebench.sh delete-bench --population 250 --preview

# 在虚拟环境中安装当前仓库的 SDK
python3 -m pip install -e ./sdk/python
export CUBE_API_URL=http://127.0.0.1:3000
export CUBE_TEMPLATE_ID='<ready-template-id>'
# 如部署需要认证，请在环境中设置 CUBE_API_KEY
bash tests/perf/cubebench.sh delete-bench --population 250 \
  --levels 1,5,10,20,50 --rounds 3 --output ./delete-250
```

`--population` 指定每批开始时本次测试中处于 `running` 状态的沙箱数。默认按 1、5、10、20、50 的顺序各执行一批，共 3 轮，合计 258 个计时请求。并发数不得超过存量。存量小于 50 时，需显式指定并发档位，例如 `--population 20 --levels 1,5,10,20`。

每批前补足存量并逐个核实状态，创建和核验耗时不计入删除延迟。可用 `--create-workers` 控制准备和清理的并发数，默认为 8。

首次按 Ctrl-C 后，脚本会在当前阶段结束后停止并尝试清理。再次按 Ctrl-C 会使用原有信号处理方式，可能中断清理并留下测试沙箱。

输出目录须为新目录。省略 `--output` 时会创建临时目录并打印路径。`summary.json` 保存参数、逐请求记录、错误和未确认清理的 ID，`report.md` 每批一行。

| 指标 | 测量口径 |
|---|---|
| SDK P50 / P95 | 同一批中单个 `Sandbox.kill()` 调用的耗时，按 nearest rank 计算。并发为 1 时只有一个样本。存量核验会关闭句柄连接以限制文件描述符数，因此每次计时删除都包含重新建连的耗时 |
| Last response | 从同步发起删除到最后一个 SDK 调用返回 |
| All absent | 从同步发起删除到所有目标的 `get_info()` 都返回 404。查询在全部删除调用返回后开始，包含轮询开销，不能证明底层资源已全部释放 |

最后一个删除请求返回后，脚本默认每 0.1 秒查询一次（`--poll-interval`），30 秒后停止发起新查询（`--confirm-timeout`）。已发出的查询仍受 SDK 的 HTTP 超时限制。若它在截止后返回 404，脚本确认该沙箱已消失，并按实际返回时间计算 All absent。

删除请求本身返回 404 仍算失败。删除失败或未能确认目标消失时，脚本停止后续批次、尝试清理并以非零状态退出。报告保留 HTTP 状态码、已识别的资源不足提示和系统错误码，不写入原始响应正文。遇到 `EMFILE` 时检查客户端文件描述符上限，遇到 `no more resource` 时检查集群余量和 `host.quota`。

沙箱的空闲超时 `--ttl` 默认为 1800 秒，应覆盖整次运行。若创建响应丢失或进程被强制终止，请根据启动时打印的 `cubebench_run` 元数据标记核对残留沙箱。脚本不会按名称或模板推断归属。

### 常用命令

```bash
# 查看帮助和可选测试章节
bash tests/perf/cubebench.sh help
bash tests/perf/cubebench.sh sections

# 执行全部测试（执行前交互确认）
bash tests/perf/cubebench.sh

# 仅测试 4.3“从快照创建沙箱”
bash tests/perf/cubebench.sh run 4.3

# 执行整个第 4 章；-y 跳过删除沙箱的确认
bash tests/perf/cubebench.sh run -y 4

# 将报告写到指定文件
OUTPUT_MD=/tmp/cubebench-4.3.md \
  bash tests/perf/cubebench.sh run 4.3
```

多节点集群示例：

```bash
CUBE_MASTER_IP=21.130.247.183 \
CUBE_API_URL=http://21.130.247.183:3000 \
CUBE_PROXY_NODE_IP=21.130.247.183 \
  bash tests/perf/cubebench.sh run 3.2 4
```

3.3 会读取运行机的内存数据，因此只适用于运行机本身就是 Cubelet 的单节点部署；多节点环境会跳过该项。完整环境变量和故障排查说明可执行 `help` 或查看 `cubebench.sh` 文件头部。

## JuiceFS 生命周期性能测试

### 安装 Python SDK

本机和跨节点测试都应直接在 `CUBE_CONTROL_NODE`（以下例子为 c1）运行。脚本在本机访问 Docker 中的 Cube 数据库，并运行 `cubeopscli`；不需要 SSH 到计算节点。

```bash
python3 -m venv /tmp/cube-perf-venv
source /tmp/cube-perf-venv/bin/activate
pip install -e ./sdk/python
```

### 环境变量

```bash
export CUBE_API_URL=http://<cubeapi-host>:3000
export CUBE_PROXY_NODE_IP=<cubeproxy-ip>
export CUBE_CONTROL_NODE=c1
export CUBE_NODES="c1=<c1-ip>,c2=<c2-ip>,c3=<c3-ip>"
```

`CUBE_API_URL` 可以是 CubeAPI 所在节点或负载均衡地址；`CUBE_PROXY_NODE_IP` 填 CubeProxy 所在节点的可访问 IP，两者可以不同。`CUBE_CONTROL_NODE` 是运行 Docker/MySQL 和 `cubeopscli` 的控制节点；两个脚本都在 c1 执行。

可选地复制并加载配置模板，避免在每个 shell 中重复设置变量：

```bash
cp tests/perf/env.example tests/perf/.env
${EDITOR:-vi} tests/perf/.env
source tests/perf/.env
```

### 测试场景

| `--section` | 测试内容 |
| --- | --- |
| `template` | 从模板在 `origin` 节点启动沙箱 |
| `snapshot` | 在 `origin` 节点创建快照，并等待远端数据就绪 |
| `fromsnap-local` | 从快照在 `origin` 节点启动 |
| `fromsnap-cold` | 每个样本创建新快照，再在 `target` 节点启动；不执行 warmup |
| `fromsnap-warm` | 复用一个快照在 `target` 节点启动 |
| `pause-local` | 在 `origin` 节点暂停并原地恢复 |
| `pause-cross` | 暂停后仅保留 `target` 可调度，验证跨节点恢复 |
| `local` | 执行 `template`、`snapshot`、`fromsnap-local`、`pause-local` |
| `all` | 跨节点脚本执行 `fromsnap-cold`、`fromsnap-warm`；传入 `--allow-node-isolation` 才包含 `pause-cross` |

本机脚本仅接受 `local` 及四个本机场景；它在 `origin`（默认 c2）创建、暂停并恢复沙箱。脚本本身仍在 c1 执行，以访问控制面的 Docker/MySQL。跨节点脚本仅接受跨节点场景，且 `origin` 与 `target` 必须不同。

### 完整命令

先在 c1 执行 JuiceFS 本机相关性能测试：

```bash
python3 tests/perf/cubebench_jfs_local.py \
  <tpl-id> \
  --section local \
  --origin c2 \
  --samples 10 \
  --concurrency 1 5 10 \
  --warmups 3 \
  --round-gap 10 \
  --label "$(date +%F), c2 local, bundled MinIO" \
  --out /tmp/jfs-local-perf.json
```

再在 c1 执行 c2 → c3 的跨节点测试：

```bash
python3 tests/perf/cubebench_jfs_cross_node.py \
  <tpl-id> \
  --section all \
  --origin c2 \
  --target c3 \
  --samples 10 \
  --concurrency 1 5 10 \
  --warmups 3 \
  --round-gap 10 \
  --allow-node-isolation \
  --label "$(date +%F), c2-to-c3, bundled MinIO" \
  --out /tmp/jfs-cross-node-perf.json
```

将本机和跨节点 JSON 渲染为报告第 4.1–4.4 节对应的 Markdown 表格：

```bash
python3 tests/perf/cubebench_jfs_report.py \
  /tmp/jfs-local-perf.json \
  /tmp/jfs-cross-node-perf.json \
  --out /tmp/jfs-perf-tables.md
```

> **注意：** `pause-cross` 会通过 `cubeopscli` 临时隔离除 `target` 外的节点，并在测试结束或异常时尝试恢复。只应在允许改变调度状态的专用测试集群传入 `--allow-node-isolation`。运行前后建议使用 `cubeopscli node list` 检查隔离状态。

`--samples` 必须为正数，并能被 `--concurrency` 中的每个并发数整除。例如，并发为 `1 5 10` 时，样本数可使用 `10`、`20` 等值。

与 [CubeSandbox JuiceFS 多节点性能基准测试报告](../../docs/zh/blog/posts/2026-11-04-cubesandbox-juicefs-perf-benchmark.md) 同口径对比时：整套测试开始前删除全部沙箱，并清理各节点 JuiceFS 磁盘缓存与 Linux 页缓存；测试格与批次之间不再清缓存。runtime snapshot 恢复的前一到两个批次可能仍在将 guest 页面载入本地缓存并出现瞬时探活延迟，因此正式对比建议 `--warmups 3`；`fromsnap-cold` 按设计始终不执行 warmup。

### 参数说明

```text
template                 READY 的 JFS 模板 ID
--section NAME           本机脚本默认 local；跨节点脚本默认 all
--origin NODE            被测源节点；本机脚本默认 c2
--target NODE            跨节点脚本的目标节点名，必填
--samples N              每个场景、每个并发度的有效样本总数，默认 10
--concurrency N [...]    并发度列表，默认 1 5 10
--warmups N              正式计数前的预热批次数，默认 1；runtime snapshot 场景建议 3
--round-gap SECONDS      每批测试后的固定等待时间
--gap-range MIN MAX      每批测试后的随机等待时间
--allow-node-isolation   允许 pause-cross 临时修改集群调度状态
--label TEXT             写入结果的部署、版本或对象存储说明
--out PATH               JSON 输出路径，必填；执行中持续保存部分结果
```

查看脚本自身的最新参数：

```bash
python3 tests/perf/cubebench_jfs_local.py --help
python3 tests/perf/cubebench_jfs_cross_node.py --help
```

## Cubestor 生命周期性能测试

### 环境准备

本机和跨节点脚本均直接在 `CUBE_CONTROL_NODE`（以下例子为 `c1`）执行，通过本机 Docker MySQL 容器查询 `remote_status`，通过本机 `cubeopscli` 控制跨节点恢复时的临时节点隔离，不需要 SSH 到计算节点。

Python SDK 安装与环境变量配置与上方 JuiceFS 测试共用同一套方式（可参考 `tests/perf/env.example`）：

```bash
python3 -m venv /tmp/cube-perf-venv
source /tmp/cube-perf-venv/bin/activate
pip install -e ./sdk/python

export CUBE_API_URL=http://<cubeapi-host>:3000
export CUBE_PROXY_NODE_IP=<cubeproxy-ip>
export CUBE_CONTROL_NODE=c1
export CUBE_NODES="c1=<c1-ip>,c2=<c2-ip>,c3=<c3-ip>"
# 如果集群启用了鉴权，取消下一行注释并填写密钥：
# export CUBE_API_KEY=<api-key>
```

### 测试场景

| `--section` | 测试内容 |
| --- | --- |
| `template` | 从 `cubestor` 模板在 `origin` 节点启动沙箱（本机默认 1 批 warmup） |
| `snapshot` | 在 `origin` 节点并发创建快照，并等待 `remote_status=ready` |
| `fromsnap-local` | 复用一个本机快照在 `origin` 节点启动（本机默认 1 批 warmup） |
| `pause-local` | 在 `origin` 节点暂停、等待 `remote_status=ready` 后原地恢复 |
| `fromsnap-cold` | 每个样本在 `origin` 创建新快照、等待 `remote_status=ready` 后在 `target` 冷启动（固定不 warmup） |
| `pause-cross` | 在 `origin` 暂停、等待 `remote_status=ready` 后仅保留 `target` 可调度并跨节点恢复 |
| `local` | 本机脚本默认，依次执行 `template`、`snapshot`、`fromsnap-local`、`pause-local` |
| `all` | 跨节点脚本默认，执行 `fromsnap-cold`；传入 `--allow-node-isolation` 时同时包含 `pause-cross` |

> **说明：** Cubestor 的快照在 `create_snapshot` 返回后由后台异步上传至共享层（`remote_status=inprogress`）。脚本在清理快照前会自动等待发布落定，避免触发 CubeMaster `130409` 删除保护错误。

### 完整命令

先在 `c1` 执行 Cubestor 本机生命周期测试（默认 `--samples 10`、`--concurrency 1 5 10`、`--warmups 0`、`--section-warmups template=1 fromsnap-local=1`、`--round-gap 3`）：

```bash
python3 tests/perf/cubebench_cubestor_local.py \
  <tpl-id> \
  --origin c2 \
  --frontend nvme \
  --samples 10 \
  --concurrency 1 5 10 \
  --round-gap 3 \
  --label "$(date +%F), c2 cubestor nvme local" \
  --out /tmp/cubestor-local-perf.json
```

再在 `c1` 执行 `c2 → c3` 跨节点测试：

```bash
python3 tests/perf/cubebench_cubestor_cross_node.py \
  <tpl-id> \
  --origin c2 \
  --target c3 \
  --frontend nvme \
  --samples 10 \
  --concurrency 1 5 10 \
  --round-gap 3 \
  --allow-node-isolation \
  --label "$(date +%F), c2-to-c3 cubestor nvme cross" \
  --out /tmp/cubestor-cross-perf.json
```

将本机与跨节点 JSON 渲染为 [CubeSandbox Cubestor 多节点性能基准测试报告](../../docs/zh/blog/posts/2026-12-04-cubesandbox-cubestor-perf-benchmark.md) 对应的 5 节 Markdown 表格：

```bash
python3 tests/perf/cubebench_cubestor_report.py \
  /tmp/cubestor-local-perf.json \
  /tmp/cubestor-cross-perf.json \
  --out /tmp/cubestor-perf-tables.md
```

查看最新参数：

```bash
python3 tests/perf/cubebench_cubestor_local.py --help
python3 tests/perf/cubebench_cubestor_cross_node.py --help
```

## 结果说明

`cubebench.sh` 生成 Markdown 报告。JuiceFS 与 Cubestor 生命周期脚本均生成 JSON，其中：

- `rows` 保存正式样本，`warmups` 保存预热数据；
- `summary.valid=true` 表示样本数完整，且测试与清理均未报错；
- `summary.metrics.*.avg` 和 `p95` 的单位均为毫秒；
- `errors` 非零或 `valid=false` 时，不应使用该单元格的平均值和 P95；
- `skipped` 记录因参数或后端限制而跳过的场景。

生命周期脚本只清理自己创建的沙箱和快照。若进程被强制终止，仍应检查是否留有 `perf-` 前缀的快照或测试沙箱。JSON 会在每批结束后原子更新，测试中断时通常仍可定位最后完成的阶段。

结果可与 `jfs-data.html` 中相同生命周期指标做趋势对比，但不是严格复现：历史冷缓存数据可能额外清理目标节点的 JFS/Page Cache，代码版本、缓存状态、对象存储和后台负载也会影响结果。

## 脚本自测

以下两条命令均可离线执行。`make cubebench-test` 运行 CubeBench Shell 检查和 SDK 并发删除单元测试。`unittest discover` 运行 SDK 并发删除、JuiceFS 和 Cubestor 的 Python 单元测试。

```bash
make cubebench-test
python3 -m unittest discover -s tests/perf -p 'test_*_bench.py'
```
