---
aside: false
---

# Layered EROFS Template Rootfs

This page explains how CubeSandbox stores, ships and prepares the read-only root filesystem of a template when the template is built as **layered EROFS** instead of a single ext4 image. To turn the feature on and run it, see the [operations guide](../guide/layered-erofs-rootfs.md).

Layered EROFS is opt-in (`CUBE_ROOTFS_FORMAT=erofs`) and currently runs on **`x86_64` nodes only**. Without the switch every template is built as ext4, exactly as before.

## Overview

With ext4, CubeTemplateCenter (TC) turns each template image into one fully allocated ext4 file, and every node that runs the template downloads and keeps a whole copy. Two templates built on the same base image share nothing, on the wire or on disk.

With layered EROFS:

- **Each image layer becomes one EROFS blob**, converted by TC with a pinned `mkfs.erofs` and stored compressed (zstd) in the artifact object store. A layer used by many templates is converted, stored and downloaded once.
- **A node downloads only the blobs it lacks** and composes the template's read-only disk from them with reflink, so blobs shared by several templates take disk space once.
- **The guest mounts the composed disk as EROFS with DAX**, the same read-only pmem path ext4 uses. The guest, CubeShim and the agent are unchanged.

What does not change: the per-sandbox writable layer, memory snapshots, the pause bundle format, the files a sandbox sees, and the SDK and API.

## Scope: the read-only layer only

```mermaid
flowchart LR
  subgraph Host["Node"]
    direction TB
    os["Template image directory<br/>layer blobs + one composite image per template<br/>(changed: shared across templates)"]
    pool["/data storage pool<br/>per-sandbox writable disk, memory, pause bundles<br/>(unchanged)"]
  end
  subgraph Guest["Sandbox"]
    direction TB
    lower["read-only lower layer"]
    upper["writable upper layer"]
    root["/ seen by the sandbox<br/>(overlayfs)"]
    lower --> root
    upper --> root
  end
  os -->|"read-only pmem, DAX"| lower
  pool -->|"writable disk"| upper
```

| Part | With layered EROFS |
| --- | --- |
| Template rootfs (read-only layer) | Layered EROFS, image layers shared across templates |
| Sandbox writable layer | Unchanged, one per sandbox |
| Memory snapshots and pause bundles | Unchanged format; they now also record the rootfs manifest digest |
| Files seen inside the sandbox (content, mode, owner, times, links, xattrs) | Unchanged |

## Concepts

| Concept | Meaning |
| --- | --- |
| Layer blob | One image layer converted to an EROFS image. Named by converter ID, layer diffID and the blob's sha256, and shared by every template that uses the layer. |
| meta | One per template. The merged directory tree of all layers, pointing into the layer blobs by device and offset. |
| Inject layer | One per template. Holds what TC adds to every template: `envd`, startup files and the egress CA certificates, the same paths an ext4 build writes. |
| Rootfs manifest | Lists the blobs of a template in order, with sha256, size and compressed size of each. Its own digest identifies the template rootfs everywhere: in the artifact row, the node's composite image record and every snapshot catalog. |
| Composite image | The file a node composes from meta, the layers and the inject layer, attached to the VM as one read-only disk. It keeps the historical file name `<artifact id>.ext4`; a record file next to it says it is EROFS. |
| Converter ID | Hash of the erofs-utils version, every `mkfs.erofs` argument and a version of TC's own processing. Any change gives every layer a new object name, so blobs of different converters never mix. |
| Layout digest | `erofs-layout-sha256:<hex>`, computed from the manifest alone (segment roles, offsets, sizes and sha256s). It stands in for the ext4 sha256 in the artifact row. It is not the sha256 of the composite file. |

### Composite image layout

```mermaid
flowchart LR
  meta["meta"] --> l1["layer 1"] --> l2["layer 2"] --> dots["..."] --> ln["layer N"] --> inj["inject layer"] --> pad["padding to 2 MiB"]
```

- Every segment starts on a 4 KiB boundary, matching the offsets in meta.
- Every segment is a reflink of the node's blob file: the composite image shares the blobs' data blocks instead of copying them. This is why the template image directory must be on a filesystem with reflink (XFS with `reflink=1`).
- The composite bytes are fully determined by the manifest. Memory snapshots taken on one node restore on another node only because both compose byte-identical images.

## Components

```mermaid
flowchart LR
  Reg[(Image registry)] -->|"layers not stored yet"| TC[CubeTemplateCenter]
  TC -->|"upload blobs"| OS[(Artifact object store<br/>S3 or fs)]
  TC <-->|"build request /<br/>BUILT with manifest"| M[CubeMaster]
  M <--> DB[(MySQL / PostgreSQL)]
  M -->|"create, distribute,<br/>restore"| CL[Cubelet]
  CL -->|"manifest and objects"| M
  M -->|"forwards"| TC
  OS -. "optional direct download (307)" .-> CL
  CL -->|"composite image, read-only pmem"| VM[MicroVM]
```

