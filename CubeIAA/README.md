# CubeIAA

Chunked DEFLATE compression for VM memory images, with optional offload to
Intel IAA (In-Memory Analytics Accelerator) through the Intel Query
Processing Library (QPL).

It comes as a small C library (`libcubeiaa.a`) and a command line tool
(`cubeiaa`). It turns a memory image file into a compressed file and back,
keeping the holes of a sparse file, and it is designed so that every chunk can
be decoded on its own.

## Why it is built this way

Memory snapshots are large, mostly zeros and fairly compressible. On the
memory snapshots of two real workloads, compression halves them (see
*Performance*, which also compares IAA with zstd and lz4). The format follows
from how snapshots are restored:

- **Restore by demand paging.** A compressed file cannot be mapped as VM
  memory. Decompress it to a file first and let the hypervisor map that file
  and page on demand, as Cloud Hypervisor does (`MAP_PRIVATE` on the memory
  file). Decompressing an entire image straight into guest RAM before the VM may
  start makes restore several times slower than demand paging once many VMs
  are restored at the same time.
- **Independent chunks.** Every chunk is a DEFLATE stream of its own with no
  reference to any other chunk. A chunk can be decoded without reading what
  precedes it, and any DEFLATE decoder can read what any engine wrote.
- **Holes stay holes.** Only the data extents of the input are compressed. An
  all-zero chunk inside a data extent stores nothing. The extents are read
  with `FIEMAP` and the pages in the page cache with `mincore`, without
  syncing the file: on XFS `SEEK_DATA`, and `FIEMAP` alone, miss pages just
  written into a reflink clone.
- **A job the accelerator does not take is run again.** With many processes
  handing work to the same devices at once, a job is now and then left
  untaken. It is executed again, up to 200 times, and the summary line counts
  such jobs as `retried=` and `giveups=`.
- **Every chunk is checked when it is decompressed**, also one the engine
  stored uncompressed.

## Build

```sh
make                                      # zlib engine only, needs zlib
make WITH_QPL=1 QPL_DIR=/path/to/qpl       # adds the iaa and sw engines
make test [WITH_QPL=1 QPL_DIR=...]         # about 450 checks
```

