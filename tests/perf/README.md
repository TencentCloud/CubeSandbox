# 性能测试

`tests/perf` 包含三组测试：

- `cubebench.sh`：通用性能测试，覆盖冷启动、部署密度、快照、回滚、克隆、暂停/恢复以及第 5 章逐操作生命周期耗时，生成 Markdown 报告（5.x 同时在报告旁输出原始样本 JSON）。
- `cubebench_jfs_local.py` / `cubebench_jfs_cross_node.py` / `cubebench_jfs_report.py`：在控制节点本机执行 JuiceFS 本地与跨节点生命周期测试，并将 JSON 渲染为 Markdown 表格。
- `cubebench_cubestor_local.py` / `cubebench_cubestor_cross_node.py` / `cubebench_cubestor_report.py`：在控制节点本机执行 Cubestor 本地与跨节点生命周期测试，并将 JSON 渲染为 Markdown 表格。

请在仓库根目录执行本文命令。性能测试应在专用测试集群运行，不要与生产负载混用。

## 通用性能测试 `cubebench.sh`

### 前置条件

运行 3.x 测试前先构建测试镜像：

```bash
make -C examples/cube-bench
```

4.x 和 5.x 测试需要 `python3-venv`（4.x 按示例 `requirements.txt` 安装 Python SDK，选中 5.x 时直接安装本仓库的 `sdk/python`）。运行机还需要能访问 CubeAPI、CubeProxy 和 CubeMaster，并安装 `cubemastercli` 和 `cubeopscli`。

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
```

多节点集群示例：

```bash
CUBE_MASTER_IP=21.130.247.183 \
CUBE_API_URL=http://21.130.247.183:3000 \
CUBE_PROXY_NODE_IP=21.130.247.183 \
  bash tests/perf/cubebench.sh run 3.2 4
```

3.3 会读取运行机的内存数据，因此只适用于运行机本身就是 Cubelet 的单节点部署；多节点环境会跳过该项。完整环境变量和故障排查说明可执行 `help` 或查看 `cubebench.sh` 文件头部。

### 第 5 章：逐操作生命周期耗时

5.1–5.11 由 `cubebench_lifecycle.py` 采集，每个样本只计一次操作，并在校验通过后才计入统计（运行/恢复类操作校验客户机命令及操作前数据，5.1 校验无镜像下载且状态为 READY，5.6 校验 CubeMaster 已移除且节点无残留，5.11 校验进入 paused 状态）；失败样本按原因列在 Excluded 列。Markdown 报告使用脱敏标签（`node A`、`node B`、`direct guest port`）且不输出节点地址、主机自定义路径或原始异常文本；具体节点 ID/IP、直连地址与失败详情保留在报告旁权限为 `0600` 的 `<report-stem>.<section>.json`（例如 `cubebench_<timestamp>.5.4.json`）供排障。选中第 5 章时，虚拟环境直接安装本仓库的 `sdk/python`。

```bash
# 全部第 5 章
bash tests/perf/cubebench.sh run -y 5

# 跨机行需要第二个节点和 jfs/cubestor 模板；节点本地数据经 ssh 读取
CUBE_BENCH_NODE_A=10.0.0.12 CUBE_BENCH_NODE_B=10.0.0.13 \
CUBE_BENCH_SHARED_TEMPLATE=<cubestor-template-id> \
CUBE_BENCH_NODE_EXEC='ssh -o BatchMode=yes root@{host}' \
CUBE_BENCH_PAUSE_TIMING_DIR=/data/log/Cubelet/pause-timing \
  bash tests/perf/cubebench.sh run -y 5.3 5.4 5.5 5.11
```

以下指标需要读取 Cubelet 节点本地文件：模板探针等待（`Cubelet-stat` 日志）、Pause 写出字节与增量比例（`VMM_LOG`）、Cubelet Pause 分阶段耗时及 5.11 并行导出判定（Cubelet 需以 `CUBE_PAUSE_TIMING_DIR` 启动，并把同一路径设给 `CUBE_BENCH_PAUSE_TIMING_DIR`）以及销毁后的可写盘残留检查。运行机就是该节点时直接读取，否则通过 `CUBE_BENCH_NODE_EXEC`；两者都不满足时表格会省略对应指标行并在表下注明“未测量/未检查”。5.9 的直连路径需要运行机能访问沙箱端口，通常在 Cubelet 节点上执行。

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

`cubebench.sh` 生成 Markdown 报告（5.x 的 Markdown 报告已脱敏，同时在报告旁生成权限为 `0600` 的 `<report-stem>.<section>.json` 保存节点/端点元数据、原始样本与失败详情）。JuiceFS 与 Cubestor 生命周期脚本均生成 JSON，其中：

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
bash tests/perf/cubebench_test.sh
python3 -m unittest discover -s tests/perf -p 'test_*.py'
```