| Component | Role |
| --- | --- |
| CubeTemplateCenter | Decides the format a build actually produces, reads the image layer by layer, converts and uploads the layers that are not stored yet, builds meta and the inject layer, and reports the manifest. Serves the manifest and object download endpoints. Deletes objects when CubeMaster asks. |
| CubeMaster | Owns the format switch, records blobs and which blobs make up each artifact, keeps EROFS templates away from nodes without the capability, forwards downloads to TC, and reclaims blobs nothing uses. |
| Cubelet | Reports whether the node can run EROFS templates, prepares composite images on demand, verifies manifest digests before using an image, and removes local blobs no image uses. |
| Object store | The only durable copy of layer blobs, meta and inject layers (`erofs/layers/...`, `erofs/artifacts/...`). |
| Database | Blob rows, artifact composition, and the rootfs artifact each pause record pins. |

## Building a template

```mermaid
sequenceDiagram
  participant M as CubeMaster
  participant TC as CubeTemplateCenter
  participant R as Image registry
  participant S as Object store
  M->>TC: build request (rootfs format)
  TC->>TC: decide the actual format, compute the fingerprint
  TC->>R: read the layer list
  TC->>M: lease the layers already stored
  M-->>TC: available / missing / being deleted
  loop each missing layer (in parallel)
    TC->>R: download, verify diffID
    TC->>TC: convert to EROFS, compress
    TC->>S: upload if not present
  end
  TC->>S: upload meta and inject layer
  TC->>M: BUILT (format, manifest, reused layers)
  M->>M: one transaction: artifact, blobs, composition
```

- **The format of a build is decided at submit.** CubeMaster asks for erofs only when `CUBE_ROOTFS_FORMAT=erofs` and an artifact object store is configured (`CUBE_ARTIFACT_STORE_BACKEND=fs`, or `s3` with complete `CUBE_S3_*`). TC then checks the image source: the `docker` source cannot read an image layer by layer, so it builds ext4 and says why. The reuse fingerprint is computed from the format actually built, so an EROFS fingerprint never points at an ext4 artifact. Fingerprints of ext4 builds are unchanged.
- **Stored layers are reused, not rebuilt.** TC leases the layers CubeMaster already has (6 hours by default, renewed before BUILT) so the blob GC cannot delete them mid-build. Uploads use conditional writes: an object name always maps to the same bytes.
- **A layer the blob GC is deleting is waited for**, never uploaded again: the upload would land on the key the GC is about to delete. TC leases it again every 10 seconds for up to 10 minutes, then fails the build with a hint to retry later.
- **The template becomes usable only after CubeMaster has recorded everything** in one transaction. A failed EROFS build does not fall back to ext4; objects it uploaded are handed to the blob GC.
- **Conversion is deterministic.** The same layer converted by any TC replica, on amd64 or arm64, gives the same bytes and the same manifest digest.

## Distribution and on-demand preparation

A node only needs to reach CubeMaster, the same as with ext4:

1. CubeMaster puts the manifest URL, the manifest digest and the artifact's download token in the image annotations.
2. Cubelet fetches the manifest through CubeMaster, which forwards it to TC, and checks it against the expected digest.
3. Cubelet lists the blobs it does not have, reserves disk space for them, and downloads up to 4 objects at a time through the object endpoint.
   - By default TC streams each object from the object store through CubeMaster.
   - When the store is S3 and `CUBE_MASTER_ARTIFACT_DIRECT_DOWNLOAD_DISABLED` is not `true`, the endpoint answers `307` with a presigned S3 URL valid for 15 minutes. If the node cannot use it, Cubelet asks again through CubeMaster.
   - Throttling, `5xx` and dropped connections are retried with exponential backoff, up to 8 attempts per object.
4. Each blob is decompressed on one thread and its size and sha256 are verified.
5. Cubelet composes the image with reflink, verifies every segment against the manifest, writes the format record and renames the image into place. An interrupted preparation leaves only temporary files, which the next preparation or the local reclaim removes.

Every path that needs a template rootfs on a node goes through this preparation: template distribution and replica backfill, sandbox creation (including shared templates on JuiceFS and Cubestor that land on a node without the image), evacuation, cross-node restart and cross-node resume. If preparation fails on a node, Cubelet answers `RootfsUnavailable` (`130570`) and CubeMaster places the sandbox on the next node.

## Scheduling and node capability

Each Cubelet reports a capability entry in its component versions, `cubelet-rootfs-formats`, with the value `ext4,erofs` or `ext4`. It reports erofs only when all three hold:

