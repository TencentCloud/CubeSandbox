# 同一 Linux 主机上的快照映射重叠诊断

关联 [#1934](https://github.com/TencentCloud/CubeSandbox/issues/1934)
和 [#2467](https://github.com/TencentCloud/CubeSandbox/issues/2467)。
在 scripts/snapshot-maps 下使用 Python 3.9 及以上版本运行，无第三方依赖。
工具只读取进程信息和文件元数据，不修改虚拟机或调度配置。

## 使用

选择两台稳定运行的虚拟机，传入虚拟机监控进程的主进程号，不能用线程号。
指定宿主机可见的本地普通内存快照文件，另行确认快照版本。
使用现有的进程信息读取权限，替换示例中的进程号和路径。

```sh
python3 -B -m unittest -v
python3 snapshot_maps.py 1234 5678 /data/snap/memory
python3 snapshot_maps.py 1234 5678 /data/snap/memory --second-snapshot /data/replica/memory --smaps
```

测试用临时文件和两个子进程验证私有写入隔离。Linux 集成测试还需读取子进程的
status、maps 和 smaps，覆盖同路径、硬链接和独立文件。私有写入一页后，
前两种情况的同文件映射仍重叠一页，第三种为零，写入方均产生一页匿名内存。

先用 maps 初筛。读取 smaps 需要遍历页表，请在计时区间外采样。
错误以非零状态退出。缺少映射无法下结论。仅有根文件系统的恢复、匿名内存、
远程文件系统和跨主机比较不适用。两次采样不具备原子性，进程启动时间或文件
身份改变会中止采样，进程内重新映射可能无法检出。

## 结果解读

- mapped_unique_bytes 按文件偏移区间取并集，包含页对齐部分，别名只计一次。
  vmas 为匹配的映射条数。
- offset_overlap_bytes 是两组区间的交集大小。文件不同，即使偏移相同也无法确认内容相同。
- same_file_overlap_bytes 还要求设备和文件索引号一致。未访问页和私有副本仍可计入。
  独立的 XFS 克隆文件即使共享磁盘块，该值也可以为零。
- smaps_kib 汇总全部匹配映射的 Rss、Pss 和 Anonymous，含别名及不重叠部分。
  Pss 也受其他进程影响，不能用 Rss 减 Pss 推算两进程共享量。未启用时为空，
  启用后计数缺失会报错。
- resident_file_overlap_upper_bytes 对同文件重叠量再取两侧非匿名驻留量
  （Rss 减 Anonymous）的较小值作为上限。无计数时为空。若只映射同一页，
  一方私有写入后上限降为零。正值不能证明物理页共享或缓存命中。
  该估算假定普通文件映射稳定，不适用于显式大页。
