# 性能测试

`tests/perf` 包含三组测试：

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

4.x 测试需要 `python3-venv`，脚本会在临时虚拟环境中安装本仓库的 Python SDK。运行机还需要能访问 CubeAPI、CubeProxy 和 CubeMaster，并安装 `cubemastercli`。4.7 还需在控制节点运行，以通过本机 Docker MySQL 容器（默认 `CUBE_MYSQL_CONTAINER=cube-sandbox-mysql`）观察每个保存记录的 `remote_status`；未设置 `CUBE_BENCH_STATEFUL_NODE_IP` 时运行第 4 章会自动跳过 4.7，结果明细会写入与报告同目录的 `*-stateful-save.json`。若需采集 `Local capture` 真实本地捕获耗时，请在被测计算节点的 Cubelet 环境中显式设置 `CUBE_LOCAL_CAPTURE_TIMING_DIR`（例如 `/run/cube-local-capture-timings`），并按需通过 `CUBE_BENCH_LOCAL_CAPTURE_TIMING_DIR` 指定读取目录；未启用、远端节点不可本地访问或旧版 Cubelet 无记录时会自动留空，不会以 API 耗时替代。

测试会创建大量沙箱。应按 `cubebench.sh` 文件开头的说明提高各 Cubelet 节点的 `host.quota`，否则结果可能受调度配额限制。

> **警告：** `run` 会在每项测试前删除集群所有节点上的全部现有沙箱，但不会删除模板。脚本默认要求交互确认；仅应在确认可清空的测试集群使用 `-y` 或 `CUBE_BENCH_YES=1`。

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

# 4.7：将全部有状态沙箱固定在同一计算节点，测试 Snapshot/Pause 各五档并发
# 多节点环境下若需统计上传字节数，请同时指定被测计算节点的 Cubestor /metrics 地址
CUBE_BENCH_STATEFUL_NODE_IP=<compute-node-ip> \
  CUBE_BENCH_CUBESTOR_METRICS_URL=http://<compute-node-ip>:19092/metrics \
  bash tests/perf/cubebench.sh run 4.7
```

多节点集群示例：

```bash
CUBE_MASTER_IP=21.130.247.183 \
CUBE_API_URL=http://21.130.247.183:3000 \
CUBE_PROXY_NODE_IP=21.130.247.183 \
  bash tests/perf/cubebench.sh run 3.2 4
```

3.3 会读取运行机的内存数据，因此只适用于运行机本身就是 Cubelet 的单节点部署；多节点环境会跳过该项。

4.8 和 4.9 测量跨节点恢复后的首次数据访问。两项测试会通过 `cubeopscli` 临时隔离目标节点之外的调度节点，只能在允许改变调度状态的专用集群运行；缺少必需环境变量或未设置 `CUBE_BENCH_ALLOW_NODE_ISOLATION=1` 时，运行第 4 章会自动跳过这两项。运行前应启用目标节点 Cubestor 指标、配置到 `CUBE_BENCH_TARGET_SSH` 的免密 SSH，确保沙箱镜像内含 C 编译器（`cc`），并提供存储后端探测 URL：

```bash
CUBE_NODES='source=10.0.0.11,target=10.0.0.12' \
CUBE_BENCH_SOURCE_NODE=source \
CUBE_BENCH_TARGET_NODE=target \
CUBE_BENCH_ALLOW_NODE_ISOLATION=1 \
CUBE_BENCH_TARGET_METRICS_URL=http://10.0.0.12:19092/metrics \
CUBE_BENCH_STORAGE_URL=https://storage.example.test/probe-object \
CUBE_BENCH_TARGET_SSH=root@10.0.0.12 \
  bash tests/perf/cubebench.sh run 4.8 4.9
```

4.8 分别对磁盘和内存执行并发度 1、2、4、8、16 的批量恢复（单沙箱 512 MiB 数据集、顺序读取 128 MiB）。4.9 固定单并发，分别访问磁盘 512 MiB 数据集（256 KiB `O_DIRECT`）和内存 1 GiB 数据集（4 KiB 页）的 5%、10%、20%、40%、80% 确定性随机子集；每档创建新检查点，以避免复用目标节点缓存。两项均使用单调时钟从首个恢复请求计时到最后一个校验完成，并记录包围该窗口的两次指标抓取之间 `cubestor_backend_read_bytes_total` 的增量；每档明细 JSON 写入与报告同目录的 `*-cross-resume-multi-*.json` / `*-cross-resume-range-*.json`，并单独记录两次抓取的前后开销。存储带宽和 RTT 由非交互 SSH 在目标节点上探测，不计入恢复窗口；带签名查询参数或凭据的 URL 不会写入结果文件。若需在单节点上采集同流程本地基线对照，可显式设置 `CUBE_BENCH_ALLOW_SAME_NODE=1`（要求 `CUBE_BENCH_SOURCE_NODE` 与 `CUBE_BENCH_TARGET_NODE` 解析到同一节点，脚本会透传 `--allow-same-node` 并在报告中标注同节点基线，明细写入 `*-same-resume-multi-*.json` / `*-same-resume-range-*.json` 且带有 `placement: "same-node"`）。

完整环境变量和故障排查说明可执行 `help` 或查看 `cubebench.sh` 文件头部。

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

离线单元测试不会连接真实集群：

```bash
python3 -m unittest discover -s tests/perf -p 'test_*_bench.py'
```