- the node is `x86_64` (or `arm64` with `CUBELET_EROFS_ALLOW_ARM64=true`);
- a guest kernel verified for EROFS with DAX is available: the active kernel, or a kernel in the component inventory (see [Component multi-version](../guide/component-multiversion.md));
- a file in the template image directory can be reflinked.

The check runs at registration and on every heartbeat, so a node gains or loses the capability without a restart. The reason erofs is missing is written to the Cubelet log whenever it changes.

CubeMaster applies the capability everywhere it picks nodes for an EROFS template:

- all scheduling paths (create, create from snapshot, cross-node resume, evacuation, cross-node restart) skip nodes without erofs;
- distribution and replica backfill do not target them, so a cluster with a few ext4-only nodes does not leave templates `PartiallyReady` because of them;
- submitting an EROFS build with no capable node in scope fails at once (`no node in scope reports cubelet-rootfs-formats=erofs`) instead of falling back to ext4.

Each sandbox is checked again at create: the kernel the template boots must be verified, otherwise the node refuses with `RootfsUnavailable` and CubeMaster tries another node.

## Pause, snapshots and resume

- **Pause pins the rootfs.** A pause record stores the rootfs artifact the sandbox runs on, and the artifact is not reclaimed while any record still pins it, even after the template is deleted or rebuilt. This applies to ext4 templates too. Records written before the upgrade are filled in by CubeMaster in the background; until the first fill has finished, artifact cleanup treats every artifact as possibly pinned.
- **Snapshots record the manifest digest.** Pause bundles, template replica snapshots and shared-template snapshots record the manifest digest of the rootfs they were taken on. Before restoring, Cubelet compares it with the local composite image and refuses with `PreConditionFailed` on a mismatch: a memory snapshot only restores on byte-identical rootfs, and another node would not have it either.
- **Cross-node resume prepares the rootfs on the target.** The target node composes the image from the manifest pinned at pause time. If that fails, the resume moves on to the next node.
- **Long resumes finish in the background.** Preparing a rootfs on a new node can outlast one API request. The resume then continues on the server while the client retries; see [Sandbox lifecycle](../guide/lifecycle.md) for the responses (`202` for `resume`, `503` + `Retry-After` for `connect`). This applies to ext4 too.

## Reclamation

An artifact is reclaimed only when nothing references it: no template definition or replica, no build in progress, no snapshot, and no pause record that is not deleted. Its blobs then lose that reference. A blob no artifact uses is not deleted at once:

```mermaid
stateDiagram-v2
  [*] --> AVAILABLE: build uploads and records it
  [*] --> DELETE_PENDING: left behind by a failed build
  AVAILABLE --> DELETE_PENDING: last artifact using it is reclaimed
  DELETE_PENDING --> AVAILABLE: a new build leases it within the grace period
  DELETE_PENDING --> DELETING: grace period over (24h), still unused, no lease
  DELETING --> [*]: object and row deleted
  DELETING --> DELETE_PENDING: deleting the object kept failing
```

- The grace period (`CUBE_MASTER_ROOTFS_BLOB_GC_GRACE`, default 24 hours) lets builds and the GC run at the same time: a build that needs a blob during the grace period takes it back.
- Only the CubeMaster replica holding the GC lock deletes blobs, through TC. A failed delete waits 5 minutes, doubling up to 2 hours; after 5 failures the blob goes back to `DELETE_PENDING` and an error is logged.
- meta and inject layers belong to one artifact and follow the same path.
- **On the node**, deleting a composite image triggers a background pass that removes blobs no remaining image uses. Images of running or paused sandboxes are kept, and so are their blobs.

## Data model

| Table | Change | Purpose |
| --- | --- | --- |
| `t_cube_rootfs_artifact` | New `rootfs_format` (default `ext4`), `rootfs_manifest`, `rootfs_manifest_digest` | Tell ext4 and EROFS artifacts apart and serve the manifest |
| `t_cube_rootfs_blob` (new) | One row per stored object: key, sha256, size, compressed size, status, lease, delete attempts | Blob state machine and leases |
| `t_cube_rootfs_artifact_blob` (new) | Artifact, position, role (meta, layer, inject) and blob key | Which blobs make up an artifact |
| `t_cube_pause_snapshot` | New `rootfs_artifact_id` | Pin the rootfs of a paused sandbox |

Migrations ship for MySQL and PostgreSQL. Existing rows stay ext4, and existing pause records are pinned by the background fill described above.

## Related pages

- [Layered EROFS operations guide](../guide/layered-erofs-rootfs.md): enabling, node requirements, settings, troubleshooting, upgrade and rollback, known limitations.
- [Sandbox lifecycle](../guide/lifecycle.md): responses of long resumes.
- [Component multi-version](../guide/component-multiversion.md): kernels a template is bound to.
