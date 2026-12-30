# Cubestor

## What

Cubestor is a new cross-node storage design built for agent sandboxes, such as CubeSandbox.

It keeps sandbox disk I/O close to local-disk speed in steady state, and still lets a sandbox come back quickly on another machine through snapshot or pause.
The writable local layer takes the hot path, so shared storage is not on every request. Unchanged data can be filled from a shared baseline and cached on the node after the first miss.
Cross-node recovery does not ship a whole image again: a copy-on-write clone is ready immediately on the new node, and `sync` publishes only blocks that changed relative to the shared baseline.
The same volumes export over NBD, NVMe over TCP, or Linux ublk for VMs and local processes.

[Documentation](docs/en/design/architecture.md)

## Why it exists

Full image copies are slow and waste disk. Putting every read and write on shared storage makes that store the bottleneck.

Cubestor splits the two jobs:

- Device writes always stay local. If [reclaim](docs/en/design/reclaim.md) cannot free enough space, writes can fail with `ENOSPC` or `EDQUOT` rather than modifying the shared baseline.
- Unchanged data is read from the shared baseline and may be cached locally after the first miss.
- A copy-on-write clone becomes usable without copying the whole volume first.
- Incremental `sync` publishes only changed blocks, so other nodes pick up updates without a full redistribute.

When local space runs low, both `local` and `overlay` enter [Emergency](docs/en/design/reclaim.md#emergency) to reduce preallocation and make managed device light flushes wait for local durability. Sequential writes, shared reads and snapshots may slow down. See [performance impact and protection limits](docs/en/design/constraints.md#emergency) and [checking a volume for write errors](docs/en/operations/cubestorcli.md#info).

## Architecture

```
VM / host process
        ↓  NBD, NVMe over TCP, or ublk
     cubestord
        ├── local layer     new writes on this node
        └── shared baseline read by many nodes

     cubestorcli
        └── create, clone, sync, check, attach, delete
```

`cubestord` only exports volumes that already exist. Volume lifecycle belongs to `cubestorcli`.

Two storage modes:

- **overlay**: local writable layer + shared baseline, for multi-node sharing.
- **local**: one complete volume in a single directory, no shared baseline.

The built-in shared store is a directory. C ABI and gRPC plugins are also available; that surface is still under active development and may be refined.

## Highlights

- **Pluggable stack**: protocol frontend, volume backend, and shared store each swap independently (NBD / NVMe / ublk, overlay / local, directory / C ABI / gRPC)—extend one layer without rewriting the rest.
- **Near-local performance**: steady-state I/O stays on the local layer; remote baseline data is pulled on demand (and may be cached locally after the first miss), so shared storage is not on every request.
- **Block map → dense backend**: guest-visible holes stay in the map; allocated data is packed into dense physical blocks, which is friendlier to shared and object-style backends than hole-heavy sparse files.
- **Room for advanced features**: the same map and plugin seams leave space for later business-facing add-ons (for example hot-page tracking) without changing the export model.
- **CoW clone and delta sync**: clones are usable immediately; `sync` publishes only blocks that changed relative to the shared baseline.
- **Split control and data planes**: lifecycle stays in `cubestorcli`, I/O in `cubestord`—clearer focus, simpler coupling, and opening a volume never creates or deletes it.

## License

[Apache License 2.0](LICENSE)

Start with the [architecture](docs/en/design/architecture.md) for design, then volume layout, protocols, configuration, commands, and upgrades.
