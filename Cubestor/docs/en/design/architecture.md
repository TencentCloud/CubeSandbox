# Architecture

Cubestor fully separates the control plane from the data plane: `cubestorcli` creates and publishes volumes; `cubestord` performs volume I/O. New writes stay on the node; unchanged data is read from the shared baseline or a parent volume; changed blocks are published when other nodes need them.

Pluggability is the other half of that split: protocol frontend, volume backend, and shared baseline each swap independently. The hot path talks only through shared interfaces. Changing NBD / NVMe / ublk, overlay / local, or directory / in-process plugin / gRPC does not change the volume format or the other layers.

## Two binaries

| Binary | Responsibility |
| --- | --- |
| `cubestord` | Serve NBD / NVMe / ublk and perform volume I/O |
| `cubestorcli` | Create, import, clone, sync, check, delete, resize, attach |

This split keeps lifecycle work off the hot path. A daemon crash does not leave a half-created volume. CLI header edits do not race a live session rewriting the same page.

```
guest / host process
        ↓  NBD, NVMe over TCP, or ublk
     cubestord
        ├── local layer
        │     └── parent volume (follow unchanged blocks)
        └── shared baseline

     cubestorcli
        └── operates volume files directly
```

Listeners accept loopback only. Remote machines share data through the baseline, then attach locally. Cubestor does not expose the block protocol on the network.

## Pluggable layers

One `cubestord` run fixes one frontend and one backend; the shared baseline is chosen separately. The three layers are orthogonal—extend one without touching the others:

```
client / guest
        │
        ▼
┌───────────────────────────────┐
│  protocol frontend (pluggable)│
│    NBD  ·  NVMe  ·  ublk      │
└───────────────┬───────────────┘
                │  Session
                │  pread / pwrite / flush / write_zeroes / extents
                ▼
┌───────────────────────────────┐
│  volume backend (pluggable)   │
│    overlay  ·  local          │
└───────┬───────────────┬───────┘
        │               │
        ▼               ▼
   local layer         shared baseline (pluggable, overlay only)
   (host files)          ├── directory (`shared-dir`)
                         ├── C ABI .so (`shared-plugin-so`)
                         └── gRPC (`shared-plugin-grpc`)
```

| Layer | Provided today | When you swap it |
| --- | --- | --- |
| Protocol frontend | NBD, NVMe, ublk | Different block protocol; volume format and backend stay |
| Volume backend | `overlay`, `local` | Different layout / publish semantics; frontend and shared adapters stay |
| Shared baseline | `shared-dir` / `shared-plugin-so` / `shared-plugin-grpc` | Different data store; headers, maps, publish / reclaim stay in the main program |

The three shared-baseline adapters expose the same volume operations. See [storage-plugin.md](storage-plugin.md). Volume format, block maps, publish order, and reclaim stay in the main program so adapters do not each reinvent them.

One daemon instance has one frontend and one backend. Change either by starting another process. `--multi-instance` allows several daemons; each is still one frontend / backend pair.

## Backend modes

| Mode | Layout | Use |
| --- | --- | --- |
| `overlay` | `local-dir` + shared baseline | Multi-node shared baseline |
| `local` | One volume file in one directory | Single-node, no publish |

## Read / write path

NBD, NVMe, and ublk collapse to the same operations: byte-range read, write, flush, write-zeroes, and extent query. The protocol layer does not interpret the volume format.

```
client block request
  → protocol frontend (byte range, rate limit)
  → open volume
  → look up block map
       ├── local block   → read / write local layer
       ├── shared data   → read shared baseline
       ├── follow parent → read unchanged blocks
       └── no data       → return zeroes
```

After open, the block map is demand-loaded by page. With a 4 KiB block size, one map page holds 1024 entries (4 MiB of virtual space).

## Control plane and data plane

- **Control plane**: `cubestorcli` create / import / clone / sync / check / delete / resize. Headers are complete before a volume is served. If the daemon finds a missing file at open, it fails; it does not create one. Same-host local+shared vs shared-only remote flows: [control plane](control-plane.md).
- **Data plane**: reads and writes on an open volume. Data hits disk first; the map updates next; flush then persists bitmaps and maps in a fixed order. See [data plane](data-plane.md).

The control channel is separate from the data-plane listeners and answers `cubestorcli stats`, `perf`, and online policy flag commands. Every frontend opens it automatically at `/run/cubestor/control/<ip>-<port>.ctl` (or under `$XDG_RUNTIME_DIR`/`$TMPDIR` when non-root) unless overridden via `control-socket` / `--control`.

## Startup and shutdown

Startup order keeps a half-ready process from looking available:

1. Parse config; CLI overrides same-named file keys.
2. Without `--multi-instance`, take `/run/cubestor/cubestord.lock` exclusively; exit with `already running` if held.
3. If `--pidfile` is set, lock it non-blocking until exit.
4. Open backend directories; start reclaim when overlay reclaim level > 0.
5. Bind the frontend; fail if the address is taken.
6. Bind the control channel if configured; on failure close the frontend and exit.
7. Record the listen address under `/run/cubestor/instances/<pid>`.
8. With `--run CMD`, pass the address in the environment and stop when the child exits; otherwise wait for signals.

The `--daemon` parent exits only after step 7 succeeds. On startup failure it prints an error and exits non-zero. With `--listen` port 0, the instance record stores the kernel-assigned port, not the literal `:0`.

| Signal | Behavior |
| --- | --- |
| `SIGTERM` / `SIGINT` / `SIGHUP` | Stop accepting, flush [writable volumes still open](data-plane.md#close), write a metrics snapshot, remove pidfile and control socket, exit |
| `SIGUSR1` | Log current metrics and refresh `--stats-file` without interrupting I/O |

The same signals apply during `--run`; stop signals finish the child first.

## Threads

When `threads` is omitted, NBD, NVMe, and ublk default to online CPUs × 4, clamped to 16–256.

`conn-batch` defaults to 8 and limits the requests handled on one connection per wake for NBD and NVMe. NBD uses `EPOLLONESHOT`: one worker owns a connection at a time, so requests on that connection do not run in parallel and write / flush order stays stable. A connection stalled on a rate limit is not re-armed into epoll until a timer wakes it; other connections keep running.

NVMe/TCP uses two independent epoll instances. The former handshake workers (`threads` clamped to 4–16) handle handshakes, Admin queues and keep-alive checks. After Connect, only I/O queues move to the `threads` data workers. `EPOLLONESHOT` still serializes each connection. Admin commands need not queue behind flushes even when all data workers are waiting for storage.

FLUSH and FUA completion semantics are unchanged. Kernel namespace probe reads during attach and outstanding I/O during detach can still wait for data workers.

Opening a volume can still block a control worker. If slow opens occupy all control workers, Admin commands, handshake cleanup and Keep Alive timeout checks must wait. This can delay volume lock release even for unrelated controllers. See [NVMe/TCP](../protocol/nvme.md).

ublk uses a sharded inline `io_uring` worker pool: each worker owns one `io_uring`, one reusable user-copy buffer, and a local timer heap for deferred rate-limit retries, multiplexing hardware queues from many `/dev/ublkbN` devices without sleeping on a shared thread.

See [constraints.md](constraints.md) for design assumptions and explicit limits.
