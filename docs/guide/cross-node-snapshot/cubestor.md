# Cubestor service configuration

Cubestor is a cross-node storage backend built for sandboxes. Its layered design balances runtime performance against storage capacity by splitting I/O into two tiers:

- **Local read/write tier (`local`)**: lives on the host's local data disk and serves all sandbox runtime writes and hot reads, keeping I/O performance close to a local disk.
- **Shared baseline tier (`share`)**: provides cross-node sharing of templates and snapshots through JuiceFS, backed by remote shared storage.
  > Cubestor supports many kinds of storage backends, including filesystems, object storage, and block storage. C ABI `.so` plugins or gRPC let you plug in other filesystems as well as non-filesystem shared storage.

::: warning Preview
The Cubestor cross-node storage solution is in preview. Configuration options, deployment scripts, and plugin interfaces may still change in later releases. The built-in Redis and MinIO on the control node are only suitable for quick trials; switch to high-availability metadata engines and object storage in production.
:::

**Note** that if you plan to use Cubestor, read the [configuration](#configuration) section carefully after installation so you can tune the storage settings for your hardware.

> - For the design, see [Cubestor cross-node storage architecture](/architecture/cubestor-storage).

## Prerequisites

- Kernel requirements:
  - the `nvme` module or the `nbd` module is required;
  - every node's kernel must support FUSE.
- Network requirements: every node must be able to reach the same metadata engine and storage service.

Use the following script to quickly verify the kernel:

```bash
# Before installation, run it inside the one-click package directory
sudo ./scripts/cubestor/check.sh dep

# After installation, run it from the node
sudo /usr/local/services/cubetoolbox/scripts/cubestor/check.sh dep
```

## One-click installation

The one-click installer does not enable Cubestor by default. You must enable it manually.

**Configure the control node first, then operate on the compute nodes.**

You can edit the one-click package's `.env` before installation, or edit the global configuration file after installation:

```bash
# Before installation
cp env.example .env
vim .env

# Or edit the global configuration after installation
vim /usr/local/services/cubetoolbox/.one-click.env
```

### Initialize the control node

By default, Cube uses Redis on the control node as the JuiceFS metadata engine and MinIO on the control node as the object store.

> The built-in Redis / MinIO are intended only for quick trials. For production, follow [Replacing the metadata engine / object store](#replacing-the-metadata-engine-object-store) below to connect an external, highly available metadata engine and object store.

1. Set `ONE_CLICK_ENABLE_CUBESTOR=1` in the control node's configuration file:

```bash
ONE_CLICK_ENABLE_CUBESTOR=1
```

2. Initialize the Cubestor-dedicated JuiceFS volume on the control node (**only once for the whole cluster**):

> Initialization uses Redis and MinIO on the control node as the metadata engine and object store by default.
>
> For production use, follow [Replacing the metadata engine / object store](#replacing-the-metadata-engine-object-store) before running `init.sh`.

```bash
sudo /usr/local/services/cubetoolbox/scripts/cubestor/init.sh
```

3. Mount the shared directory and start `cubestord` on the control node:

```bash
sudo /usr/local/services/cubetoolbox/scripts/cubestor/mount.sh
```

### Initialize compute nodes

1. Edit each compute node's `/usr/local/services/cubetoolbox/.one-click.env` and set `ONE_CLICK_ENABLE_CUBESTOR=1`:

```bash
ONE_CLICK_ENABLE_CUBESTOR=1
```

2. Mount and start the service on every compute node:

```bash
sudo /usr/local/services/cubetoolbox/scripts/cubestor/mount.sh
```

### Node check and verification

Run the check script on the control node:

```bash
sudo /usr/local/services/cubetoolbox/scripts/cubestor/check.sh
```

The output should look like the following, showing that every node mounted the JuiceFS volume successfully:

```bash
# sudo /usr/local/services/cubetoolbox/scripts/cubestor/check.sh
JuiceFS volume
  Name:           cubestor
  Storage:        s3
  Bucket:         http://<control-node-ip>:9000/cubestor
  Active clients: 3
  Used space:     8.6 TiB

Active client sessions
  SID  CLIENT HOST   REPORTED ADDRESSES  MOUNT PATH                            MOUNT TIME
  ---  ------------  ------------------  ------------------------------------  ------------------------------
  49   ed85d68ceee4  172.17.0.2          /data/cubelet/storage/cubestor/share  2026-12-02T05:15:36.66075283Z
  47   b556a2193863  172.17.0.3          /data/cubelet/storage/cubestor/share  2026-12-02T05:15:23.404114799Z
  48   714102171f00  172.17.0.2          /data/cubelet/storage/cubestor/share  2026-12-02T05:15:30.324340875Z
```

Once the check passes, pass `--backend cubestor` when creating a template to use the Cubestor backend:

```bash{7}
cubemastercli tpl create-from-image \
  --image cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
  --writable-layer-size 1G \
  --expose-port 49999 \
  --expose-port 49983 \
  --probe 49999 \
  --backend cubestor
```

### Replacing the metadata engine / object store

#### Using an external metadata engine

> The Redis instance Cube ships is only suitable for quick trials. In production, prefer a highly available Redis cluster or a metadata engine JuiceFS supports such as PostgreSQL / TiKV.

**The control node and all compute nodes must be configured with the same `CUBE_CUBESTOR_META_URL` and `CUBE_CUBESTOR_META_PASSWORD`.**

```bash
CUBE_CUBESTOR_META_URL="mysql://user:@(10.0.0.20:3306)/cubestor"
CUBE_CUBESTOR_META_PASSWORD="<password>"
```

> To migrate existing metadata, see JuiceFS's official [metadata backup and restore documentation](https://juicefs.com/docs/community/backup_and_restore/).

#### Using an external object store

Object store parameters are used only when `init.sh` formats the volume, so you only need to change the control node's configuration; compute nodes do not need changes.

```bash
# Empty volume
CUBE_CUBESTOR_META_URL="redis://<redis-host>:6381/0"
CUBE_CUBESTOR_META_PASSWORD="<redis-password>"

# Tencent Cloud COS as an example
CUBE_CUBESTOR_STORAGE="cos"
CUBE_CUBESTOR_BUCKET="https://<bucket>-<appid>.cos.<region>.myqcloud.com"
CUBE_CUBESTOR_ACCESS_KEY="<COS-SecretId>"
CUBE_CUBESTOR_SECRET_KEY="<COS-SecretKey>"
```

Then run `init.sh` (control node only) and `mount.sh` (all nodes) following [Initialize the control node](#initialize-the-control-node) and [Initialize compute nodes](#initialize-compute-nodes).

> Hot-switching existing data from object store A to object store B is not supported; decide on the target object store when you initialize the cluster.

## Kubernetes deployment

First follow [Kubernetes Helm install](/guide/kubernetes/install) to install Helm and bootstrap your Kubernetes cluster. When enabled, the chart deploys a dedicated metadata Redis (skipped if an external metadata URL is set), a one-time format Job, and a `cube-cubestor` workload on each compute node (see [Kubernetes architecture](/guide/kubernetes/architecture) for architectural details).

### Installing and enabling

```bash
cp deploy/kubernetes/chart/runtime-values.example.yaml runtime-values.yaml
```

Cubestor is off by default. Enable it in `runtime-values.yaml`:

```yaml
cubeCubestor:
  enabled: true
```

Run the Helm install/upgrade command from [Helm install](/guide/kubernetes/install#_5-helm-install) (add `-f deploy/kubernetes/chart/values-cn.yaml` for TCR CN mirrors or `-f deploy/kubernetes/chart/values-tke.yaml` on Tencent Cloud TKE):

```bash
helm upgrade --install cube ./deploy/kubernetes/chart \
  -n cube-system \
  --create-namespace \
  -f runtime-values.yaml \
  --wait \
  --timeout 90m
```

When enabling or disabling Cubestor on an **existing** release, drain all running sandboxes on compute nodes first, use an unfiltered `nodeRollout`, and temporarily set `lifecycleChangeAck: true`:

```yaml
cubeCubestor:
  enabled: true
  lifecycleChangeAck: true
```

After the first `helm upgrade` succeeds, set `lifecycleChangeAck` back to `false` (or remove it) and run the same `helm upgrade` once more to clear the one-time acknowledgement without restarting workloads.

### Verifying the Kubernetes deployment

1. Check the format Job, metadata Redis, and per-node `cube-cubestor` / `cube-node` StatefulSets and Pods:

```bash
kubectl get job,statefulset,pod -n cube-system \
  -l 'app.kubernetes.io/component in (cube-cubestor-format,cube-cubestor-redis,cube-cubestor,cube-node)'
```

2. Verify the JuiceFS shared mount and `cubestord` control socket from both `cube-cubestor` and `cube-node`:

```bash
# Check from cube-cubestor
kubectl exec -n cube-system <cube-cubestor-pod> -c cubestord -- \
  sh -ec 'findmnt -T /data/cubelet/storage/cubestor/share && test -S /run/cubestor/cubestord.ctl'

# Check from cube-node (cubelet)
kubectl exec -n cube-system <cube-node-pod> -c cubelet -- \
  sh -ec 'findmnt -T /data/cubelet/storage/cubestor/share && cubestorcli -c /etc/cubestor/cubestor.conf devices'
```

Both `findmnt` checks must report `fuse.juicefs`. Then create a template with `--backend cubestor`:

```bash
kubectl exec -n cube-system deploy/cube-cubemastercli -- sh -lc '
  cubemastercli --address "$CUBEMASTERCLI_ADDRESS" --port "$CUBEMASTERCLI_PORT" \
    tpl create-from-image \
    --image cube-sandbox-int.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
    --writable-layer-size 1G \
    --expose-port 49999 \
    --expose-port 49983 \
    --probe 49999 \
    --backend cubestor
'
```

### Replacing the metadata engine / object store (Kubernetes)

By default the chart creates a dedicated `cube-cubestor-redis` StatefulSet and uses the `cubestor` bucket in chart-managed MinIO. In production, switch either or both to external highly available services.

#### External object store

```bash
kubectl -n cube-system create secret generic cube-cubestor-object \
  --from-literal=access-key='<access-key>' \
  --from-literal=secret-key='<secret-key>'
```

```yaml
cubeCubestor:
  enabled: true
  storage:
    type: s3
    bucket: https://<bucket>-<appid>.cos.<region>.myqcloud.com/cubestor
    existingSecret: cube-cubestor-object
```

#### External metadata engine

```bash
kubectl -n cube-system create secret generic cube-cubestor-meta \
  --from-literal=meta-password='<meta-password>'
```

```yaml
cubeCubestor:
  enabled: true
  metadata:
    url: redis://redis.example.com:6379/0
    existingSecret: cube-cubestor-meta
    secretRevision: initial # bump after rotating the Secret to roll cube-cubestor
```

> If `cubeJuiceFS` and `cubeCubestor` are both enabled, keep their `metadata.url` (or Redis DB index) and host paths separate; they must not share the same JuiceFS volume.

### Key Kubernetes Helm values

| Helm value | Default | Description |
| --- | --- | --- |
| `cubeCubestor.enabled` | `false` | Enable the Cubestor cross-node backend |
| `cubeCubestor.lifecycleChangeAck` | `false` | One-time acknowledgement after draining compute nodes when toggling Cubestor on an existing release |
| `cubeCubestor.volumeName` | `cubestor` | Dedicated JuiceFS volume name for Cubestor |
| `cubeCubestor.localDir` | `/data/cubelet/storage/cubestor/local` | Local XFS tier directory (must be under `hostPaths.dataCubelet`) |
| `cubeCubestor.shareDir` | `/data/cubelet/storage/cubestor/share` | Shared JuiceFS mount point (must be under `hostPaths.dataCubelet`) |
| `cubeCubestor.cacheDir` / `cacheSizeMB` | `/data/cubelet/cubestor-jfs-cache` / `102400` | Cubestor-dedicated JuiceFS read cache directory and limit (MiB) |
| `cubeCubestor.localQuota` / `localQuotaProjectID` | `"1024G"` / `4242` | XFS project quota on `localDir` (requires `prjquota` mount option; `"0"` disables) |
| `cubeCubestor.frontend.type` / `port` | `nvme` / `4420` (`10809` for `nbd`) | Local block frontend and host loopback port; use a distinct port when `cubeS3lvol` is also enabled |
| `cubeCubestor.daemon.reclaimLowMB` / `reclaimHighMB` | `10240` / `102400` | Local-tier free-space reclaim low/high watermarks (MiB) |
| `cubeCubestor.daemon.syncIops` / `syncBandwidth` | `""` (unlimited) | Throttle template/snapshot uploads to the shared tier (e.g. `"200M"`) |
| `images.cubestord` | `cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cubestord` | `cubestord` + `cubestorcli` image (`values-cn.yaml` rewrites to TCR CN) |

> Rolling `images.cubestord` or `cubeCubestor.*` daemon settings follows `nodeRollout` (including canary node filters); the Operator automatically waits for pending Cubestor pause snapshot uploads before replacing `cube-cubestor` Pods. See [Kubernetes upgrade](/guide/kubernetes/upgrade).

Production notes:

- **Open-file limit.** `cubestord` and the JuiceFS client in the same Pod inherit the container runtime's `RLIMIT_NOFILE`; a Pod spec cannot raise it. On dense nodes set the containerd/kubelet default nofile to at least `524288`, or a full node fails new overlay opens with `EMFILE`.
- **Metadata password.** Changing `cubeCubestor.metadata.password` rolls the dedicated Redis immediately. Do it in a maintenance window after draining compute nodes. A `cube-cubestor` Pod that is still uploading a pause snapshot will otherwise fail authentication and stall the `pause-resume` rollout.
- **Frontend.** Keep the default `frontend.type: nvme` in production. `nvme-tcp` reconnects after `cubestord` restarts; `nbd` does not, so every live block device on the node drops when the process exits.

### Kubernetes troubleshooting

- **Format Job fails on initial install**: fix metadata/object-store credentials, delete the failed Job, and re-run `helm upgrade`:
  ```bash
  kubectl -n cube-system delete job -l app.kubernetes.io/component=cube-cubestor-format
  ```
- **Do not delete the chart-created metadata Secret (`<release>-cubestor-meta`)**: Helm preserves the generated Redis password via `lookup`; deleting it causes a new password to be generated while Redis keeps the old one.
- **`prepare-cubestor` fails on kernel module or XFS check**: ensure compute nodes have the `nvme-tcp` (or `nbd`) kernel module and `hostPaths.dataCubelet` (default `/data/cubelet`) is backed by XFS.

## Configuration

All Cubestor settings live in `/usr/local/services/cubetoolbox/.one-click.env`; restart the `cubestor` and `cubelet` services to apply changes:

```bash
sudo systemctl restart cube-sandbox-cubestor cube-sandbox-cubelet
```

There are many `CUBE_CUBESTOR_*` parameters, but most of them need no change. Focus on the following key settings.

### Storage space management

| Variable | Default | Description |
|---|---|---|
| `CUBE_CUBESTOR_LOCAL_DIR` | `/data/cubelet/storage/cubestor/local` | Local read/write tier directory |
| `CUBE_CUBESTOR_SHARE_DIR` | `/data/cubelet/storage/cubestor/share` | Shared tier JuiceFS mount point |
| `CUBE_CUBESTOR_CACHE_DIR` | `/data/cubelet/cubestor-jfs-cache` | Cubestor-dedicated JuiceFS read cache directory |
| `CUBE_CUBESTOR_CACHE_SIZE_MB` | `102400` (100 GiB) | Read cache size limit |

Cubestor uses three storage directories:

```bash
/data/cubelet/storage/cubestor/
├── local/                    # local writable tier
│   └── tpl-xxx-rootfs/memory # template baseline (rootfs/memory)
├── share/                    # shared tier JuiceFS mount point
│   └── tpl-xxx-rootfs/memory # volume image baseline (rootfs/memory)

/data/cubelet/cubestor-jfs-cache/  # Cubestor-dedicated JuiceFS read cache
│   └── chunk
```

- `local` is the local read/write tier and acts as the local cache for remote storage.
- `share` is a JuiceFS mount backed by remote storage; it does not store data itself.
- `cubestor-jfs-cache` is the JuiceFS read cache directory, limited to 100 GiB by default.

The **`local` directory determines sandbox runtime performance**: all writes and hot reads during sandbox runtime happen there. **Placing `local` on a large, high-performance XFS data disk is strongly recommended.**

> The default 100 GiB read cache size is a **limit, not a reservation**; the cache grows on demand. If less than 100 GiB is available, the mount still succeeds and the cache only grows to the space actually available.

### Local disk reclaim policy

The `local` directory caches remote storage locally, so it accumulates files as sandboxes are used and must be reclaimed periodically.

By default the `local` directory quota is 1024G. Once its free space drops below 10G, reclaim starts; when free space recovers to 100G, reclaim stops.

| Variable | Default | Description |
|---|---|---|
| `CUBE_CUBESTOR_LOCAL_QUOTA` | `1024G` | Hard limit for the local tier (XFS directory quota) |
| `CUBE_CUBESTOR_RECLAIM_LOW` | `10G` | Lower **free-space** watermark; level-2 reclaim starts here |
| `CUBE_CUBESTOR_RECLAIM_HIGH` | `100G` | Upper **free-space** watermark; reclaim stops here |
| `CUBE_CUBESTOR_RECLAIM_INTERVAL` | `60` | Scan interval of the daemon's reclaim thread (seconds, must be `> 0`) |

> The local directory quota relies on XFS features (`xfs_quota`) and requires the filesystem to be mounted with `prjquota`.
>
> ```bash
> findmnt -T /data/cubelet/storage/cubestor/local -o TARGET,SOURCE,FSTYPE,OPTIONS
> ```

> If the relevant resources remain in use after reclaim starts and free space cannot reach the `CUBE_CUBESTOR_RECLAIM_HIGH` watermark, this reclaim round stops and the next round tries again.

### Other configuration parameters

| Variable | Default | Description |
|---|---|---|
| `CUBE_CUBESTOR_FRONTEND` | `nvme` | Frontend type for the local tier; `nvme` or `nbd` |
| `CUBE_CUBESTOR_NBDS_MAX` | `1000` | Maximum number of `/dev/nbdN` devices in NBD mode (applied when the `nbd` kernel module is first loaded) |
| `CUBE_CUBESTOR_SYNC_IOPS` / `CUBE_CUBESTOR_SYNC_BANDWIDTH` | unlimited | Caps IOPS and bandwidth when uploading templates and snapshots (e.g. `200M`) |
| `CUBE_CUBESTOR_MAX_OPEN_FILES` | unset (inherits `524288`) | fd soft limit for `cubestord` and its JuiceFS child processes; can be raised to the kernel limit |
| `CUBE_CUBESTOR_COMMAND_TIMEOUT_MS` | `30000` (30s) | Timeout for Cubelet's `cubestorcli` calls (metadata commands) |
| `CUBE_CUBESTOR_SYNC_TIMEOUT_MS` | `300000` (5min) | Timeout for uploading data to the shared tier |

> Cubestor provides two frontend modes: `nvme` and `nbd`. `nvme` is the default and recommended mode because it supports automatic reconnection after a `cubestord` crash and has no device count limit.
>
> NBD mode requires configuring `CUBE_CUBESTOR_NBDS_MAX` to cap the number of `/dev/nbdN` devices.

## Node changes

### Adding a node

1. Install and join the new Cube compute node through the normal flow.
2. Set `ONE_CLICK_ENABLE_CUBESTOR=1` in the new node's `.one-click.env`.
3. If you changed metadata or backend storage settings, sync the same `CUBE_CUBESTOR_*` parameters used by the cluster.
4. Run the following on the new node:

```bash
sudo /usr/local/services/cubetoolbox/scripts/cubestor/mount.sh
```

> New nodes only need `mount.sh`. **Do not run `init.sh` again.**

### Upgrading Cubestor

Running `./install.sh --mode=upgrade` (or `./install-compute.sh --mode=upgrade`) upgrades `cubestorcli`, regenerates `cubestor.conf`, and restarts `cube-sandbox-cubestor.service` with the updated `cubestord` container image when Cubestor is enabled.

- **NVMe frontend (`nvme`, default)**: safe for online upgrades. The Linux `nvme-tcp` driver automatically reconnects active block devices after `cubestord` restarts, so running sandboxes do not need to be evacuated.
- **NBD frontend (`nbd`)**: restarting `cubestord` drops active NBD connections and disrupts live sandboxes. Always [isolate the node](/guide/node-operations) and drain/evacuate all running sandboxes before upgrading.

### Disabling / removing a node

First [isolate the node](/guide/node-operations) and drain all Cubestor sandboxes on it, then run on the node being decommissioned:

```bash
sudo /usr/local/services/cubetoolbox/scripts/cubestor/mount.sh unmount
```

This turns off Cubelet's Cubestor switch, restarts Cubelet, and stops `cube-sandbox-cubestor.service`. It **does not delete existing data** in the local or shared tier. After confirming the node is drained, run `cubeopscli node delete <node-id>` on the control node.

## Troubleshooting

### The service fails to start

Start with systemd and the container/process logs:

```bash
journalctl -u cube-sandbox-cubestor.service -n 200 --no-pager
tail -n 100 /data/log/cubestor/cubestord.log
docker logs cube-sandbox-cubestord
docker logs cube-sandbox-cubestor-jfs
docker logs cube-sandbox-cubestor-redis
```

Common causes:

- **`modprobe nvme-tcp` / `modprobe nbd` fails**: the host kernel lacks the `nvme-tcp` or `nbd` module.
- **`Cubestor requires JuiceFS writeback disabled`**: `CUBE_CUBESTOR_MOUNT_OPTS` accidentally enables `--writeback`; it must stay `--writeback=false`.
- **JuiceFS mount fails**: check `/dev/fuse`, the Docker service state, and whether `CUBE_CUBESTOR_META_URL` / `CUBE_CUBESTOR_META_PASSWORD` / object store credentials match on every node.
- **`... is not a JuiceFS mount`**: `CUBE_CUBESTOR_SHARE_DIR` exists but is occupied or the mount point was shadowed; run `mount.sh unmount` and retry.

### Cubelet reports `cubestor storage is not configured`

Confirm that `.one-click.env` sets `ONE_CLICK_ENABLE_CUBESTOR=1`, then run `mount.sh` again or restart Cubelet (`cubelet-start.sh` syncs the `[cow.cubestor]` configuration from `.one-click.env` on every start):

```bash
sudo systemctl restart cube-sandbox-cubelet.service
```

### Attaching a block device reports no available `/dev/nbdN` (NBD mode)

In NBD mode, check current usage and the kernel `nbds_max` limit:

```bash
cat /sys/module/nbd/parameters/nbds_max
cubestorcli --config /usr/local/services/cubetoolbox/Cubelet/config/cubestor.conf devices
```

If stale zombie NBD bindings remain, clean up idle devices with the script:

```bash
sudo /usr/local/services/cubetoolbox/scripts/systemd/cubestor-mount.sh cleanup-stale-nbd
```

If concurrency genuinely exceeds the default 1000-device limit, raise `CUBE_CUBESTOR_NBDS_MAX` in `.one-click.env`, then reload the `nbd` module and restart the service.

### `remote_status` stays `inprogress` for a long time

After a snapshot or pause is created, Cubelet runs `cubestorcli sync` in the background to merge local deltas into the shared tier; `remote_status` becomes `ready` only afterwards. Check:

- `cubestor publish` errors in the source node's Cubelet log;
- the shared tier mount state (`findmnt /data/cubelet/storage/cubestor/share`) and object store bandwidth/connectivity;
- whether `CUBE_CUBESTOR_SYNC_BANDWIDTH` / `CUBE_CUBESTOR_SYNC_IOPS` throttling is set too low.

### The remote template/snapshot is only 2 MiB

The local overlay was never published: `cubestorcli sync` did not complete successfully at commit or close. Check `remote_status` and the `cubestor publish` result in the Cubelet log, and compare the shared tier image size with the local one.

### Sandbox writes fail with `EDQUOT` / `No space left on device` while the disk still has space

The local tier hit its directory quota; the disk is not full. Locate and fix it:

```bash
# Show quota usage and limit (the project ID is in the next command's output)
sudo xfs_quota -x -c 'report -p -h -b' "$(findmnt -rn -T /data/cubelet/storage/cubestor/local -o TARGET)"
sudo xfs_io -c stat /data/cubelet/storage/cubestor/local | grep projid
```

- Usage close to the hard limit: raise `CUBE_CUBESTOR_LOCAL_QUOTA` and restart `cube-sandbox-cubestor.service`, or run `cubestorcli reclaim --level 2` to free local space.
- No `Local quota` shown / project ID is `0`: the filesystem is not mounted with `prjquota`; update `fstab` as described in [Local disk reclaim policy](#local-disk-reclaim-policy) and remount.
- To remove the limit temporarily: set `CUBE_CUBESTOR_LOCAL_QUOTA=0` and restart the service (existing quota entries stay but are no longer adjusted; to remove them completely use `xfs_quota -x -c 'limit -p bhard=0 4242' "$(findmnt -rn -T /data/cubelet/storage/cubestor/local -o TARGET)"`).
