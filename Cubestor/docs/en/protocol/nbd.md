# NBD

The NBD frontend implements Fixed Newstyle and defaults to `127.0.0.1:10809`.

It listens on loopback only: cross-node sharing goes through the shared baseline rather than exposing NBD on the network. Local VMs or kernel NBD devices connect to this loopback address.

Kernel attach is performed by `cubestorcli attach`: userspace completes `NBD_OPT_GO`, hands the connected socket to the kernel via NBD generic netlink, and exits. When `--device` is omitted, the kernel picks a free `/dev/nbdN`. Afterward, all I/O flows directly between the kernel and `cubestord` without `attach` in the path.

## Handshake

The server sends `NBDMAGIC` and the newstyle version. Clients must set `NBD_FLAG_C_FIXED_NEWSTYLE`. When `NBD_FLAG_C_NO_ZEROES` is also set, the export-name response omits the trailing 124 zero bytes.

Without fixed newstyle, only legacy `NBD_OPT_EXPORT_NAME` is accepted.

Limits:

| Item | Limit |
| --- | --- |
| Handshake read/write timeout | 30 s |
| Pending handshake queue | default 512 (configured via `[common] accept-queue`, served by a fixed pool of 4–16 handshake workers with matching TCP `listen` backlog; overflow increments `cubestor_nbd_handshake_rejected_total`) |
| Options per connection | max 32 (first successful `NBD_OPT_LIST` grants a one-time allowance of `4 * exports` extra options) |
| Option payload length | max 16 KiB |
| Option string length | max 4096 bytes |
| Max request payload | 64 MiB |
| Transmission-phase timeout | cleared once transmission begins |

## Supported options

| Option | Behavior |
| --- | --- |
| `NBD_OPT_EXPORT_NAME` | Legacy; selects export and enters transmission directly |
| `NBD_OPT_ABORT` | Replies with ACK and disconnects |
| `NBD_OPT_LIST` | Lists names from backend `list_exports()` (protocol option, distinct from `cubestorcli list`; may succeed only once per connection) |
| `NBD_OPT_INFO` | Returns export size, transmission flags, and block sizes; client may still send `GO` afterward |
| `NBD_OPT_GO` | Selects export and enters transmission; unknown names return `NBD_REP_ERR_UNKNOWN` |
| `NBD_OPT_STRUCTURED_REPLY` | Enables structured replies (may succeed only once per connection) |
| `NBD_OPT_LIST_META_CONTEXT` | Advertises `base:allocation` |
| `NBD_OPT_SET_META_CONTEXT` | Selects `base:allocation` (requires structured replies first) |

Block sizes advertised by `INFO`: minimum `512`, preferred = volume `block_size`, maximum = `u32::MAX`.

Unknown options return `NBD_REP_ERR_UNSUP`. `LIST` with a payload or truncated `GO` returns the corresponding option error.

## Transmission flags

Read-only volumes set `NBD_FLAG_READ_ONLY`. Writable volumes advertise capabilities reported by the session:

- `NBD_FLAG_HAS_FLAGS`
- `NBD_FLAG_CAN_MULTI_CONN` (when permitted by the backend)
- `NBD_FLAG_SEND_FLUSH`
- `NBD_FLAG_SEND_FUA`
- `NBD_FLAG_SEND_WRITE_ZEROES`
- `NBD_FLAG_SEND_FAST_ZERO`
- `NBD_FLAG_SEND_DF` (only after structured replies are negotiated)

`attach` opens multiple TCP connections per `/dev/nbdN` according to `[frontend] io-queues` (default 4, static range `1..=128`, overridable with `--io-queues`, capped at runtime to `min(online CPUs, threads)`) and passes all socket fds to the kernel via `NBD_ATTR_SOCKETS`. When a server does not advertise `NBD_FLAG_CAN_MULTI_CONN`, default attaches fall back to 1 connection (explicit `--io-queues > 1` fails).

## Supported commands

| Command | Behavior |
| --- | --- |
| `NBD_CMD_READ` | Simple reply or structured `NBD_REPLY_TYPE_OFFSET_DATA`. `DF` requires one contiguous chunk and negotiated structured replies |
| `NBD_CMD_WRITE` | Write data; supports `FUA` |
| `NBD_CMD_DISC` | Disconnect with no reply |
| `NBD_CMD_FLUSH` | Offset and length must both be `0`; advertised on writable exports only |
| `NBD_CMD_WRITE_ZEROES` | Supports `FUA`, `NO_HOLE`, `FAST_ZERO`. Unaligned `FAST_ZERO` returns unsupported |
| `NBD_CMD_BLOCK_STATUS` | Valid only after `base:allocation` is selected; `REQ_ONE` returns a single extent |

`base:allocation` distinguishes allocated data from ranges that read as zero (both explicit zeroes and unallocated holes report zero).

## Unsupported commands and flags

| Item | Result |
| --- | --- |
| `NBD_CMD_CACHE` | `NBD_ENOTSUP` |
| `NBD_CMD_TRIM` | Not implemented; physical blocks are not deallocated or unmapped |
| `RESIZE` and extensions | Not implemented |
| Unknown command or flag | `EINVAL` |
| `FUA` on an export not advertising FUA | Rejected |
| `NO_HOLE` outside `WRITE_ZEROES` | Rejected |
| `DF` outside `READ` or without structured replies | Rejected |
| `REQ_ONE` outside `BLOCK_STATUS` | Rejected |
| Read past export end | Rejected |
| Write past export end | `ENOSPC` |
| Write or `WRITE_ZEROES` on a read-only export | `EPERM` |
| Non-loopback listen address | Rejected during config validation |

Structured replies report errors using standard NBD structured error chunks; simple replies use 32-bit errno-style NBD error codes.

## `--run` environment variables

Available to the child command:

| Variable | Value |
| --- | --- |
| `CUBESTOR_FRONTEND` | `nbd` |
| `nbd_addr` | Bound IP |
| `nbd_port` | Actual bound port (kernel-assigned when `--listen 127.0.0.1:0`) |
| `uri` | `nbd://IP:PORT` |
