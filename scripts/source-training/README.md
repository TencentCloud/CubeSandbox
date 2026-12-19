# Train a template or snapshot private-page profile

A sandbox restored from a template initially shares file-backed memory. Its first writes copy pages into private memory. Training observes which pages are repeatedly copied, so the VMM can prepare them during later restores. Untrained templates continue to use lazy copies.

## Train a template

Use a ready template on an otherwise idle test deployment, with Python 3.8 or later and a runtime and kernel supported by the collector. The one-click installation configures the worker; on a compute-only node it needs a CubeAPI endpoint and a client key accepted by that deployment. See [one-click configuration](../../deploy/one-click/env.example).

```bash
cubemastercli cubebox train --source-id "$TEMPLATE_ID" --json
```

Alternatively, pass `--train` to `cubemastercli cubebox template create` or `template create-from-image`. The CLI waits for readiness before starting training. The response includes the source ID or build job ID and the training status.

The worker runs 20 serial restores. In-VMM Pagemap is the default collector.
Cubelet requests the sample before each successful Create returns, and the VMM scans
its own memory mapping. The worker selects pages present in at least 16 samples, up to
4096 host pages, and verifies the source, runtime identity, samples and cleanup
before enabling the profile. Sampling runs during training only.

`TRAINED` means the new profile was enabled. `REUSED` means a matching validated
profile was enabled again. For `BUSY`, wait until the node is idle. For `FAILED`,
inspect the warning and use `--retry` after resolving the cause.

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

The manifest binds the selected pages to the source and runtime. Profile addresses use 4096-byte units; training and restore must agree on the host page size. The collector supports 4, 16 and 64 KiB host pages with matching VMM and worker builds. The optional `--collector perf` diagnostic requires kernel-specific probe verification and uses BTF on x86. The low-level capture command writes its output to the directory selected by `--out`. The worker publishes validated output for subsequent restores.

### Compare in-VMM pagemap with the perf collector

For a dedicated training deployment, set `CUBE_COW_TRAINING_PAGEMAP=1` in the
Cubelet service and in the environment inherited by the CubeShim processes
(typically the containerd service). Use a fresh private file-backed template
restore, disable its write-prefault profile, and keep KSM off. Run a
20-Create capture with `train.py --collector perf` and retain the CubeShim and Cubelet logs for that run.
Then run:

```sh
python3 scripts/source-training/compare_pagemap.py OUT/summary.json shim.log cubelet.log
```

Cubelet requests the sample immediately before returning a successful Create.
The VMM reads its own pagemap for the restored guest RAM. The comparer pairs
samples by sandbox ID, uses the same host-page-to-4-KiB-GFN conversion as the
perf collector, and reports per-Create overlap and overlap between the two
16/20 profiles. Incomplete logs and samples with swap are rejected. The VMM
scan and Cubelet RPC timings are reported separately. The comparison is
read-only and publishes no profile.

The perf cutoff is the Create client return. The VMM samples earlier, across a
scan interval while vCPUs are still running. Consequently, overlap measures
agreement between two observables with slightly different boundaries. For
end-to-end latency, use separate matched runs with neither collector, pagemap
only, and perf only. The paired capture is for page overlap.
