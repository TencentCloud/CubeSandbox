# 内存基线指纹守护（memfp-v2）

Pause/Resume 直接用发布时捕获的内存卷恢复沙箱的客户机 RAM：恢复出的 VM 中每个仍然
干净的页，都是通过 `MAP_PRIVATE` attach 从这些字节提供的。内存镜像在发布之后如果被
篡改或漂移，就会被静默地当作客户机内存提供给 VM。内存基线指纹守护为每份内存镜像生成
一个廉价的完整性指纹，在一个可信时刻（发布、restore attach、回滚）记录下来，并在字节
被复用之前复验。与之互补的性能机制——content-rebase 暂停内存档位——保证这条快照链在
多个 pause/resume 周期后不碎片化。

> 守护机制作用于 [快照、回滚与克隆](./snapshot-rollback-clone.md) 中描述的
> pause/commit 内存阶梯，并与 [沙箱内存优化与回收](./memory-reclaim.md) 中的运行期
> 内存机制互补。

---

## 指纹格式

```
memfp-v2:dev:ino:size:mtime_ns:ctime_ns:ifmt:sha256(4x64KiB samples)
```

一次校验只花一次 `stat` 加至多 256 KiB 的读取，因此守护可以常开。`ctime` 连 root 都
无法回拨，所有 VFS 层面的写入都能被检测到；在卷的 0/25%/50%/75% 处取确定性采样，可以
捕获绕过文件系统的写入。`st_blocks` 被有意排除：在 XFS 上它是分配记账计数器而非内容
约束，异步预分配收敛会让未被触碰的卷误触发守护。

## 记录点（可信时刻）

- **R2 — 暂停发布**：暂停发布器在暂存路径仍然存活（字节已定稿）时为内存卷计算指纹，
  记入快照目录项（`memory_fingerprint`）。此处指纹失败只会把后续 restore 校验降级为
  legacy 跳过，绝不会让暂停本身失败。
- **R1 — 创建/恢复 attach**：VM 实际映射的内存卷被计算指纹并绑定进内存 lineage
  （runtime base、restore base、启动祖先），记录随 CubeBox blob 持久化，Cubelet 重启
  后依然生效。
- **R3 — 回滚收尾**：restore base 在包内存对象仍处于激活状态时，以其指纹重新绑定。

## 门禁

- **G2 — restore attach**：内存卷被以 `MAP_PRIVATE` 映射之前，当前卷必须与发布时记录
  匹配。失配时以 `ErrMemoryFingerprintMismatch`（错误中含记录值与当前值）使创建失败，
  而不是把被篡改的字节静默恢复为客户机内存。这是唯一的硬门禁。比对分两级：稳定文件按
  完整指纹比对；发布之后被再具现化的卷——例如 cubestor 对象从对象存储重新落成一个新
  本地文件，`ino`/`mtime`/`ctime` 合法地变了而内容未变——只按内容（大小 + 采样内容
  哈希）校验，并记录一条 WARN 日志。内容被改动在两级下都无法通过。
- **G1 — 捕获档位**：每个克隆或叠加基线的 pause/commit 档位都会先对照 lineage 记录
  复验该基线——包括把客户机 RAM 叠加到导入磁盘的 commit 档位，以及 content-rebase
  档位开启时的启动祖先克隆。结果是三态：
  - 确认失配或指纹出错：像其他不可用基线一样跳过该档位，阶梯回退到自包含的全量捕获；
  - 基线只是没有设备路径——cubestor 按名称从目录解析基线，从不为了算指纹临时具现化
    一份——此时保留档位、不做校验：「无法校验」不等于「已被改动」，在这里跳过会让
    所有 cubestor 基线档位失效；
  - lineage 行没有记录：trust-on-first-use（见下）。

## Legacy 兼容

没有指纹的目录项与 lineage 行（legacy 数据，或无法计算指纹的生产方）直接跳过校验，并在
第一次验证使用时采纳新值（**trust-on-first-use**）：从下一次捕获起即被守护。捕获与暂停
本身永远不会因为指纹问题失败——只有 restore attach（G2）会拒绝。

---

## 运维注意事项

- **开启**：守护机制无需配置，默认开启。
- **红线**：不要对 cube 存储根运行 `xfs_fsr` 或其他会搬移 extent 的碎片整理。extent
  搬移会改变指纹，受影响沙箱在下次暂停时会保守地回退为全量捕获（不丢数据；这是性能
  回退，不是故障）。
- **失配现象**：restore 失败并报
  `memory volume ... changed since publish (recorded ..., current ...)`；请排查发布到
  resume 之间是什么触碰了该卷。
