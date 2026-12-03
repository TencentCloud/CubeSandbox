# Train a template or snapshot private-page profile

A sandbox restored from a template initially shares file-backed memory. Its first writes copy pages into private memory. Training observes which pages are repeatedly copied, so the VMM can prepare them during later restores. Untrained templates continue to use lazy copies.

## Train a template

Use a ready template on an otherwise idle test deployment, with Python 3.8 or later and a runtime and kernel supported by the collector. The one-click installation configures the worker; on a compute-only node it needs a CubeAPI endpoint and a client key accepted by that deployment. See [one-click configuration](../../deploy/one-click/env.example).

```bash
cubemastercli cubebox train --source-id "$TEMPLATE_ID" --json
```

Alternatively, pass `--train` to `cubemastercli cubebox template create` or `template create-from-image`. The CLI waits for readiness before starting training. The response includes the source ID or build job ID and the training status.

The worker runs 20 restores at concurrency one. The sample sandboxes run on the same node as the collector. The worker selects pages written by at least 16 of the 20 sandboxes, up to 4096 host pages. It checks the source memory file, runtime identity, captured samples and cleanup before enabling the profile. Training requires root access to perf and the supported kernel probes. Do not run a performance measurement during capture.

`TRAINED` means the new profile was enabled. `REUSED` means a matching validated profile was enabled again. For `BUSY`, wait until the node is idle. For `FAILED`, inspect the warning and use `--retry` after resolving the cause. The result identifies the training directory and manifest for successful runs.

For new captures, use the worker and Linux `cube-bench` from the same build.
Each sandbox contributes faults through the instant its own Create response
headers return to the client. The training report records that instant on the
same monotonic clock as perf. The collector keeps recording through cleanup
to verify all events, including faults after Create. Existing profiles and
older capture archives retain their original whole-benchmark selection window.
An explicit training request for such a source collects a fresh profile.

## Train a snapshot

```bash
cubemastercli cubebox snapshot create --sandbox-id "$SANDBOX_ID" --train --json
cubemastercli cubebox train --source-id "$SNAPSHOT_ID" --json
```

The first command starts training after the new snapshot is ready. The second trains an existing snapshot. The worker checks the origin template recorded in the catalog and reads the vCPU configuration from the snapshot. During capture, the originating sandbox can continue running or exit. The worker checks its process identity, samples the new training sandboxes and cleans up only their IDs. An unrelated running sandbox makes training return `BUSY`.

## Inspect and verify

```bash
# Show the low-level capture plan.
python3 scripts/source-training/train.py

# Run the offline training and cube-bench tests.
make cubebench-test
```

The manifest binds the selected pages to the source and runtime. Profile addresses use 4096-byte units; training and restore must agree on the host page size. The collector supports 4, 16 and 64 KiB host pages and requires kernel-specific probe verification. On x86 it also requires `bpftool` and kernel BTF. The low-level capture command writes its output to the directory selected by `--out`. The worker publishes validated output for subsequent restores.
