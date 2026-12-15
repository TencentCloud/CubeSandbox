# Layered EROFS Template Rootfs

Templates can be built as **layered EROFS** instead of one ext4 image per template: each image layer is converted once, stored once and downloaded once per node, and templates built on the same base image share it on the wire and on disk. How it works is described in [Layered EROFS architecture](../architecture/layered-erofs-rootfs.md). This page covers turning it on, node requirements, settings, troubleshooting, upgrades and limitations.

- **Off by default.** New templates are built as ext4 until you set `CUBE_ROOTFS_FORMAT=erofs`.
- **`x86_64` only.** arm64 nodes and PVM guest kernels have not been verified yet and do not run EROFS templates.
- **Only new builds change.** Existing ext4 templates, replicas and paused sandboxes are not converted and keep working.

## Requirements

### Control plane

| Requirement | Why | How to check |
| --- | --- | --- |
| Artifact object store: `CUBE_ARTIFACT_STORE_BACKEND=s3` with complete `CUBE_S3_*` (endpoint, bucket, access key, secret key), or `CUBE_ARTIFACT_STORE_BACKEND=fs` | Layer blobs are stored as objects shared by many templates | Without one, CubeMaster logs `CUBE_ROOTFS_FORMAT=erofs needs an artifact object store` and builds ext4 |
| CubeTemplateCenter of this release, with `mkfs.erofs` from erofs-utils **1.9.4** | Conversion is pinned to one erofs-utils version so the same layer always gives the same bytes | The one-click package and the TC image ship it (`CubeTemplateCenter/bin/mkfs.erofs`). TC logs `layered EROFS builds available` at startup, or `layered EROFS builds are unavailable: <reason>` |
| Image source `native` (default) or `dockerless` | The image must be read layer by layer | The `docker` image source builds ext4 and logs `cannot be read layer by layer; building ext4` |
| At least one node with the erofs capability in the template's scope | EROFS templates only run on capable nodes | Otherwise the build is rejected: `no node in scope reports cubelet-rootfs-formats=erofs` |

### Nodes

A node runs EROFS templates only when Cubelet reports the capability `cubelet-rootfs-formats=ext4,erofs`. It does when all of the following hold; otherwise it reports `ext4` and keeps running ext4 templates as before.

