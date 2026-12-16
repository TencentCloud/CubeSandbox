# 版本升级

成对替换二进制；停机期间 NVMe 可自动重连，ublk 可通过 `USER_RECOVERY` 自动接管，NBD 不能。

## 替换二进制

1. 对 `cubestord` 发 `SIGTERM`（或 `SIGINT` / `SIGHUP`），等它刷完已打开的可写卷并退出。确认监听端口已释放。
2. 安装**同一版本**的 `cubestord` 和 `cubestorcli`。两个程序对 header 字段的理解必须一致，不要只换其中一个。
3. 用原来的配置启动新守护进程。

`SIGKILL` 之后端口也会释放，可以用同一 `--listen` 马上再起；若进程死在写入半路，下一次打开仍按[数据面流程](../design/data-plane.md)解释：块映射要么还是旧的，要么指向已经落盘的数据。

## 停机期间的设备 I/O

守护进程短暂停机再起来时，三个前端的行为不一样：

| 前端 | 停机期间 | 起来之后 |
| --- | --- | --- |
| ublk | 关闭 `/dev/ublkcN` 后 `/dev/ublkbN` 切入 `QUIESCED`（`UBLK_F_USER_RECOVERY_REISSUE`）；挂载保持不变，在途和新 I/O 挂起等待而非报错 | 用同一 `--listen` 地址启动新 `cubestord` 后，自动并行恢复全部 `QUIESCED` 设备；无需重新 `attach` 或重新挂载 |
| NVMe | 内核侧连接可按 `reconnect_delay` / `ctrl_loss_tmo` / `keep_alive_tmo` 等待并重连 | 在超时窗口内，命名空间上的 I/O 可以自动恢复，一般不用再 `attach` |
| NBD | 与守护进程的那条连接断了就断了 | **不会**自动恢复。需要先 `detach`（或确认设备已松开），再 `attach` |

因此滚动替换时，ublk 和 NVMe 挂载更省事；NBD 挂载要把重新挂载算进操作步骤。如果 ublk 守护进程停机后不打算重启，可用 `cubestorcli detach` 离线逃生通道清理 `QUIESCED` 设备。

## 卷格式兼容性

当前 on-disk 版本号是 **1**。打开与否不靠“猜布局”，而是靠头部里的版本与特性位：

| 机制 | 行为 |
| --- | --- |
| `version` | 全局头 / 本地头各自有版本。低于本程序能理解的下限则拒绝。高于当前、但 incompat 都认识时，只按已知偏移读已知字段，写回时保留原版本号与未知位 |
| `compat_features` | 不认识的位置可忽略，卷仍可打开 |
| `incompat_features` | 不认识的位置直接拒绝打开。本地头同样有一套 local compat / incompat |
| 标志位与未知字段 | 更新已有头时只改已知字段：先读出再改已知 flag，不清整页；更大的 `header_size` 不会被改回 4096 |

因此：同属 v1、且不引入本程序不认识的 incompat 位时，不同二进制可以继续打开彼此写过的卷。一旦某版置上了另一程序不认识的 incompat，对方会拒绝打开，而不是误解析。

例如本版本默认开启 `local-block-remap = true`，新建的稀疏本地层会在 `local_incompat_features` 置 `0x1`（`CUBESTOR_L_INCOMPAT_BLOCK_REMAP`），但共享基线格式保持零变化：

- 集群内不同节点可以混用开/关 `local-block-remap` 配置并读写同一份共享基线；
- 本节点的 `cubestord` 与 `cubestorcli` 须成对升级到支持 `0x1` 的版本；旧版本遇到带 `0x1` 的本地层会安全拒绝打开、`sync` 或 `check --fix`（不会误将其重建为普通卷）；
- 若灰度期间希望新建的本地层仍可被旧版本直接打开，可临时配置 `local-block-remap = false`；若已生成 remap 本地层后需要回滚到旧版本，先对本机未发布的 remap 卷执行 `sync`，再清理本机带 `block-remap` 的本地层，切回旧版本后重新 `prepare` 即可。

更细的字段与刷盘语义见[卷格式](../design/volume-format.md)和[数据面流程](../design/data-plane.md)。