`QPL_DIR` is an installation of [intel/qpl](https://github.com/intel/qpl) with
`include/` and `lib64/libqpl.a`. The library is written in C++, so the programs
are linked with the C++ driver. The iaa engine needs IAA devices with enabled
work queues, configured with `accel-config`, and `libaccel-config` at run time.

## Command line

```sh
cubeiaa engines                                 # which engines work here
cubeiaa compress -e iaa memory.bin memory.ciaa  # -c 4M by default
cubeiaa decompress memory.ciaa memory.restored   # checks every chunk's CRC
cubeiaa decompress --atomic memory.ciaa volume    # written beside volume, put in place when complete
cubeiaa snap -s /path/snap.sock memory.stream     # compresses the pages a VM has modified, where the memory lies
cubeiaa serve -s /path/memory.sock memory.stream  # decodes the stream into the VM's memory before the VM starts
cubeiaa verify memory.ciaa memory.bin            # CRC of every chunk, compare
cubeiaa info memory.ciaa                         # header fields and totals
```

| Option | Meaning |
|---|---|
| `-e auto\|iaa\|sw\|zlib` | Engine. `auto` (default) picks `iaa` when a device answers, else `zlib`. |
| `-m fixed\|dynamic` | Huffman code for `iaa` and `sw`. `fixed` (default) is faster, `dynamic` compresses a little better. |
| `-l 1..9` | zlib level, default 1. |
| `-w 4K\|32K` | zlib LZ77 window. Default 4K, the largest that IAA can decode. |
| `-c SIZE` | Uncompressed bytes per chunk, 64K to 256M, default 4M. |
| `-j N` | Worker threads, default the number of CPUs, at most 64. |
| `--no-verify` | Skip the CRC check when decompressing. |
| `--atomic` | `decompress`: write to `<out>.cubeiaa-decoding`, fsync, then rename it over `<out>`. Until then `<out>` is what it was, and the file beside it says that a decode is on. Nothing is left beside `<out>` when the decode fails or is stopped. |
| `--wait SECONDS` | `serve` and `snap`: give up waiting for the hypervisor after that long. Default 300; 0 waits for ever. |
| `--no-readahead` | `serve`: do not ask the kernel to read the entire stream into the page cache at the start. It is done by default, while the hypervisor is waited for, so that the decode does not wait for the disk at every chunk. |
| `--no-sync` | With `--atomic`: put the restored file in place without the fsync. It is complete for everybody who reads it from then on; its data reaches the disk when the kernel writes dirty pages back. |
| `-s PATH` | `serve` and `snap`: the Unix socket to wait for the hypervisor on. |

`snap` waits on its socket for the hypervisor, which sends the address, the
length and the offset in the image of each range of its memory the VM has
modified (up to 2048, or none), and reads them through `/proc/<pid>/mem` of
the hypervisor. It has to run as the same user, or with `CAP_SYS_PTRACE`. A
range that the guest has zeroed is recorded as zero, for it differs from the
image the snapshot is taken against all the same. What it writes is the
stream, as `compress` writes it, neither synced nor followed by a hole up to
the size of the memory: the hypervisor is kept waiting for neither, and the
caller makes the image of the stream (Cubelet: `EncodedMemoryImage.Replace`).

`serve` waits on its socket for the hypervisor, which has mapped the image the
VM was restored from as the VM's memory and sends the address, the length and
the offset in the stream of each of its memory regions. `serve` decodes every
chunk of the stream and writes it through `/proc/<pid>/mem` of the hypervisor
where it belongs, after asking the hypervisor to remap those ranges as
anonymous pages, so that the base page is not read from the disk for nothing.
It answers once everything is written, and leaves. It has to run as the same
user, or with `CAP_SYS_PTRACE`.

`compress` and `decompress` end cleanly on `SIGTERM`, `SIGINT` and `SIGHUP`:
each thread finishes the chunk in its hands, every engine is closed once its
job has returned, and the program leaves with `stopped before the end`. They
must be stopped that way and not killed. A job in flight at an accelerator
belongs to the process that submitted it, and a process killed with one can
leave the device's work queue stuck: on Linux 6.8 with `idxd`, the drain the
driver issues when a queue is closed then never completes, and every later
process that closes a queue of that device hangs in the kernel for good.
`snap` and `serve`, asked that way while they wait for the hypervisor, leave
at once and take their socket with them.

Environment variables: `CUBEIAA_DEBUG=1` prints the status of every job that
fails or is run again, `CUBEIAA_IAA_NUMA=<node>` names the NUMA node whose
devices to use, `CUBEIAA_IAA_NO_MIGRATE=1` disables the thread move described
below.

## In CubeSandbox: compressed pause packages

Cubelet stores the memory image of a pause package as a CubeIAA file instead
of guest RAM when the node is set to (`Cubelet/storage/memory_codec.go`).

**On the node that pauses.** After the hypervisor has written the image,
Cubelet runs `cubeiaa compress` on it in a separate process while the rootfs
is being committed. The encoded stream then replaces the image in place: same
file, same name, same logical size, a hole after the stream. The snapshot
catalog records `memory_encoding: cubeiaa`. The image is replaced only after
the stream is complete, so a pause that fails or is cut short leaves either a
raw image or no package at all.

**On the node that resumes.** Cubelet clones the package image into a volume
the sandbox owns, runs `cubeiaa decompress` into it and hands that volume to
the hypervisor. Every chunk's CRC is checked. The sandbox's own volume is what
the next pause or commit overlays on.

Only a resume from a pause package takes this path. A sandbox created from a
template maps the memory file of the template, which is never encoded.

Node settings. Cubelet reads them each time it pauses or resumes, except
`CUBE_CUBEIAA_PROCS`, which it reads once.

| Variable | Meaning |
|---|---|
| `CUBE_PAUSE_MEMORY_CODEC` | `cubeiaa` turns it on for the `xfs` and `jfs` backends. Unset, `raw` or `none` keeps images raw, which is the default. |
| `CUBE_CUBEIAA_BIN` | The `cubeiaa` program. Unset, Cubelet looks for it next to its own executable, then in `PATH`. |
| `CUBE_CUBEIAA_DECODE_SYNC` | Whether a resume waits for the decoded image to be on the disk: `1` by default, `0` to start the VM as soon as the image is written. On a hard disk 10 sandboxes resumed in 51 s with the wait and in 10.6 s without. The write is not gone: the first snapshot or pause after the resume waits for it. |
| `CUBE_CUBEIAA_ENGINE` | Engine that compresses: `iaa` (default), `sw` or `zlib`. |
| `CUBE_CUBEIAA_CHUNK` | Size of the chunks a pause package is compressed in, as `cubeiaa` takes it: 64K to 256M, unset for its default of 4M. |
| `CUBE_CUBEIAA_JOBS` | Worker threads of the program, 8 by default. A thread stays on its CPU until its job returns. |
| `CUBE_CUBEIAA_PROCS` | How many `cubeiaa` processes may run on the node at once, 8 by default. Their threads all hand work to the same devices, and past a few hundred threads at once jobs are left untaken and everything gets slow. A pause or a resume waits for its turn. |

Limits:

- **A program must not be killed while it uses the accelerator.** Cubelet asks
  `cubeiaa` to stop and waits for it; see above.
- **Only pause packages are encoded.** Runtime snapshots and templates keep a
  raw image as the base, because later incremental snapshots overlay onto
  clones of them; with `CUBE_CUBEIAA_SNAPSHOT=dirty` only the pages a VM has
  modified are compressed, into a stream beside the base. An encoded image is
  refused as an overlay base, and the snapshot that needed it captures every
  page instead.
- **`cubestor` packages are never encoded.** Their memory images are block
  devices.
- **Decoding needs no accelerator.** Cubelet decodes with IAA when a device
  answers and retries with zlib when that fails, so a package made on one
  node can be resumed on any node that has the `cubeiaa` program. A node
  without it refuses to resume the package.
- **Every node must know the encoding before it is turned on anywhere.** A
  Cubelet older than this one ignores `memory_encoding` and maps the encoded
  stream as guest RAM. Upgrade all nodes of a cluster first.
- **Encoding is on the pause path.** It runs while the rootfs is committed, so
  a pause takes longer by the encoding time that is not hidden behind that.
- **Many sandboxes at once.** A pause and a resume take longer with every
  sandbox handled at the same time. With encoding on and 100 sandboxes paused
  at once, a pause takes 12 s against 0.6 s with raw images, and a resume
  18 s against 6 s. With 600 sandboxes the pause takes 80 s, inside the 120 s
  that CubeSandbox allows. On disk an encoded package saves 17–31% against a
  raw one, not the 4× its file size suggests, and resuming it writes the
  entire image again. Compression does not go past about 3.6 GB/s on a host,
  however many processes run.
- **Not in the deployment.** The one-click deployment neither installs the
  `cubeiaa` program nor sets the node settings, and CubeMaster is not told
  which nodes have the program. A node without it refuses to resume an
  encoded package, so the setting must be on for every node that resumes
  one.

### Snapshots with their memory compressed

With `CUBE_CUBEIAA_SNAPSHOT=dirty` Cubelet compresses the pages a VM has
modified since it was restored, where the memory lies, in the VM, the way
Sabre (OSDI 2024) does (`Cubelet/storage/memory_snapshot.go`). A snapshot
then keeps a clone of the image the VM was restored from as its base and a
stream of the modified pages.

- `cubeiaa snap -s <socket> <stream>` is started for a pause package or a
  runtime snapshot. The hypervisor, with the VM stopped, names the ranges of
  memory the VM has modified on the socket; `snap` reads them through
  `/proc/<pid>/mem` of the hypervisor and writes the stream. No earlier image
  is read back from the disk. For that time the stream lies in a directory
  under `/dev/shm` that only the user of Cubelet may use; Cubelet puts it into
  the memory volume once the VM runs on again. (`CUBE_CUBEIAA_STAGING_DIR`
  names another such directory, on a faster disk: it has to belong to the user
  of Cubelet, be open to nobody else and hold nothing else, since Cubelet
  empties it when it starts.)
- `cubeiaa serve -s <socket> <stream>` writes the stream into the memory of
  the hypervisor before the VM starts. The hypervisor maps the base image as
  the VM's memory; `serve` decodes every chunk and writes it where it belongs
  through `/proc/<pid>/mem`, and answers once everything is written. Nothing
  is decoded onto the disk.

**What it changes.** One node, ten sandboxes of 2000 MiB at once, each
writing 128 MiB before every pause, until the first request of a guest is
answered after the restore:

| | raw | `dirty` |
|---|---|---|
| resumed right after the pause, hard disk | 29.7 s | 12.4 s |
| resumed, page cache dropped before, hard disk | 74 s | 28 s |
| rolled back, page cache dropped before, hard disk | 45–105 s | 26–30 s |
| resumed, NVMe | 1.6 s | 2.4 s |
| space taken after four pause and resume rounds, per sandbox, hard disk | 691 MB | 298 MB |

- **On a hard disk a restore that reads from the disk is about twice as
  fast.** Without the setting every pause and snapshot writes the modified
  pages into a clone of the image and cuts it into thousands of extents, and
  the guest then pages them in one by one. With it the base is never written
  to, and the pages come from one stream.
- **On NVMe no step gets faster.** Every restore decodes the stream first,
  which takes 0.3–0.8 s more for ten sandboxes at once.
- **A rollback to a snapshot just taken is slower on either disk**, by
  0.3–0.5 s for ten sandboxes at once, since its pages are still in the page
  cache and nothing is read from the disk either way. On a hard disk the
  first one takes 2.4 s more.
- **The space is less than half on both disks.** After four rounds of pause
  and resume a sandbox has 298 MB against 691 MB on the hard disk, and 296 MB
  against 665 MB on NVMe. Snapshots taken in a row do not get smaller,
  because every stream holds all the pages modified since the restore: the
  third of three takes 804 MB against 767 MB.

## Library

```c
#include "cubeiaa.h"

cubeiaa_opts_t opts;
cubeiaa_default_opts(&opts);
opts.engine = CUBEIAA_ENGINE_IAA;
cubeiaa_compress_file("memory.bin", "memory.ciaa", &opts, &stats, err, sizeof(err));
cubeiaa_decompress_file("memory.ciaa", "memory.bin", &opts, &stats, err, sizeof(err));
```

`cubeiaa.h` also offers the single-buffer codec
(`cubeiaa_codec_open`, `cubeiaa_compress_buf`, `cubeiaa_decompress_buf`,
`cubeiaa_codec_close`) with one context per thread, a CRC32 helper, and
`cubeiaa_read_header` / `cubeiaa_read_index` to inspect a file. Without
`WITH_QPL`, the iaa and sw engines are absent: `cubeiaa_engine_available`
returns 0 for them and a request for them fails with `CUBEIAA_E_NOSUPPORT`.

## File format

All fields are little-endian.

| Offset | Size | Content |
|---|---|---|
| 0 | 8 | Magic `CUBEIAC1` |
| 8 | 2 | Format version, 1 |
| 10 | 2 | Header size, 64 |
| 12 | 4 | Flags. Bit 0: sparse, chunks that lie in a hole are not listed in the index. |
| 16 | 4 | Chunk size |
| 20 | 4 | Number of index entries |
| 24 | 8 | Size of the original file |
| 32 | 8 | Offset of the index, 64 |
| 40 | 8 | Offset of the first chunk's data |
| 48 | 4 | Engine that wrote the file (information only) |
| 52 | 4 | CRC32 of the header with this field set to 0 |
| 56 | 8 | Reserved, 0 |

The index follows the header with one 24-byte entry per chunk: offset of the
chunk in the original file (8), uncompressed size (4), stored size (4), flags
(4), CRC32 of the uncompressed chunk (4). The chunk data follows in the order
of the index.

| Chunk flag | Meaning |
|---|---|
| `CUBEIAA_CHUNK_STORED` (0x80000000) | The chunk did not compress. Its bytes are stored as they are. |
| `CUBEIAA_CHUNK_ZERO` (0x40000000) | The chunk is all zeros. Nothing is stored, it is restored as a hole. |

Chunks start at the start of each data extent of the input and are cut at the
chunk size. Their offset in the index entry says where a chunk belongs.

## Engines and what they can read

| Written by | Read by `iaa` | Read by `sw` | Read by `zlib` |
|---|---|---|---|
| `iaa`, fixed or dynamic Huffman | yes | yes | yes |
| `sw` | yes | yes | yes |
| `zlib`, 4K window (default) | yes | yes | yes |
| `zlib`, 32K window | **no** | **no** | yes |

The last row is a limit of the hardware. IAA decodes a DEFLATE stream only
when it refers back at most 4 KiB. zlib with its usual 32K window produces
longer references for some data, and IAA then fails with
`QPL_STS_BAD_DIST_ERR`. This is why the zlib engine defaults to the 4K window.

## The thread must sit on a node that has a device

QPL 1.x submits a job only to the devices of the NUMA node the calling thread
runs on. Setting `job->numa_id` to another node does not change that: on a
host whose IAA devices are all on node 0, a thread on node 1 gets
`QPL_STS_NOT_SUPPORTED_BY_WQ` for every job. To avoid that, the library picks a
node that has an enabled device and, when the calling thread runs elsewhere,
moves the thread there for the time of each job and puts it back afterwards.
The thread stays inside its current affinity mask when that still contains a
CPU of the target node. When it does not, as with `taskset -c` to the other
socket, the thread goes to a CPU of the target node for the job, because that
is the only way to reach a device. A cgroup cpuset cannot be left this way,
the kernel rejects the request and the job fails as before.

## Performance

Two memory snapshots of real workloads, from the artifact of Sabre (OSDI
2024), 4 MiB chunks, Xeon Platinum 8463B, four IAA devices with eight shared
work queues each, all on one socket, threads pinned to that socket, CPU
governor `performance`, QPL 1.2. Throughput is uncompressed bytes divided by
the wall time of the whole command, including file I/O and, when
decompressing, the CRC check of every chunk. Every round trip was compared
byte for byte.

| Engine | Threads | Compress MB/s | Ratio | Decompress MB/s |
|---|---|---|---|---|
| `iaa`, fixed Huffman | 1 | 717–741 | 2.13–2.27 | 784–804 |
| `iaa`, fixed Huffman | 8 | 2110–2210 | 2.13–2.27 | 1717–1814 |
| `iaa`, dynamic Huffman | 1 | 545–551 | 2.29–2.43 | 740–752 |
| `iaa`, dynamic Huffman | 8 | 2019–2041 | 2.29–2.43 | 1720–1882 |
| `sw`, QPL software path | 1 | 284–294 | 1.92–2.04 | 343–352 |
| `sw`, QPL software path | 8 | 1414–1474 | 1.92–2.04 | 1858–1861 |
| `zlib -1`, 4K window | 1 | 56–58 | 2.39–2.54 | 209–216 |
| `zlib -1`, 4K window | 8 | 382–386 | 2.39–2.54 | 1316–1325 |

The input files are 176 MB (pythongrpc) and 183 MB (pillow), so the figures
with one thread include a fixed start-up cost of a few tens of milliseconds.

### Comparison with software compressors

The same inputs compressed with the tools that ship with the OS (zstd 1.5.5,
lz4 1.9.4, gzip 1.12), plus a third input: 268 MB read from the anonymous
mappings of six daemons of the host (a database, the journal, two storage
daemons, the container runtime and CubeMaster), 41% of whose 4 KiB pages are
all zeros. Wall time and CPU time (user plus system) are for the whole command.

| Compressor | Threads | Memory snapshots, ratio | Wall s / CPU s | Process memory, ratio | Wall s / CPU s |
|---|---|---|---|---|---|
| `cubeiaa`, `iaa`, fixed Huffman | 8 | 2.13–2.27 | 0.09 / 0.37 | 6.7 | 0.09 / 0.36 |
| `zstd -1` | 8 | 2.44–2.63 | 0.07 / 0.48 | 12.6 | 0.07 / 0.40 |
| `lz4` | 1 | 2.01–2.13 | 0.38 / 0.38 | 7.7 | 0.37 / 0.37 |
| `gzip -1` | 1 | 2.44–2.60 | 2.9 / not measured | 9.7 | 1.68 / 1.68 |
| `cubeiaa`, `zlib -1` | 8 | 2.39–2.54 | 0.48 / not measured | 8.9 | 0.38 / 2.76 |

On memory-like data, `zstd -1` compresses 1.1 to 1.9 times smaller than IAA
(less against IAA's best setting, dynamic Huffman), as fast or faster, with
10–30% more CPU time. IAA is far ahead of DEFLATE-class software
(zlib, gzip) and gives a ratio close to lz4's.

Decompression is where IAA gains wall time: 2.0–2.7 GB/s with 8 threads
(0.09–0.10 s for the inputs above) against 1.0–1.7 GB/s for `zstd -d`, which
uses one thread per frame (0.16–0.18 s), and 1.0–1.2 GB/s for `lz4 -d`. It
costs two to three times the CPU time of `zstd -d`, because QPL has the
submitting thread spin (`_mm_pause()` in a loop) until the job completes.

## Limits

- The format carries a CRC32 per chunk. It detects damage, it is not a
  cryptographic check, and nothing is encrypted.
- A chunk is at most 256 MiB. Larger is not better. On the pillow snapshot the
  chunk size barely matters between 64K and 4M, and beyond that it gets slower
  because there are fewer jobs to spread over the engines: with 8 threads,
  compression runs at 2.1 GB/s with 4M chunks, 1.8 GB/s with 16M and
  1.2 GB/s with 64M, and decompression at 1.8, 1.2 and 0.9 GB/s.
- `iaa` compresses with dynamic Huffman about 25% slower than with fixed
  Huffman for a ratio that is 7% better.
