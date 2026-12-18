# Rate limiting

Limits use token buckets: requests wait for tokens instead of being dropped. **0** means unlimited. Bandwidth accepts `K` / `M` / `G` / `T` suffixes (powers of 1024).

There are four limit scopes:

| Scope | Config section | Keys | What it limits |
| --- | --- | --- | --- |
| Volume | `[frontend]` | `vol-read-iops` / `vol-read-bandwidth` / `vol-write-iops` / `vol-write-bandwidth` | **Each open volume** has its own buckets, so one volume cannot saturate the host alone |
| Local storage | `[backend]` | `local-read-iops` / `local-read-bandwidth` / `local-write-iops` / `local-write-bandwidth` | Aggregate traffic to the **local layer** in this process (overlay `local-dir`, or local-backend `--dir`) |
| Shared storage | `[backend]` (overlay only) | `shared-read-iops` / `shared-read-bandwidth` / `shared-write-iops` / `shared-write-bandwidth` | Aggregate traffic to the **shared baseline** in this process. Invalid on the local backend |
| Publish | `[cli]` | `sync-iops` / `sync-bandwidth` | Only `cubestorcli sync` copies; CLI `--iops` / `--bandwidth` override the file |

Read and write are counted separately. On the write side, flush counts as **one write IOPS** and does not consume bandwidth tokens. For `sync`, one coalesced copy range counts as one `sync-iops` operation; bytes follow the copied length for `sync-bandwidth`.

Device-path limits (`vol-*`, `local-*`, `shared-*`) are enforced by the daemon and can be overridden by same-named command-line flags. `sync-*` applies only to CLI publish (default 0). Cap publish separately so a bulk sync does not crowd out nodes that still read the baseline.

A rate-limited request on NBD/NVMe stalls that connection until a timer wakes it; on ublk, the worker defers the request onto its local timer heap without sleeping. In all cases, other volumes keep running.

Example (overlay):

```ini
[frontend]
type = nvme
listen = 127.0.0.1:4420
vol-read-iops = 8000
vol-write-iops = 4000
vol-write-bandwidth = 200M

[backend]
type = overlay
local-dir = /var/lib/cubestor/local
shared-dir = /var/lib/cubestor/shared
local-write-bandwidth = 800M
shared-read-bandwidth = 400M
shared-write-bandwidth = 200M

[cli]
sync-iops = 1000
sync-bandwidth = 100M
```

Defaults and section placement are listed in [configuration](../operations/configuration.md).
