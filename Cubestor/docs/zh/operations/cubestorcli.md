# cubestorcli

卷的生命周期与设备挂载 — 不经过守护进程。

使用 `cubestorcli --help` 查看全部命令，使用 `cubestorcli <命令> --help` 查看具体参数。全局选项可以放在命令前或命令后。

```
Global: --debug  --quiet  --config FILE  --error-format text|json
```

`--config`（别名 `-c`）决定默认目录，也决定卷命令使用 `overlay` 还是 `local`、`attach` 使用 NBD、NVMe 还是 ublk。`--frontend nbd|nvme|ublk` 是全局覆盖项，用于覆盖配置中的前端；帮助总览不会单独列出它。不指定配置和 `--frontend` 时，`attach` 默认使用 NVMe。`detach` 会根据设备路径判断使用 NBD、NVMe 还是 ublk；环境变量 `CUBESTOR_FRONTEND` 也接受 `nbd`、`nvme` 或 `ublk`。`--error-format text|json`（或环境变量 `CUBESTORCLI_ERROR_FORMAT=text|json`，命令行选项优先）可将标准错误输出切换为面向控制面的单行 JSON，详见[退出码与错误格式](#退出码与错误格式)。

`--debug` 在命令结束时把耗时打到标准错误。`--quiet` 隐藏 create、import、clone、prepare、sync、delete、mark-shared、export、flush、detach 的成功提示，reclaim 只保留最后的 summary。`resize` 成功时本来就没有提示。错误仍走标准错误。`info`、`list`、`devices`、`stats`、`check`、`diff` 和 `attach` 的结果照常输出。

`overlay <命令>` 和 `local <命令>` 前缀可用于强制选择后端，并会和配置中的 `type` 互相检查。例如：

```bash
cubestorcli --config cubestord.conf overlay create --size 10G --name base
cubestorcli --config cubestord.conf local list volume
```

`reclaim` 只有 overlay 支持。`cubestorcli help`、`cubestorcli <命令> --help` 和 `cubestorcli list volume --help` 可分别查看总览、命令和列表子命令的帮助。

卷命令在没有配置、也没有前缀时按 overlay 解析，因此仍然要自己给出目录。

## 退出码与错误格式

成功返回 `0`。命令执行失败时向标准错误输出诊断信息，并直接返回正的 Linux `errno`（范围 `1..=125`，超出该范围回退到 `EIO` 即 `5`），避开 Shell 保留退出码（`126`、`127` 及 `128 + 信号编号`）。例如：`ENOENT` 为 `2`，`EBUSY` 为 `16`，`EEXIST` 为 `17`，`EINVAL` 为 `22`。

`diff` 与系统 `diff` 保持一致：`0` 表示逻辑内容相同，`1` 表示内容不同，`>1` 表示执行错误（返回对应 Linux `errno`，其中 `EPERM` 映射为 `EACCES`）。`check` 保持原有业务退出码：`0` 表示干净或已修复，`1` 表示存在未修复问题，`2` 表示存在不可修复损坏。由于 `check` 的命令错误仍直接返回原始 Linux `errno`，`EPERM`（`1`）和 `ENOENT`（`2`）会与上述业务退出码重叠；需要严格区分命令失败与检查结果的调用方应同时检查标准输出（检查报告）和标准错误（命令错误诊断），而不能只依赖退出码。

### 结构化 JSON 错误输出（`--error-format`）

同一个 Linux `errno` 可能对应多种不同的业务原因（例如 `ENOENT` 可能是 `--config` 配置文件缺失、目标卷不存在、`import`/`clone` 源文件或源卷不存在、`cubestord` 套接字不可达，或 `detach` 时没有已挂载设备）。面向控制面调用方，`cubestorcli` 提供全局选项 `--error-format=text|json`（也支持环境变量 `CUBESTORCLI_ERROR_FORMAT=text|json`，命令行选项优先级更高）：

- `text`（默认）：继续向标准错误输出 `cubestorcli: <message>`，保持完全向后兼容。
- `json`：命令失败时向标准错误输出单行 JSON 对象，标准输出和进程退出码保持不变（失败时会跳过 `--debug` 耗时统计输出，确保标准错误是纯净的单行 JSON）。诸如 `diff` 退出码 `1`（内容不同）和 `check` 退出码 `1`/`2`（检查报告发现问题）属于正常业务结果而非命令错误，不会在标准错误输出 JSON 对象：

```json
{"version":1,"code":"VOLUME_NOT_FOUND","errno":2,"errno_name":"ENOENT","command":"info","message":"info: vol1 not found"}
```

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `version` | integer | 结构版本号（当前为 `1`）。 |
| `code` | string | 稳定的语义错误码，供控制面精确分支判断。 |
| `errno` | integer | 底层正的 Linux `errno`（无底层 errno 时归一化为 `EIO`）。注意当 `errno` 超出 `1..=125`（进程退出码回退为 `EIO` 即 `5`）或 `diff` 模式下 `EPERM`（`1`）映射为 `EACCES`（`13`）时，JSON 中的 `errno` 可能与进程退出码不同。 |
| `errno_name` | string | POSIX 符号名（如 `ENOENT`、`EBUSY`，非常见值输出 `ERRNO_<N>`）。 |
| `command` | string（可选） | 触发错误的子命令名（如 `info`、`delete`、`list volume`）；在识别出命令前即报错时省略。 |
| `message` | string | 人类可读诊断详情（与 `text` 模式内容一致，不含 `cubestorcli: ` 前缀）。 |

#### 语义错误码（`code`）参考表

| `code` | 典型 `errno` | 含义 |
| --- | --- | --- |
| `CONFIG_NOT_FOUND` | `ENOENT` | `--config` 指定的配置文件不存在。 |
| `CONFIG_INVALID` | `EINVAL` / `EISDIR` / `EACCES` | `--config` 无法读取、非合法 UTF-8，或配置语法/参数校验失败。 |
| `INVALID_ARGUMENT` | `EINVAL` | 命令行参数、选项值或用法非法。 |
| `VOLUME_NOT_FOUND` | `ENOENT` | 目标卷或 export 不存在。 |
| `SOURCE_NOT_FOUND` | `ENOENT` | `import` 源文件或 `clone` 源卷不存在。 |
| `VOLUME_ALREADY_EXISTS` | `EEXIST` | 目标卷已存在（`create`、`clone`、`import`、`prepare`）。 |
| `VOLUME_BUSY` | `EBUSY` | 目标卷正被其他进程持锁占用（`is in use`）。 |
| `VOLUME_MAPPED` | `EBUSY` | 目标卷仍映射到块设备，需先执行 `detach`。 |
| `VOLUME_ALREADY_SYNCED` | `EALREADY` | 本地 overlay 卷已完成同步发布且 shared 层已标记为 `FULL`。 |
| `VOLUME_CORRUPT` | `EIO` | 磁盘上的镜像头或块映射损坏，或不是有效的 Cubestor 镜像。 |
| `VOLUME_WRITE_ERROR_SEEN` | `EIO` | 检查发现卷已记录写入或回写失败，因而拒绝操作。本次 I/O 直接失败时仍按实际错误返回，例如 `NO_SPACE` 或 `IO_ERROR`。 |
| `METADATA_MISMATCH` | `EIO` | overlay 的 local 与 shared 元数据、布局或同步状态不一致（例如 local 标记为已同步而 shared 未标记 `FULL`）。 |
| `DEVICE_NOT_ATTACHED` | `ENOENT` | `detach` 未找到指定 export 对应的已挂载设备。 |
| `DAEMON_UNAVAILABLE` | `ENOENT` / `ECONNREFUSED` / `ETIMEDOUT` | 连接 `cubestord` 控制面或前端端点失败。 |
| `RECLAIM_BUSY` | `EBUSY` | 已有另一个 `reclaim` 进程持有回收锁。 |
| `NOT_FOUND` | `ENOENT` | 其他路径或目录不存在（例如 `reclaim` 的 `--shared-dir` 缺失）。 |
| `ALREADY_EXISTS` | `EEXIST` | 其他目标路径已存在（例如 `export` 目标文件已存在）。 |
| `BUSY` | `EBUSY` | 其他资源繁忙错误。 |
| `PERMISSION_DENIED` | `EACCES` / `EPERM` | 权限不足或被服务端策略拒绝。 |
| `READ_ONLY` | `EROFS` | 目标文件系统或卷为只读。 |
| `NO_SPACE` | `ENOSPC` / `EDQUOT` | 磁盘空间不足或超过配额。 |
| `UNSUPPORTED` | `ENOTSUP` | 不支持的镜像版本、不兼容特性位、同步状态或操作。 |
| `TIMEOUT` | `ETIMEDOUT` | 操作超时。 |
| `IO_ERROR` | `EIO`（或其他） | 通用 I/O 或未细分的底层存储错误（包括因空文件/短读导致无法读取完整镜像头的情形）。 |

**兼容性约定**：已定义的特定 `code` 在其对应失败场景下语义冻结，后续版本不会更改。后续版本可在不升级 `version` 的前提下新增可选字段，或将通用兜底码（`IO_ERROR`、`NOT_FOUND`、`ALREADY_EXISTS`、`BUSY`）细化为更具体的 `code`。控制面解析时可忽略未知 JSON 字段，但对**未知的 `code` 或不支持的 `version` 必须按通用失败向上传播**，不得回退到 `errno` 来触发幂等成功、错误吞并或特定重试（例如未来新增携带 `ENOENT` 的 `SHARED_DIRECTORY_NOT_FOUND` 时，绝不能在 `delete` 路径被误判为目标卷已不存在而返回成功）。只有当前命令显式识别的 `code` 才应触发幂等成功、错误忽略或特定重试策略。

**并发 `import`**：共享基线或独立本地卷同名时返回 `VOLUME_ALREADY_EXISTS`（`EEXIST`），仅 overlay 的本地副本冲突时返回 `ALREADY_EXISTS`。已有文件不一定是有效镜像；`import` 不修复或覆盖旧版本留下的文件。

## 1. 卷命令

这些命令直接读写镜像文件，不连接守护进程。

### 按卷设置本地缓存

全局头（Global Header）保存随卷传递的缓存模板，本地头（Local Header）保存当前副本的原始设置。守护进程在[首次打开卷时](configuration.md#本地缓存默认值)只根据本地头和自身默认值逐字段确定缓存设置，不查模板。不支持就地修改或热更新。

两个后端的 `create`、`import`、`clone` 以及 `overlay prepare` 都支持以下两个独立参数：

- `--local-cache-policy inherit|writeback|writebehind|writearound` 选择本地数据写入时的宿主机页缓存策略。`inherit` 表示沿用守护进程的策略。
- `--local-cache-writebehind-threshold 0|SIZE` 设置每个 8 MiB 区域的回写提示阈值（`4K`–`8M`，须为 `4K` 的倍数）。同一批次内，写入涉及的每个 4 KiB 单元只计一次，部分写入也算一个完整单元。`0` 表示沿用守护进程的阈值。单独设置阈值不会启用 `writebehind`。

`create`、`import`、`clone` 和 `overlay prepare` 设置 `writearound` 时，要求块大小至少为 4096 字节且为 4 KiB 的倍数。守护进程可写打开卷时会再次校验块大小，继承 `writearound` 的卷也要校验。

省略参数与显式指定 `inherit` 或 `0` 的区别取决于命令：

- `create`、`import` 按参数写入模板，再用模板初始化本地副本。省略的字段写 0，即使用了 `--config` 也一样。`import` 不复制源卷的缓存设置，即使源卷是 `FULL` 镜像。
- `clone` 以父卷模板为基础，只替换显式指定的字段。若同时创建本地副本，则用子卷模板初始化它。
- `overlay prepare` 新建本地层时从模板取值，只在**本地头**中覆盖显式指定的字段。显式传入 `inherit` 或 `0` 会把对应字段写为 0，跳过模板。

以下示例使用 overlay 配置，先发布父卷，再克隆子卷，只把子卷的阈值重置为继承：

```bash
cfg=/etc/cubestor/cubestord.conf
cubestorcli -c "$cfg" create --name cache-base --size 1G \
  --local-cache-policy writebehind --local-cache-writebehind-threshold 1M
cubestorcli -c "$cfg" sync --name cache-base
cubestorcli -c "$cfg" clone cache-base cache-child --local-cache-writebehind-threshold 0
cubestorcli -c "$cfg" info --name cache-child
```

子卷模板和本地副本都保存 `writebehind` 和 `0`。按守护进程默认配置，区域内写入涉及 1024 个不同的 4 KiB 单元（`4M`），或从首次写入算起经过 `local-cache-writebehind-max-age-ms`（默认 `1000` ms）即可请求回写，以先到者为准。

### create

`cubestorcli create --size SIZE --name NAME`

按配置创建卷。overlay 同时写 shared 和 local。local 后端只在 `--dir` 写一份。

| 参数 | 默认 | 作用 |
| --- | --- | --- |
| `--size` | 必填 | 支持 K/M/G/T，1024 进位。必须是块大小的整数倍 |
| `--name` | 必填 | 不能是 `.`、`..` 或带 `/` |
| `--dir` / `--shared-dir` | 配置里的 shared 或 local 后端目录 | 共享目录（overlay），或 local 后端目录（`local` 仅用 `--dir`） |
| `--local-dir` | 配置里的 local | 仅 overlay |
| `--priority` | 0 | 写进镜像，回收时越大越晚淘汰 |
| `--type` | 不写 | `temporary` `snapshot` `checkpoint` `template` `image`，对应 priority 0 / 10 / 20 / 30 / 40。不能和 `--priority` 一起用 |
| `--block-size` | 4096 | 2 的幂，至少 512，至多 1 MiB |
| `--journal-size` | 0 | 仅 overlay。预留 journal 空间并置上 journal flag；journal 本身未实现 |
| `--verify` | false | 预留每段 CRC32C 校验表并置上 `DATA_VERIFY` |
| `--local-cache-policy` | `inherit` | [本地写入策略](#按卷设置本地缓存) |
| `--local-cache-writebehind-threshold` | `0` | 每个区域的回写阈值 |

`local create` 拒绝同名文件。`overlay create` 拒绝已有的同名共享基线。**如果共享基线不存在，但本机有同名普通文件，创建共享基线后会删除并重建该本地文件**，前提是它未映射到设备且能取得排他锁。旧文件的数据和缓存设置都不会保留；新文件采用本次命令指定的设置，省略的字段继承守护进程默认值。

### import

`cubestorcli import --file FILE --name NAME [--node-id ID]`

把裸文件或完整的 Cubestor 卷导入成新的 v1 卷。源若是 Cubestor 卷，按魔数识别，且必须带 FULL。其余参数与 create 相同。虚拟大小必须对齐块大小；裸文件默认块大小 4096，Cubestor 源默认沿用源卷块大小。

在 `overlay` 后端，未传 `--local-dir` 且配置中也没有本地目录时，`import` 只写共享基线，包括全局头中的缓存模板。首次 `prepare` 或 `attach` 时再用模板初始化本地副本。指定或配置了本地目录时，同时创建两层。

`import` 先写完并同步 `.import.<uuid>.<node-id>` 临时文件，再通过不覆盖目标的原子重命名逐层发布。`.import.` 为保留前缀。`--node-id` 仅用于标识临时文件，默认 `unknown`，允许 1–214 个 ASCII 字母、数字、点、下划线或连字符，不能是 `.` 或 `..`。导入不依赖卷锁；多个节点可以同时上传，但同名卷只能有一个发布成功。异常退出可能留下隐藏的临时文件；重试使用新名称，不删除其他导入留下的文件。

共享卷先发布。若后续目录同步或本地发布失败，命令报错但不删除已发布的共享基线。RPC 失败时也可能无法确定改名是否已生效。重试前请检查共享卷，缺少本地副本时可用 `prepare` 补建。不支持[原子重命名](../design/storage-plugin.md#原子导入)的后端返回 `UNSUPPORTED`，不会退回非原子实现。

```bash
cubestorcli import --file disk.raw --dir /mnt/shared --name disk \
  --local-cache-policy writebehind --local-cache-writebehind-threshold 2M
cubestorcli prepare --name disk --shared-dir /mnt/shared --local-dir /var/lib/cubestor/local
```

例如，即使守护进程配置为 `writebehind`，也可以让导入的单文件卷固定使用 `writeback`：

```bash
cubestorcli local import --dir /var/lib/cubestor/volumes --file disk.raw \
  --name disk --local-cache-policy writeback
```

### clone

`cubestorcli clone SRC DST`

有本地源卷时，整文件复制后更新本地目标文件的 `priority` 和本地头里的身份（`name`、`uuid`、`base_*`、`--follow`）。overlay 同时复制 local 和 shared；shared 目标文件立即写入子卷缓存模板，`priority` 留待后续 `sync` 更新。

所有 `clone`（包括只复制共享基线的情况）都继承父卷的**全局头模板**，不继承父卷的本地覆盖值或运行时生效值，也不受 `--follow` 影响。传入 `--local-cache-policy inherit --local-cache-writebehind-threshold 0` 可将子卷模板的两项都重置为 0。

如果本机还没有源卷的本地层（卷只存在于 shared），`clone` 只复制共享基线，不创建本地目标文件；此时 `--follow` 不生效，目标基线沿用源基线的 `priority`，本地层在后续 `prepare` / `attach` 时再生成。

例如，另一台主机能访问上例已发布的 `cache-base`，但没有本地副本。将子卷模板的阈值设为 `2M`，仅在这台主机上改用守护进程的阈值：

```bash
cfg=/etc/cubestor/cubestord.conf
cubestorcli -c "$cfg" clone cache-base remote-child --local-cache-writebehind-threshold 2M
cubestorcli -c "$cfg" prepare --name remote-child --local-cache-writebehind-threshold 0
cubestorcli -c "$cfg" info --name remote-child
```

两处策略都是 `writebehind`，全局阈值为 `2097152` 字节，本地阈值为 `0`。再克隆 `remote-child` 或回收后重建其本地层时，省略阈值就会采用模板中的 `2M`。

| 参数 | 作用 |
| --- | --- |
| `SRC DST`（overlay 也支持 `--src` / `--dst`） | 源和目标名字 |
| `--follow true\|false` | 未改写的页是否读不可变父卷（默认 `false`） |
| `--readonly` | 将克隆出的本地镜像设为只读，不会将其标记为可回收 |
| `--priority` / `--type` | 与 create 相同，默认 priority 0 |
| `--local-cache-policy` / `--local-cache-writebehind-threshold` | 分别覆盖[子卷模板](#按卷设置本地缓存)的对应字段，并按新值初始化本地副本（如有） |
| `--dir` `--local-dir` `--shared-dir` | 覆盖配置目录 |

源和目标不能同名。目标已存在则失败。local 和 shared 不能是同一目录。

子卷可能包含从父卷复制的未发布写入，因此 `clone` 不接受 `--reclaimable`。在 overlay 后端，对子卷执行 `sync` 成功后会自动设置 `RECLAIMABLE` 和 `READONLY`。

### resize

`cubestorcli resize --name NAME --size SIZE`

只把卷变大。新大小必须是块大小的整数倍。缩小、大小不变、未对齐，以及卷正被打开，都会失败。

overlay 采用两阶段 prepare-then-commit 同时扩大 local 和 shared，正常情况下要求两边当前的块大小、分段布局和虚拟大小一致。若上一次 overlay `resize` 在提交 shared header 后中断（`shared > local`），使用不小于已提交 shared 大小的 `--size` 重跑 `resize` 会继续完成扩容（小于已提交大小的缩容以及 `local > shared` 仍会拒绝）。local 后端用 `cubestorcli local resize --dir DIR --name NAME --size SIZE`，只扩大这一个文件。

已有 chunk 的块容量和数据位置不变。新的虚拟范围超过当前容量时，追加稀疏的新 chunk。header 只更新 `virtual_size` 和 `chunk_count`。布局见 [卷格式](../design/volume-format.md)。

| 参数 | 作用 |
| --- | --- |
| `--name` | 卷名 |
| `--size` | 新的虚拟大小，支持 K/M/G/T |
| `--dir` / `--shared-dir` | overlay 的 shared 目录，或配置里的 shared store |
| `--local-dir` | overlay 的 local 目录 |

### sync

`cubestorcli sync --name NAME [--iops N] [--bandwidth RATE]`

overlay 把 local 的改动发布到 shared。`sync` 不会把本地缓存覆盖值写入模板。`--name` 可以重复。local 后端接受限速参数但不复制。两个后端都拒绝 `sync` 或克隆带有 [`write_error_seen`](#info) 的本地卷；释放磁盘空间后重试也不会自动清除标记。

`--iops` 和 `--bandwidth` 覆盖 `[cli] sync-iops` 和 `sync-bandwidth`。0 不限制。一次合并后的范围算 1 个 I/O。

已经发布过的 local 不能再次 sync，需要先 clone。

**一致性约束**：
- **调用方需保证无活跃写者**：执行 `sync` 前必须先停止卷上的所有写入并刷盘（例如先冻结/切只读或先从克隆出的不可变快照卷发布）。允许在仅有只读会话打开的情况下执行在线 `sync`（live sync）；发布完成后 `cubestord` 会通过共享映射的本地头立即观测到 `SYNCED` 并以 `EROFS` 拒绝后续设备写入，但不支持边写边 `sync`。
- **共享基线不可变且卷名不复用**：已发布为 `FULL` 的共享基线对集群内所有节点视为不可变对象；不得通过删除重建或外部覆写复用同名共享卷，否则其他节点缓存的元数据与已打开句柄会因卷头身份校验（UUID/大小）失败而拒绝访问。

### delete

`cubestorcli delete --name NAME`

overlay 删除 local 和 shared。`--name` 可以重复。正在被打开或映射的卷应先 detach。

### reclaim

`cubestorcli reclaim [--level 0|1|2]`

> **警告：不指定 `--level` 时默认执行级别 2，会实际删除文件。** 级别 1 和 2 都可能将缺少同名共享基线的本地卷当作孤儿卷立即删除，包括 `UNSYNCED` 卷，导致未同步写入永久丢失。CLI 不使用守护进程的启动挂载指纹，也不等待默认 600 秒的观察期。

日常回收建议交给守护进程。手动清理前，先确认 `shared-dir` 指向预期存储且能正常访问。仅确认目录存在不够：JuiceFS 卸载后，底层空目录仍可能可访问。再用相同配置执行 `cubestorcli reclaim --level 0`，只列出候选，不删除文件。若无法确认挂载目标，或发现本应存在的共享卷被列为 `orphan`，请停止操作。

仅适用于 overlay。级别 2 使用 `--reclaim-low` / `--reclaim-high`，未配置时按文件系统大小计算。回收会跳过仍带旧版 `FALLBACK` 标记的卷，详见[本地空间回收](../design/reclaim.md)。

回收会删除本地覆盖值。若共享基线仍在，下次 `prepare` 或 `attach` 自动重建本地层时默认采用共享基线上的原模板。如需恢复本机特有的设置，在 `attach` 前显式传给 `prepare`。

### mark-shared

`cubestorcli mark-shared {--name NAME | --file FILE}`

给已经映射的数据块置上“来自共享”。之后的读仍读本地文件，但下一次发布会跳过这些块。`--name` 可以重复。

### set-local-flags / clear-local-flags

`cubestorcli set-local-flags {--name NAME | --file FILE} [--readonly] [--reclaimable]`
`cubestorcli clear-local-flags {--name NAME | --file FILE} [--readonly] [--reclaimable]`

在离线本地镜像头上设置或清除用户策略类 local flags（`--readonly`、`--reclaimable`），至少需显式指定一个标记位；系统内部位（`follow`、`delta`、`fallback`）不可手动修改。可写卷不允许携带 `RECLAIMABLE`：设置 `--reclaimable` 要求目标卷同时具备 `READONLY`（仅 overlay 支持），清除 `--readonly` 时若卷上仍有 `RECLAIMABLE` 需一并传 `--reclaimable`。`--name` 可配合 `--local-dir`（或 `--dir`）重复指定。

设置 `--reclaimable` 时，必须通过 `--local-dir DIR --name NAME`、overlay 配置或 `overlay` 命令前缀明确指定后端。单独使用 `--file` 或 `--dir` 无法确认后端。例如：`cubestorcli overlay set-local-flags --file /path/to/local/vol --readonly --reclaimable`。

清除两个标记**不会撤销发布**。对于 `SYNCED` 的 overlay 卷，设备写入仍返回 `EROFS`；满足其他安全条件时，级别 2 回收仍可选中该卷（`reason=synced`）。离线 `resize` 单独检查 `READONLY`，清除此标记后即解除这项扩容限制。

### prepare

`cubestorcli prepare --name NAME [--readonly] [--reclaimable] [--local-block-remap[=BOOL]] [--local-cache-policy POLICY] [--local-cache-writebehind-threshold 0|SIZE]`

`overlay prepare` 新建本地层时，逐项从共享基线模板复制省略的[缓存设置](#按卷设置本地缓存)。显式参数只影响本地头：即使模板值非零，传入 `inherit` 或 `0` 也会让对应字段采用守护进程默认值。`prepare` 会在新建本地层时写入指定的策略标记，`--reclaimable` 须配合 `--readonly`。

已有有效本地层时，`prepare` 要求显式指定的标记已置位，且显式传入的缓存值与**本地头中保存的值**一致。省略的选项不参与校验。例如，两个标记都已置位时，仅传 `--readonly` 可以成功；若只有 `READONLY`，传 `--readonly --reclaimable` 会报冲突。对非零缓存字段显式传入 `inherit` 或 `0` 也会报冲突。无论成功与否，都不会修改已有本地头。请用 `set-local-flags` / `clear-local-flags` 离线修改标记。

在 `local` 后端，`prepare` 不创建或修改卷。为兼容已有脚本，它接受并忽略 `--local-block-remap[=BOOL]`，但拒绝缓存参数、`--readonly` 和 `--reclaimable`。

已发布的镜像必须能完整读出本地头。读到完整的全零页表示没有本地头，可以重新创建本地层；读取失败或本地头被截断时，`prepare`（包括 `attach` 触发的准备步骤）报错并保留原文件。

overlay 按共享基线的头部生成本地层，不复制数据块。`--name` 可以重复。新建稀疏本地层时，`--local-block-remap` 可覆盖 `--config` 中的 `local-block-remap`（已存在的有效本地层保持原特性位不变）。**兼容性提示**：开启 `--local-block-remap=true` 仅在本地头置 `local_incompat_features = 0x1`（共享基线格式不变），旧版本 `cubestord` / `cubestorcli` 会安全拒绝打开、`sync` 或 `check --fix` 该本地文件。

在 `overlay` 后端，`prepare` 先写入并同步临时文件 `.prepare.<uuid>`，再通过不覆盖目标的原子重命名发布本地层。`.prepare.` 为保留前缀。初始化失败或其他进程抢先发布时，`prepare` 会尝试删除自己的临时文件。进程崩溃、收到 SIGKILL 或因内存不足被系统终止时，可能留下临时文件。重试会使用新名称，不会自动清理残留文件。手动删除前，请确认没有正在运行的操作使用该文件。

### info

`cubestorcli info --name NAME [--dir DIR] [--size]`

**检查单卷写入错误**：运行 `cubestorcli info --name NAME`，查看 `local_flags` 中是否有 `write_error_seen`，例如 `local_flags delta write_error_seen`。旧版 CLI 将同一位显示为 `write_error`。overlay 看 `layer local`，不要看 `layer shared`；纯 local 直接看该卷。也可以用 `cubestorcli info --dir /path/to/local --name NAME` 只检查本地副本。`--size` 不输出标记。

`info` 读取文件中的标记，不查询守护进程的内存状态。若日志出现 `setting WRITE_ERROR_SEEN`，请同时检查是否有 `cannot persist WRITE_ERROR_SEEN`。标记写入失败时，守护进程仍会拒绝该卷的受管设备轻量刷新，但 `info` 可能看不到标记。不能仅凭标记缺失判断快照有效。参见[保护范围与故障处置](../design/constraints.md#emergency)。

完整 `info` 显示全局头模板（`global_cache_policy`、`global_cache_writebehind_threshold`）和本地头原值（`local_cache_policy`、`local_cache_writebehind_threshold`）。策略按名称显示，阈值按十进制字节数显示（如 `1M` 显示为 `1048576`）。`info` 不会将 `inherit` 或 `0` 换算为守护进程默认值。

完整 `info` 会扫描每个 chunk 的 map，不宜高频轮询大卷。只查容量时用 `--size`，它只打印一行 virtual size；overlay 优先读 local 头部，local 不存在时再回退读 shared。

### diff

`cubestorcli diff LEFT RIGHT` 或 `cubestorcli diff --name NAME`

比较逻辑内容。退出码 `0` 表示相同，`1` 表示不同，`>1` 表示命令执行失败（返回正的 Linux `errno`，其中 `EPERM` 映射为 `EACCES`）。位置参数可以是两个镜像路径或两个卷名；`--name` 比较 overlay 中同名的 local 和 shared，`--layer` 是它的兼容别名。

| 参数 | 作用 |
| --- | --- |
| `LEFT RIGHT` | 要比较的两个路径或卷名 |
| `--name NAME` / `--layer NAME` | 比较同名 overlay 的 local 与 shared |
| `--local-dir DIR` | 覆盖 overlay local 目录 |
| `--shared-dir DIR` | 覆盖 overlay shared 目录 |

### check

`cubestorcli check [--fix] {--name NAME | --file FILE}`

检查元数据。退出码 `0` 表示干净或已经修完，`1` 表示有报告，`2` 表示无法修复（检查报告输出到标准输出）。命令失败时向标准错误输出诊断信息、标准输出为空，并返回正的 Linux `errno`，其中 `EPERM`（`1`）和 `ENOENT`（`2`）与检查结果码重叠，需结合标准输出与标准错误区分。`--fix` 拒绝仍被映射或锁住的卷。通常按字段修补；若因分配页计数损坏等原因需要重建本地头，且头部布局可信，则保留原始缓存策略和阈值。无法完整读取本地头时拒绝重建。

`check --file FILE` 和 `check --dir DIR --name NAME` 无法仅凭镜像头区分 overlay 本地层与 local 后端镜像。除非使用 `local check` 或明确配置 local 后端，否则保留 `READONLY | RECLAIMABLE` 组合。任何后端上，缺少 `READONLY` 的 `RECLAIMABLE` 都是非法标记，`--fix` 会清除 `RECLAIMABLE`。

### list volume

`cubestorcli list volume`

扫描目录并输出 `name size N`，不连接守护进程。overlay 会合并 local 和 shared，同名时优先使用 local 的大小；local 后端扫描单个 `--dir`。

| 参数 | 作用 |
| --- | --- |
| `--dir DIR` | 扫描单个目录 |
| `--local-dir DIR` | 覆盖 overlay local 目录 |
| `--shared-dir DIR` | 覆盖 overlay shared 目录 |

`list` 后面必须有子命令。`list exports` 现在不存在。

## 2. 设备命令

前端来自 `--config` 或 `--frontend`。

### attach

`cubestorcli attach --name NAME`

NBD：

| 参数 | 默认 | 作用 |
| --- | --- | --- |
| `--listen` | 配置里的 NBD 地址 | 守护进程 TCP |
| `--control` | 配置里的 `control-socket` 或 `<control-dir>/<ip>-<port>.ctl`（root 为 `/run/cubestor/control`，非 root 回退 `$XDG_RUNTIME_DIR`/`$TMPDIR`） | 守护进程 Unix 控制套接字（供 `--reclaimable` 使用） |
| `--device` | 内核自选空闲 `/dev/nbdN` | 指定设备 |
| `--timeout` | 内核默认 | 内核超时秒数 |
| `--blocksize` | 卷的块大小 | 内核逻辑块大小 |
| `--readonly` | 可写 | 通过 `NBD_FLAG_READ_ONLY` 将本次 NBD 挂载设为只读。不指定该选项也不会覆盖服务端的只读策略。 |
| `--reclaimable` | false | 在守护进程持有文件锁后，通过控制套接字将已挂载的 overlay 卷标记为 `READONLY \| RECLAIMABLE`（须配合 `--readonly`） |
| `--io-queues` | 配置里的 `io-queues`（默认 4） | 每块设备 NBD 连接数（`1..=128`，运行时上限为 `min(在线 CPU 数, threads)`）。`--nr-io-queues` 相同 |

旧版客户端可能在复用的 `/dev/nbdN` 上留下独立的块设备只读标记。升级 CLI 不会清除该标记。如果读写挂载后仍无法写入，请用 `blockdev --getro /dev/nbdN` 检查设备状态，确认只读策略后再处理。

NVMe：

| 参数 | 默认 | 作用 |
| --- | --- | --- |
| `--listen` | 配置里的 NVMe 地址 | discovery / I/O 的 TCP |
| `--control` | 配置里的 `control-socket` 或 `<control-dir>/<ip>-<port>.ctl`（root 为 `/run/cubestor/control`，非 root 回退 `$XDG_RUNTIME_DIR`/`$TMPDIR`） | 守护进程 Unix 控制套接字（供 `--reclaimable` 使用） |
| `--readonly` | 可写 | 连接后把块设备设为只读 |
| `--reclaimable` | false | 在守护进程持有文件锁后，通过控制套接字将已挂载的 overlay 卷标记为 `READONLY \| RECLAIMABLE`（须配合 `--readonly`） |
| `--reconnect-delay` | 内核默认 | 写入 `reconnect_delay`（秒） |
| `--ctrl-loss-tmo` | 内核默认 | 写入 `ctrl_loss_tmo`（秒，`-1` 不限） |
| `--keep-alive-tmo` | 120 | 新建连接时传给内核的 `keep_alive_tmo`（秒）。传 `0` 时，内核可能改用自身默认值，而非禁用保活。 |
| `--io-queues` | 配置里的 `io-queues`（默认 4） | 写入 `nr_io_queues`（`1..=128`，运行时上限为 `min(在线 CPU 数, threads)`）。`--nr-io-queues` 相同 |

NVMe 直接通过内核 `/dev/nvme-fabrics` 和 `/sys/class/nvme` 连接与断开（需要加载 `nvme_tcp` / `nvme_fabrics` 内核模块，不依赖外部 `nvme-cli`）。NBD 的 `--device` 不能用在 NVMe 上。

`--keep-alive-tmo` 控制已建立连接的保活超时。`--ctrl-loss-tmo` 控制连接丢失后的重连时限，可以短于保活超时。只设置 `--ctrl-loss-tmo` 时，保活超时仍为 120 秒，不会因此更快发现连接故障。

ublk：

| 参数 | 默认 | 作用 |
| --- | --- | --- |
| `--listen` | 配置里的 ublk 地址（`127.0.0.1:10810`） | 守护进程 ublk 本机回环 TCP 控制地址 |
| `--control` | 配置里的 `control-socket` 或 `<control-dir>/<ip>-<port>.ctl`（root 为 `/run/cubestor/control`，非 root 回退 `$XDG_RUNTIME_DIR`/`$TMPDIR`） | 守护进程 Unix 控制套接字（供 `--reclaimable` 使用） |
| `--device` | 内核自选空闲 `/dev/ublkbN` | 指定 `/dev/ublkbN` 设备 |
| `--readonly` | 可写 | 只读挂载 |
| `--reclaimable` | false | 在守护进程持有文件锁后，通过控制套接字将已挂载的 overlay 卷标记为 `READONLY \| RECLAIMABLE`（须配合 `--readonly`） |
| `--io-queues` | 配置里的 `io-queues`（默认 4） | 硬件队列数（`1..=128`，运行时上限为 `min(在线 CPU 数, threads)`）。`--nr-io-queues` 相同 |
| `--queue-depth` | 配置里的 `queue-depth`（默认 16） | 每个硬件队列深度（`1..=1024`） |

`attach` 不接受缓存参数。overlay 上如果配置了两个目录，`attach` 会先做一次 `prepare`（不提前打 `RECLAIMABLE`）。已有本地层沿用盘上的缓存设置；自动新建的本地层从共享基线模板复制两个字段。给 `attach` 传入 `--readonly --reclaimable` 会把 `READONLY | RECLAIMABLE` 推迟到守护进程持锁打开卷之后再通过控制套接字落盘，避免 `prepare` 到 `attach` 之间与后台 `reclaim` 线程发生竞态。

### detach

`cubestorcli detach {--all | --device PATH | --name NAME}`

三者只能选一个。`--device` 可以重复指定多个设备。设备路径自己决定处理方式：`/dev/nbdN` 走 NBD，`/dev/nvmeXnY` 走 NVMe，`/dev/ublkbN` 走 ublk，一次可以混着写，不依赖 `--frontend`。`--name` 和 `--all` 覆盖全部活动前端；加上 `--listen` 就只限定到那个 NBD 或 ublk 守护进程。`--local-dir` 仅作为查找守护进程绑定信息的提示。配置成 NVMe 且没有 NBD 地址时，`--name` 和 `--all` 不扫描本机全部 NBD 设备。

卸载前先停止写入。`detach` 在断开前用 `sync_file_range` 等待在线可写设备的脏页写回，跳过只读设备的回写。回写失败时仍会尝试断开设备并返回错误。

若可写 NVMe 设备的控制器不处于 `live` 状态（例如正在重连），`detach` 会跳过回写并继续尝试断开，即使删除成功也会返回错误（`ENOTCONN`）。批量卸载时，CLI 会继续处理其他 NVMe 控制器，最后返回首个错误。只有确认原控制器已消失后，才会清理对应的绑定记录。

`detach` 不对设备执行 `fsync`，不保证本地持久化。即使在 Emergency 下，CLI 也不会额外刷盘，但卸载仍可能等待后端[最后一次关卷](../design/data-plane.md#关闭)完成。需要持久化时，请先执行 [`cubestorcli flush --device PATH`](#flush)，确认成功后再卸载。

如果 ublk 守护进程已停机，对 `/dev/ublkbN` 执行 `detach` 会进入离线逃生路径：校验 `/run/cubestor/ublk/` 下的绑定记录与 `sysfs_ino`，拒绝强拆仍由存活进程持有的 `LIVE` 设备，对 `QUIESCED` 设备则通过 `/dev/ublk-control` 强制停止并删除。

`--listen` 默认取配置里的前端监听地址，不能和 NVMe 设备一起用。`--export` 仅 NBD，并且配一个 `--device`。NVMe 通过 sysfs `delete_controller` 断开对应控制器。

### devices

`cubestorcli devices`

没有参数。列出这个守护进程绑定的 `/dev/nbdN`、已经连上的 cubestor NVMe namespace，以及当前 ublk 守护进程（或本机绑定记录）对应的 `/dev/ublkbN`。配置成 NVMe 且没有 NBD 地址时，会跳过无关的 NBD 设备。

### flush

`cubestorcli flush --device PATH [--light]`

对 `/dev` 下的 NBD、ublk 或 NVMe 块设备做 flush。快照前应先停止写入。`--light` 使用 `sync_file_range` 等待设备脏页写回；对识别出的 Cubestor 受管设备，再通过所属守护进程的 Unix 控制套接字发送 `CHECK_WRITE` 检查 `WRITE_ERROR_SEEN`。绑定变化、检查失败或写入出错时命令返回失败。

升级时先更新守护进程，再更新 CLI。两者都支持新业务码时，才能通过 `VOLUME_WRITE_ERROR_SEEN` 区分卷标记和本次 I/O 失败。混用版本时，卷标记可能只返回 `IO_ERROR`；只识别旧成功回复的 CLI 在 Emergency 下还可能返回 `EPROTO`。

正常状态下只检查一次，成功不代表数据已落盘，后端错误仍可能在返回后才暴露。如果首次检查时处于 Emergency，CLI 在原块设备文件描述符上执行一次 `fsync`，由数据面完成落盘。成功后，CLI 再次校验设备绑定，并向同一守护进程复查 `WRITE_ERROR_SEEN`。复查时仍处于 Emergency 不会重复落盘。非受管设备只执行设备脏页写回。与 `flush --light` 不同，[`detach`](#detach) 不发送 `CHECK_WRITE`。

不带 `--device` 时，只能对 NBD 用 `--listen` 加 `--name`，直接发 `NBD_CMD_FLUSH`。

### export

`cubestorcli export NAME DEST`

直接读镜像文件写出。不连接 NBD、NVMe 或 ublk，也不读 `/dev` 设备。

overlay 先读本地层的映射。没有映射时读共享基线。卷打开了跟随，并且这一块还没在本地改过时，读父卷对应的数据块。若打开父卷时已有 `WRITE_ERROR_SEEN` 标记，两种导出格式都会改读子卷自己的副本。

`--format cubestor` 在导出前检查本机设备映射。只要发现该卷有可写的 NBD、NVMe/TCP 或 ublk 设备，就返回 `EBUSY`（`VOLUME_MAPPED`）。请先解除所有可写映射；只读映射可以保留。此检查不会阻止新的挂载，请在整个导出期间保持停写。

`--format cubestor` 在加载各层映射表前和写入目标卷头前检查源文件的 `local_flags`。本地层或共享层带有已持久化的 [`WRITE_ERROR_SEEN`](#info) 时，返回 `EIO`（`VOLUME_WRITE_ERROR_SEEN`）。若选中的父卷在导出期间新增该标记，复查时也会报错，因为已导出的数据可能来自该父卷。文件检查无法发现仅存在于守护进程内存中的错误。

默认的 `raw` 格式仍可用于抢救数据。裸文件不保留卷标记，导出成功不代表数据完整。

| 参数 | 默认 | 作用 |
| --- | --- | --- |
| `NAME DEST` | 必填 | 卷名和目标文件。目标不能已存在 |
| `--format raw\|cubestor` | `raw` | `raw` 写裸文件，全零页留成空洞；`cubestor` 写成完整的独立卷 |
| `--name` | | 和位置参数里的卷名相同 |
| `--dir` | 配置里的 shared 或 local 后端目录 | overlay 的 shared，或 local 后端目录 |
| `--local-dir` | 配置里的 local | 仅 overlay |
| `--shared-dir` | 配置里的 shared | 仅 overlay。和 `--dir` 二选一 |
| `--follow true\|false` | 配置里的 follow，否则 true | 未改写的页是否读父卷 |

local 后端用 `local export`，或者配置成 local 之后直接 `export`。它不接受 `--local-dir` 和 `--shared-dir`。

### stats

`cubestorcli stats {--unix PATH | --listen ADDR:PORT}`

读控制通道，不是数据面。省略地址时优先用配置里的 `control-socket`，否则使用当前前端默认的 `/run/cubestor/control/<ip>-<port>.ctl`。没开 `metrics` 时 I/O 计数是 0，但排队拒绝计数（`control_rejected`、`ublk_control_rejected`、`handshake_rejected`、`nvme_handshake_rejected`）仍会递增。

`cubestorcli stats --source backend`（不加 `--export`）显示整个后端的空间状态，不能据此判断单卷是否发生写入错误。单卷错误请查 [`info`](#info)。

- `local_space_emergency_active`：`1` 表示处于 Emergency。`local_space_emergency_threshold_bytes` 为实际阈值，`0` 表示关闭监测。
- `local_total_bytes`、`local_available_bytes`：最近一次成功采样的总容量和可用空间。探测失败时保留旧值，关闭监测时不输出。
- `local_prealloc_paused`、`local_cache_fill_paused`：`1` 分别表示暂停预分配、暂停新增缓存填充。后者对 overlay 有意义，退出 Emergency 后仍可能因级别 2 回收而保持 `1`。

| 参数 | 默认 | 作用 |
| --- | --- | --- |
| `--unix` / `-U` | 配置里的控制套接字 | 控制套接字路径 |
| `--listen` | 同上 | 控制通道的 TCP |
| `--export` | 全部卷 | 只留一个卷名（仅卷统计视图） |
| `--interval` / `--watch` | 只打一次累计表 | 秒。先累计，再按间隔打速率 |
| `--count` | 不限 | 打完 N 张表停止。大于 1 必须有 interval |
| `--source` | `all` | `all`、`frontend`、`backend`、`nbd` |
| `--timestamp` | 间隔模式自带时间 | 单次表也打本地时间 |
| `--perf` | false | 切换到按工作线程 × IO 阶段的 `p50/p90/p99` 耗时拆解表（顶部附阶段图例，末行为 `ALL` 汇总） |
| `--perf-on` | false | 通过控制通道在线开启守护进程的阶段级 perf 采集 |
| `--perf-off` | false | 通过控制通道在线关闭守护进程的阶段级 perf 采集 |
| `--perf-reset` | false | 重置守护进程的阶段级 perf 直方图 |
| `--op` | `all` | 仅与 `--perf` 配合，按请求类型过滤：`all`、`read`、`write`、`flush`、`other` |
| `--all-stages` | false | 仅与 `--perf` 配合，强制显示全部阶段列（包括未触发的 `throttle`） |

`--unix` 和 `--listen` 不能同时给。