| Requirement | Details |
| --- | --- |
| Cubelet of this release | Older Cubelets report nothing and are treated as ext4-only. |
| `x86_64` | arm64 is not verified. An operator who verified it can set `CUBELET_EROFS_ALLOW_ARM64=true`. |
| A verified guest kernel | The guest must mount EROFS with DAX. Built in: the bare-metal `x86_64` kernel of `kernel-release-261012-1` (OpenCloudOS `6.6.119-49.6`, vmlinux `sha256:665d550c5eedb5652259156501032a82f8a7b2d52cfbbfc506cce5dda9f64bdf`), the kernel CubeSandbox v0.9.0 ships. The PVM guest kernel is not verified, so nodes with `CUBE_PVM_ENABLE=1` report `ext4`. See [Guest kernels](#guest-kernels). |
| Template image directory on a filesystem with reflink | Cubelet composes each template's disk from the shared blobs with reflink. The directory is `images.image_base_path` in the Cubelet config, `/usr/local/services/cubetoolbox/cubebox_os_image` by default, which is often on the system disk rather than on `/data/cubelet`. XFS needs `reflink=1` (the `mkfs.xfs` default since xfsprogs 5.1); `xfs_info <mount point>` shows it. The one-click installer prints whether the directory supports reflink and never stops the install for it. |
| Disk space in the template image directory | Shared blobs and composite images live there. Composite images share the blobs' data blocks, so a template that adds one layer to a base the node already has costs about that layer. |

## Enable it

1. Upgrade every component first, in the order under [Upgrade and rollback](#upgrade-and-rollback). With the switch off, the upgraded cluster behaves like the previous release.
2. Check that the nodes report the capability (next section).
3. Turn the switch on for CubeMaster:
   - **one-click:** add `CUBE_ROOTFS_FORMAT=erofs` to the `.env` of the control node and rerun `./install.sh --mode=upgrade`, or set it in `/usr/local/services/cubetoolbox/.one-click.env` and run `systemctl restart cube-sandbox-cubemaster`.
   - **Helm:** `--set controlPlane.artifactStore.rootfsFormat=erofs`.
   - **Other deployments:** set `CUBE_ROOTFS_FORMAT=erofs` in the environment of every CubeMaster replica.
4. Build a template. Its artifact row has `rootfs_format = 'erofs'` in `t_cube_rootfs_artifact`, and its `ext4_sha256` starts with `erofs-layout-sha256:`.

### Check the node capability

- **WebUI:** open the node, section **Component Versions**: `cubelet-rootfs-formats` is `ext4,erofs` on a capable node. The cluster-wide version matrix leaves this entry out because it is a capability, not a component version.
- **Cubelet log:** each time the capability changes Cubelet logs one of
  - `layered EROFS templates are supported on this node, reporting cubelet-rootfs-formats=ext4,erofs`
  - `layered EROFS templates are not supported on this node, reporting cubelet-rootfs-formats=ext4: <reason>`, where the reason names the architecture, the guest kernel, or the template image directory.

The capability is checked at registration and on every heartbeat (the reflink check at most once a minute), so fixing a node does not need a Cubelet restart, except for the `CUBELET_EROFS_*` settings, which Cubelet reads once per process.

## Settings

All settings are optional except the switch itself.

| Variable | Component | Default | Meaning |
| --- | --- | --- | --- |
| `CUBE_ROOTFS_FORMAT` | CubeMaster | `ext4` | `erofs` builds new templates as layered EROFS. Anything else, or an artifact store that is not an object store, builds ext4. Only affects builds submitted after the change. |
| `CUBE_MASTER_ROOTFS_BLOB_GC_GRACE` | CubeMaster | `24h` | How long a layer blob no template uses waits before it is deleted. A build that needs it within that time takes it back. |
| `CUBE_MASTER_ARTIFACT_DIRECT_DOWNLOAD_DISABLED` | CubeMaster **and** CubeTemplateCenter | `false` | `true` keeps every artifact download on CubeMaster. For EROFS, TC reads it to decide whether layer downloads redirect to S3 (`307`) or stream through it, so **set the same value on both**. one-click loads one env file for both; with Helm, put it in `global.env`. |
| `CUBE_TEMPLATE_CENTER_MKFS_EROFS` | CubeTemplateCenter | bundled `mkfs.erofs`, else `PATH` | Path of `mkfs.erofs`. Any version other than erofs-utils 1.9.4 disables EROFS builds. |
| `CUBE_TEMPLATE_CENTER_EROFS_LAYER_CONCURRENCY` | CubeTemplateCenter | `8` | Layers one build downloads, converts and uploads at once. |
| `CUBE_TEMPLATE_CENTER_EROFS_BLOB_CACHE_DIR` | CubeTemplateCenter | `erofs-blob-cache` under the TC work directory | Local cache of layer blobs kept across builds, so a reused layer is not fetched again. |
| `CUBE_TEMPLATE_CENTER_EROFS_BLOB_CACHE_MAX_DISK_RATIO` | CubeTemplateCenter | `0.8` | The cache gives space back when its disk is fuller than this fraction. `0` disables the cache. |
| `CUBE_TEMPLATE_CENTER_EROFS_BLOB_LEASE` | CubeTemplateCenter | `6h` | How long a build holds the stored layers it reuses (CubeMaster caps it at 24h). Renewed before the build reports BUILT. |
| `CUBE_TEMPLATE_CENTER_EROFS_DELETING_BLOB_POLL` | CubeTemplateCenter | `10s` | How often a build asks again for a layer the blob GC is deleting. |
| `CUBE_TEMPLATE_CENTER_EROFS_DELETING_BLOB_WAIT` | CubeTemplateCenter | `10m` | How long a build waits for such a layer before failing; build again later. |
| `CUBELET_EROFS_EXTRA_KERNEL_DIGESTS` | Cubelet | empty | Further verified guest kernels, comma separated `sha256:<64 hex>` digests of their `vmlinux`, added to the built-in list. Malformed entries are logged and ignored. Read at start. |
| `CUBELET_EROFS_ALLOW_ARM64` | Cubelet | `false` | `true` lets an arm64 node report erofs (its guest kernel must still be verified). Read at start. |
| `CUBELET_EROFS_PREPARE_STALL_TIMEOUT` | Cubelet | `15s` | How long preparing an EROFS rootfs may go without progress before Cubelet gives up with `RootfsUnavailable` and CubeMaster tries another node. Fetching the manifest, receiving download bytes, and decompressing and writing an object all count as progress, so a download that keeps receiving data is never cut short. Go duration; `0` turns it off, leaving only the per-object retry limit. Read once per Cubelet process. See the note on the default below. |

**The default of `CUBELET_EROFS_PREPARE_STALL_TIMEOUT`** is sized for sandbox create, which has a 30-second budget: a node that cannot prepare the rootfs gives up early enough for CubeMaster to try another node within it. Distribution, replica builds and background resumes have longer budgets but use the same window, so when CubeTemplateCenter or the object store answers slowly (for example, more than 15 seconds to the first byte), their preparation fails early too. If that happens, raise the value; the cost is that a create hitting a slow failure takes longer to move to another node.

The `CUBELET_EROFS_*` settings must reach the Cubelet process itself: `.one-click.env` (or `.env` before install) on one-click nodes, `cubeNode.env` with Helm, or the Cubelet service environment.

## Guest kernels

A sandbox of an EROFS template boots the guest kernel its template is bound to (see [Component multi-version](./component-multiversion.md)), and that kernel must mount EROFS with DAX. Cubelet therefore checks kernels by the sha256 of their `vmlinux`:

- **Capability:** a node reports erofs when its active kernel is verified, **or** its component inventory holds a verified kernel.
- **Each sandbox:** at create, the kernel the template is bound to must be verified. A template snapshot (template build, replica backfill) always boots the node's active kernel, so that one must be verified. A refusal is `RootfsUnavailable` with a message naming the kernel, and CubeMaster tries another node.

The digest of a kernel is `sha256:` followed by `sha256sum` of its `vmlinux`; for the toolbox kernel it is also in `cube-kernel-scf/version.json` (`digest_sha256`).

**The capability means "can run EROFS sandboxes", not "can build EROFS templates".** When you move a node to a guest kernel that is not in the list, the node keeps reporting erofs as long as its inventory still holds the old verified kernel, so existing EROFS templates bound to that kernel keep running there. But building a new EROFS template, or backfilling a replica, boots the new active kernel and fails on that node, and the template shows `PartiallyReady` until the new kernel is verified. So:

1. Verify that the new kernel mounts EROFS with DAX in the guest.
2. Add its digest to `CUBELET_EROFS_EXTRA_KERNEL_DIGESTS` on every node and restart Cubelet.
3. Then roll out the kernel.

## Troubleshooting

| Symptom | Likely cause | What to do |
| --- | --- | --- |
| New templates are still ext4 | Switch not on every CubeMaster replica, or CubeMaster not restarted; artifact store is not an object store; `docker` image source | Check the CubeMaster log for `CUBE_ROOTFS_FORMAT=erofs needs an artifact object store` and the TC log for `building ext4`. |
| Template creation fails with `no node in scope reports cubelet-rootfs-formats=erofs` | No capable node in the template's scope | [Check the node capability](#check-the-node-capability). |
| Build fails with `layered EROFS builds are unavailable` or `mkfs.erofs` errors | TC has no erofs-utils 1.9.4 | Use the TC image or package of this release, or point `CUBE_TEMPLATE_CENTER_MKFS_EROFS` at erofs-utils 1.9.4. |
| Build fails with `layered EROFS cannot inject into this image safely` | The image's trust store or another injected path is a link that leaves those paths | See [Known limitations](#known-limitations). |
| Build fails with `the blob GC is deleting rootfs blob ...; build the template again` | A layer was being deleted and did not finish within `CUBE_TEMPLATE_CENTER_EROFS_DELETING_BLOB_WAIT` | Build again later. |
| Template stays `PartiallyReady` on some nodes, Cubelet logs `layered EROFS rootfs needs a guest kernel verified for EROFS with DAX` | The node's active kernel is not verified | See [Guest kernels](#guest-kernels). |
| Create, resume, evacuation or restart fails with error code `130570` (`RootfsUnavailable`) | Every node tried could not prepare the rootfs (download, disk space, digest check, kernel). CubeMaster already moved to other nodes before returning it; CubeAPI passes the code through unmapped. | Search the Cubelet logs of the nodes tried for `prepare EROFS rootfs`. Check that the nodes reach CubeMaster, that CubeMaster and TC reach the object store, and the free space of the template image directory. |
| Resume fails with `PreConditionFailed`, Cubelet logs `snapshot rootfs check failed` | The node's composite image does not match the manifest digest the snapshot recorded | A memory snapshot only restores on the same rootfs, and another node cannot help. This should not happen in normal operation; collect the Cubelet log and the artifact ID. |
| Downloads are slow or go through CubeMaster although S3 is reachable | Direct download disabled, or the node cannot use the presigned URL and falls back | Check `CUBE_MASTER_ARTIFACT_DIRECT_DOWNLOAD_DISABLED` on CubeMaster and TC. |

Log keywords:

| Component | Keyword |
| --- | --- |
| CubeMaster | `CUBE_ROOTFS_FORMAT=erofs`, `cubelet-rootfs-formats`, `erofs rootfs artifact`, `rootfs blob gc` |
| CubeTemplateCenter | `layered EROFS builds`, `layered EROFS cannot inject`, `building ext4` |
| Cubelet | `layered EROFS templates are`, `prepare EROFS rootfs`, `EROFS blob reclaim`, `snapshot rootfs check failed`, `guest kernel verified for EROFS` |

## Upgrade and rollback

### Upgrade order

| Step | Component | Why |
| --- | --- | --- |
| 1 | Database | New tables and columns. Migrations are additive and run when the first upgraded CubeTemplateCenter or CubeMaster starts (unless `CUBE_AUTO_MIGRATION=false`); components of the previous release keep working on the migrated schema. |
| 2 | Cubelet on every node | Nodes must be able to prepare EROFS images and report the capability before any EROFS template exists. |
| 3 | CubeTemplateCenter | An older TC builds ext4 even when asked for erofs; CubeMaster then records ext4. |
| 4 | CubeMaster | |
| 5 | `CUBE_ROOTFS_FORMAT=erofs` | Last, after the nodes report the capability. |

A one-click upgrade replaces everything at once with the switch off, which is equivalent.

While the switch is off, mixed versions behave like the previous release. A rolling upgrade of CubeMaster is safe: a pause record written by an older replica lacks the pinned rootfs artifact, and an upgraded replica fills it in within one GC pass (at most 10 minutes).

### After EROFS templates exist

- **Do not downgrade Cubelet** (or CubeTemplateCenter and CubeMaster) to a release without layered EROFS. An older Cubelet cannot prepare or boot EROFS templates and does not check the manifest digest of snapshots.
- **Turning the switch off** (`CUBE_ROOTFS_FORMAT=ext4`) only affects builds submitted afterwards. Existing EROFS templates keep running and keep being distributed to capable nodes. On one-click, set `CUBE_ROOTFS_FORMAT=ext4` explicitly: removing the line from `.env` keeps the previous value on upgrade.
- **Redo keeps the format a template was submitted with.** A redo of an EROFS template still builds EROFS after the switch is off. To move a template back to ext4, create it again while the switch is off.

### Changes that apply with the switch off

These come with the upgrade whether or not layered EROFS is used:

- Pause records pin the rootfs artifact, so a paused sandbox can still resume after its template was rebuilt or deleted. Artifacts may therefore stay longer.
- If a node cannot prepare the rootfs (for example an ext4 download fails), create, resume, evacuation and cross-node restart move to another node instead of failing (`130570` once all attempts failed).
- Resumes that take longer than one request continue in the background; see [client-visible changes](#client-visible-changes).

## Known limitations

- **Images whose injected paths are links leaving them.** A build injects `envd` and the egress CA certificates into the image. If the trust store (for example `/etc/ssl/certs` or `/etc/pki`) or another injected path is a symbolic link pointing outside those paths, as in Nix-based and some openSUSE images, the EROFS build fails with `layered EROFS cannot inject into this image safely`. Change the image so these paths are regular files and directories, or links that stay inside them.
- **`dockerless` image source copies the whole image on every build.** It runs a full `skopeo copy` even when every layer is already stored; only the conversion is skipped. Prefer the default `native` source.
- **A TC crash in the middle of a build leaves uploaded objects unrecorded.** The blob GC only knows recorded objects, so those objects stay in the store. ext4 builds have the same gap.
- **Metadata of a refused cross-node resume stays on the node.** When the target node refuses an S3-backed cross-node resume at the kernel check, the sandbox metadata it already imported stays on that node, as with other early resume failures.
- **EROFS templates cannot be migrated** with template migration; it fails with `the rootfs format of this template's artifact does not support migration`.
- **arm64 and PVM are not verified.** Those nodes report `ext4` unless an operator opts in (`CUBELET_EROFS_ALLOW_ARM64`, `CUBELET_EROFS_EXTRA_KERNEL_DIGESTS`) after verifying the guest kernel.
- **Capability is "can run", not "can build".** See [Guest kernels](#guest-kernels).

## Client-visible changes

- **Long resumes.** About 110 seconds after CubeAPI received a resume, it stops waiting while the resume continues on the server: `connect` answers `503` with `Retry-After: 2`, and the deprecated `POST /sandboxes/<id>/resume` answers `202` with `"state": "resuming"`. The CubeSandbox Go, Python and Node SDKs retry automatically. Details and how to tell success: [Sandbox lifecycle](./lifecycle.md); E2B SDK behaviour: [E2B compatibility](./e2b-compatibility.md).
- **`130570` (`RootfsUnavailable`)** can reach clients when no node could prepare the rootfs; CubeAPI does not map it to a dedicated HTTP status.
- Sandbox contents, the SDK and the API are otherwise unchanged.
