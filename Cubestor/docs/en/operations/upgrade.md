# Upgrades

Replace both binaries as a pair. During a short daemon outage, NVMe can reconnect and ublk recovers via `USER_RECOVERY`; NBD cannot.

## Replace binaries

1. Send `SIGTERM` (or `SIGINT` / `SIGHUP`) to `cubestord` and wait until open writable volumes flush and the process exits. Confirm the listen port is free.
2. Install matching versions of `cubestord` and `cubestorcli`. Do not upgrade only one of them.
3. Start the new daemon with the same configuration.

After `SIGKILL`, the port is free again and the same `--listen` address can be reused immediately. If a write was interrupted, the next open still follows [data plane](../design/data-plane.md): either the old map entry remains, or a new entry points at data that was already persisted.

## Device I/O during the outage

The three frontends behave differently while the daemon is briefly down:

| Frontend | During the outage | After restart |
| --- | --- | --- |
| ublk | Closing `/dev/ublkcN` transitions `/dev/ublkbN` to `QUIESCED` (`UBLK_F_USER_RECOVERY_REISSUE`); mounts stay intact and I/O waits instead of failing | Starting `cubestord` on the same `--listen` address automatically recovers all `QUIESCED` devices in parallel; no re-`attach` or remount is needed |
| NVMe | The kernel connection can wait and reconnect using `reconnect_delay` / `ctrl_loss_tmo` / `keep_alive_tmo` | Within those timeouts, I/O on the namespace can resume automatically; another `attach` is usually unnecessary |
| NBD | The connection to the daemon is gone | It does **not** recover by itself. `detach` (or otherwise release the device), then `attach` again |

Plan NBD rollouts with an explicit re-attach step. ublk and NVMe mounts are simpler for short daemon replacements; if a ublk daemon will not be restarted, use `cubestorcli detach` as the offline escape hatch to remove `QUIESCED` devices.

## Volume format compatibility

The on-disk version is currently **1**. Open / reject decisions use the header version and feature bits:

| Mechanism | Behavior |
| --- | --- |
| `version` | Global and local headers each carry a version. Below the supported minimum is rejected. Above the current version, with only known incompat bits, known fields are read at current offsets and the stored version is kept on update |
| `compat_features` | Unknown bits are ignored; the volume still opens |
| `incompat_features` | Unknown bits reject the open. The local header has its own compat / incompat pair |
| Flags and unknown fields | Updates change only known fields: read-modify known flags, never wipe the whole page; a larger `header_size` is not forced back to 4096 |

So v1 images without unknown incompat bits stay openable across binaries that share this ruleset. Once a build sets an incompat bit another binary does not know, that binary refuses the image instead of mis-parsing it.

**Design change: cache templates.** The [Global Header](../design/volume-format.md#global-header) now stores the template for clones and new local copies. This uses unused v1 bytes without a migration, version bump, or new feature bit. Upgrading does not copy existing Local Header overrides into the template, and neither does `sync`. A zero template means new copies inherit daemon defaults; an existing local copy keeps its settings.

Before rollback, record the template and local overrides separately with the current `cubestorcli info`. Older tools may ignore the template or clear its fields when rewriting the Global Header. Versions without local cache support also ignore local overrides and may clear them when `check --fix` rebuilds a Local Header. For those versions, remove `local-cache-policy`, `local-cache-writebehind-threshold`, `local-cache-writebehind-threads-max`, `local-cache-writebehind-max-age-ms`, and `local-cache-writebehind-max-dirty` from the configuration and the corresponding daemon and CLI flags.

After upgrading again, compare `info` with the saved values. If the template was lost, set it explicitly on a [new clone](cubestorcli.md#clone). To restore host-specific overrides on a replacement overlay layer, pass them to [prepare](cubestorcli.md#prepare) before `attach`. Neither command changes an existing layer in place.

**Block remapping** has a separate compatibility requirement. This version enables `local-block-remap = true` by default, setting `CUBESTOR_L_INCOMPAT_BLOCK_REMAP` (`0x1`) in `local_incompat_features` on newly prepared sparse local layers while leaving the shared baseline format unchanged:

- Nodes with `local-block-remap` enabled and disabled can freely share the same baseline storage;
- Always upgrade `cubestord` and `cubestorcli` together on a node; older binaries safely refuse to open, `sync`, or `check --fix` a local image carrying `0x1` instead of mis-parsing or rebuilding it;
- If newly prepared local layers must remain directly openable by an older binary during a rollout, explicitly set `local-block-remap = false`; to roll back a node after remap local files exist, first `sync` any unsynced remap local images, remove those local files, downgrade the binaries, and re-`prepare` from shared.

**Shared fast clone** (`shared-fast-clone = true` by default) creates POSIX hard links in the shared store, sets `CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE` (`0x2`) in `local_incompat_features` until materialization completes, and relies on the `st_nlink > 1 -> EMLINK` write guard in `cubestord`, `cubestorcli`, `.so` plugins, and `cubestor-shared-fs-grpc`:

- Local downgrade or daemon/CLI version mismatch on an unmaterialized local clone is safely refused by older binaries via `local_incompat_features` (`ENOTSUP`);
- However, older binaries on another node opening a cross-node `prepare`d volume (or an unflagged unsynced parent that was hard-linked) lack the `st_nlink > 1 -> EMLINK` guard; during a rolling upgrade of an existing cluster with mixed old/new nodes, explicitly set `shared-fast-clone = false` (or `cubestor-shared-fs-grpc --fast-clone=false`) until **every** node and shared-store plugin/server that may write shared volumes has been upgraded, then re-enable it.

Field-level detail lives in [volume format](../design/volume-format.md) and [data plane](../design/data-plane.md).
