# Creating Templates from OCI Images

This guide explains how to create, monitor, and delete a template from a standard OCI container image.

Before you begin, consider reading [Templates Overview](../templates.md) to understand the related concepts, including OCI images, template snapshots, ports, probes, and `envd`.

## Prerequisites

- `cubemastercli` installed and able to connect to CubeMaster
- The OCI image must be accessible from the CubeMaster nodes (public registry
  or authenticated private registry)

> Plain HTTP registries (without TLS) must use an `http://` prefix, for example `http://harbor.internal:5000/ns/app:tag`. Without the prefix, CubeMaster uses HTTPS by default, except for localhost and RFC1918 addresses.

## Step 1 — Select an OCI Image

`create-from-image` accepts an OCI image that has already been built and published. This guide uses the CubeSandbox base image, which includes `envd`:

```text
ghcr.io/tencentcloud/cubesandbox-base:latest
```

The image runs `envd` on port `49983` by default, so `GET /health` can be used directly as the template probe.

For custom template images and guidance on integrating other existing images with CubeSandbox, see [Custom Template Images](./bring-your-own-image.md).

## Step 2 — Create the Template from the Image

Use the `tpl create-from-image` sub-command to kick off the build job:

```bash
cubemastercli tpl create-from-image \
  --image     ghcr.io/tencentcloud/cubesandbox-base:latest \
  --writable-layer-size 1G \
  --expose-port 49983 \
  --probe 49983 \
  --probe-path /health
```

> Pass `--backend jfs` to store the template (and every sandbox / snapshot derived from it) on the cluster-shared JuiceFS CoW backend (Preview). That is required for [cross-node Pause / Resume / FromSnap](../cross-node-snapshot/requirements.md). Omit the flag to keep the default single-node `xfs` path.

Template creation can expose multiple ports, use a custom probe path, and pass environment variables:

```bash
cubemastercli tpl create-from-image \
  --image     cube-sandbox-int.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
  --writable-layer-size 1G \
  --expose-port 49999 \
  --expose-port 49983 \
  --probe      49999 \
  --probe-path /health \
  --env        MY_ENV=production
```

`--user` sets the container user for the template build and for sandboxes created from that template. The value is `uid`, `uid:gid`, `username`, or `username:gid`. The group must be a number. Omit `--user` to keep the default root user.

```bash
cubemastercli tpl create-from-image \
  --image     ghcr.io/tencentcloud/cubesandbox-base:latest \
  --writable-layer-size 1G \
  --user      1000:1000
```

The same field on `POST /templates` is `user`. The template build stays privileged so the guest can set up its devices; only the container process user changes.

`--host` adds `/etc/hosts` entries for every sandbox created from the template. Repeat it to add names. Commas share one address, and IPv6 addresses use brackets — quote them so the shell keeps the brackets (unquoted `[...]` is a glob pattern in zsh and fails with `no matches found`). `POST /templates` sends the same list as `hosts`: `[{"ip":"10.0.0.8","hostnames":["registry.internal"]}]`. Cubelet writes the file when the sandbox starts. The names are not stored in the rootfs, and they do not change `template_spec_fingerprint`. Names may not contain spaces, tabs, `:`, `#` or control characters; those would change how `/etc/hosts` is parsed.

```bash
cubemastercli tpl create-from-image \
  --image     ghcr.io/tencentcloud/cubesandbox-base:latest \
  --writable-layer-size 1G \
  --host      registry.internal:10.0.0.8 \
  --host      'git.internal:[2001:db8::1]'
```

::: warning `/etc/hosts` names are not domain `allow_out` entries
Names from `--host` / `hosts` resolve inside the sandbox and never leave as DNS queries. CubeVS learns domain `allow_out` entries, port-scoped domain entries, and L7 `rules` `host` / `sni` targets only from outbound DNS A answers, so listing one of these names in `allow_out` does not allow traffic to it.

Allow the address itself: an IPv4 address, a CIDR, or a port-scoped IP such as `10.0.0.8:443:tcp`. While `allow_internet_access` stays on, the built-in internal CIDRs (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, and the others listed under [network policy](../network-policy.md#configuration-syntax)) stay denied until that IP is named in `allow_out`.
:::

::: details Advanced: Custom Guest Kernel Parameters (`--kernel-cmdline-append`)

If you need to tune guest memory reclaim behavior for a template, pass `--kernel-cmdline-append` (repeatable, `module.param` or `module.param=value`). Currently only `page_reporting.*` and `damon_reclaim.*` parameters are accepted; parameters are baked into the template snapshot at build time and inherited by sandboxes created from it.

```bash
cubemastercli tpl create-from-image \
  --image     ghcr.io/tencentcloud/cubesandbox-base:latest \
  --writable-layer-size 1G \
  --kernel-cmdline-append page_reporting.page_reporting_order=6
```

For full configuration examples, DAMON monitor region behavior, and caveats with dynamic memory resize, see [Sandbox Memory Optimization & Reclaim](../memory-reclaim.md).

:::

### Configure container lifecycle hooks

Use the optional `lifecycle` field in the CubeAPI `POST /templates` request to run commands when a sandbox starts or is gracefully deleted. You can configure either hook or both. In each `exec.command` array, the first element is an executable available in the image and the remaining elements are its arguments. The command runs as the container user.

```json
{
  "image": "registry.example.com/my-app:latest",
  "writableLayerSize": "1G",
  "lifecycle": {
    "postStart": {
      "exec": { "command": ["/usr/local/bin/init-workspace"] }
    },
    "preStop": {
      "exec": { "command": ["/usr/local/bin/flush-workspace"] }
    }
  }
}
```

Commands run directly, without an implicit shell. The executable (`command[0]`) must be non-blank and have no leading or trailing whitespace; other arguments are preserved as supplied. To use shell features such as `&&`, pipes, redirection, or environment variable expansion, invoke a shell explicitly. For example, if the image includes `/bin/sh`, a `postStart` hook can use:

```json
{
  "postStart": {
    "exec": {
      "command": ["/bin/sh", "-c", "mkdir -p /tmp/workspace-cache && echo ready > /tmp/workspace-ready"]
    }
  }
}
```

- `postStart` runs in each new sandbox, including one created from a template snapshot, before it becomes ready. All containers in that sandbox share a 10-second hook execution budget; container startup time does not consume it. A nonzero exit status or a timeout causes sandbox creation to fail and starts cleanup.
- `preStop` runs during graceful deletion while the guest can still execute commands. The hook and the wait for the main process to exit after `SIGTERM` share up to 5 seconds. The legacy HTTP `Poststop` hook runs before `SIGTERM`, and its duration can consume the remaining termination grace. A shorter deletion deadline can reduce that time. Cubelet logs hook failures and timeouts and continues deletion. A deletion retry skips a hook that has already been attempted. Timed-out hook processes receive a separate bounded cleanup attempt.

The hooks are skipped during template snapshot builds and when an existing sandbox is paused, resumed, or restarted.

The separate sandbox-level `lifecycle` object accepted by `POST /sandboxes` controls idle behavior through `onTimeout` and `autoResume`. It is distinct from the template container lifecycle hooks accepted by `POST /templates`.

## Step 3 — Monitor Progress

There are two ways to follow the build job.

### Watch (blocking, recommended)

`tpl watch` polls the job in a loop and exits only when the job reaches a
terminal state (`READY` or `FAILED`):

```bash
cubemastercli tpl watch --job-id <job_id>
```

Example output when the job completes:

```
job_id:                   2e71b561-153e-4c08-ac37-5270d94f5f15
template_id:              tpl-748094d2f2374b0a8a37e6ec
attempt_no:               1
artifact_id:              rfs-1e8e07c90e9bb8eff94ecde2
status:                   READY
phase:                    READY
progress:                 100%
distribution:             1/1 ready, 0 failed
template_spec_fingerprint: 1e8e07c90e9bb8eff94ecde20396002c411f6b812612a2a05086b85fe245b858
artifact_status:          READY
artifact_sha256:          5d413bc735062d49d36ef9c0e62cd0c3a915853be5ec0c7fba90e13d9fd33f79
template_status:          READY
```

Key output fields:

| Field | Description |
|-------|-------------|
| `status` / `template_status` | Overall job and template state. `READY` means the template is usable. |
| `phase` | Current pipeline phase, advancing from `PULLING` and `UNPACKING` through `BUILDING_EXT4`, `DISTRIBUTING`, and `CREATING_TEMPLATE` to `READY`. |
| `progress` | Overall job progress across pipeline phases (for example, it stays at `40%` throughout `BUILDING_EXT4`). |
| `build_step` | Active sub-step and intra-step progress during `BUILDING_EXT4` (such as applying layers, creating or checking the ext4 image, or uploading the artifact). Shown only while a step is running and cleared once the build completes. |
| `distribution` | `N/M ready` — how many cluster nodes have received the artifact. |
| `artifact_id` | Stable ID of the built rootfs artifact. |
| `artifact_sha256` | SHA-256 digest of the rootfs artifact for integrity verification. |
| `template_spec_fingerprint` | Key for reusing a built rootfs (`artifact_id`). Determined by the source image digest, `--user`, CubeEgress CA, and injected `envd`; templates differing only in other settings (`--cpu`/`--memory`, `--cmd`/`--arg`, `--env`, `--probe`, `--expose-port`, `--network-type`, `--dns`, `--host`, `--writable-layer-size`, lifecycle hooks, etc.) share the same `artifact_id`. |

> During `BUILDING_EXT4`, building and uploading the rootfs image can take several minutes while overall `progress` remains at `40%`. `tpl watch` displays the active sub-step inline next to `BUILDING_EXT4` (or as `step=...` in non-interactive logs), and `tpl status` prints it as `build_step:` so you can see the build is still making progress.

### Status (single snapshot)

If you only want a one-shot status check without blocking:

```bash
cubemastercli tpl status --job-id <job_id>
```


### Inspect build logs

Use `tpl watch` for phase progress, `tpl status` for failure diagnostics and hints, and `tpl logs -f` for live container output. Add `--node` to select a node by ID or IP.

Use the job ID returned by the build command. The filters are case-sensitive. Set `--component` to `CubeMaster`, `CubeTemplateCenter`, `Cubelet` or `container`, and `--level` to `info`, `warn` or `error`.

```bash
cubemastercli tpl logs --job-id <job_id> -f
cubemastercli tpl logs --job-id <job_id> --node <node_id_or_ip> --component container --level error
```

If a build fails or only some replicas are ready (`PARTIALLY_READY`), the final `tpl watch` summary, `tpl status` and `tpl build-status --build-id <build_id>` show available diagnostics. These can include the failing step, node, timeout budget and recent stderr lines. For example, a bad interpreter containing `^M` usually means the entrypoint script needs LF line endings. Check the script in the image before increasing the timeout.

`GET /templates/{templateID}/builds/{buildID}/logs` returns structured `events`, formatted `lines`, `nextCursor`, `hasMore` and `availability`. Pass `nextCursor` as `since` for the next page. Use the same filters across pages. The default page size is 100 and the maximum is 500. Use `follow=1` for server-sent events. Each `build` event carries one page. After draining available pages, the stream polls every two seconds. It closes after two minutes or when the last terminal page arrives. To continue following a running build, reconnect with the last `nextCursor` as `since`.

```python
from cubesandbox import Template

diagnostics = Template.get_build_status(template_id, build_id).diagnostics
if diagnostics:
    print(diagnostics)

page = Template.get_build_logs(template_id, build_id, component="container")
while True:
    for line in page["lines"]:
        print(line)
    for event in page.get("live", []):
        print(event["message"])
    if not page["hasMore"]:
        break
    page = Template.get_build_logs(
        template_id, build_id, component="container", since=page["nextCursor"]
    )
```

`page["lines"]` contains persisted log lines, including failure output once the build finishes. During a build, `page["live"]` contains the current snapshot when available. Replace the previous snapshot on each poll. Only persisted `events` advance the cursor. Their timestamps describe when Master recorded the result, not when the container wrote each line.

Cubelet reads only output written during this attempt, up to 8 KiB and 16 lines per stream, with a 512-byte limit per line. It masks values of credential-like environment variables at any length and other environment values of at least 8 bytes, except absolute paths and numbers. It also filters common credential and private key patterns. Avoid printing secrets. A query covers at most 16 active nodes. Use `node` to select a specific node.

Master stores failure tails for up to 16 replicas in the existing job result. They expire with that record. Successful builds keep no permanent container output. Check `availability` for truncated, rotated, empty or unavailable output. Older Cubelets can still build and report `unsupported` for the log query.

## Step 4 — Use the Template

Once `template_status: READY`, reference the `template_id` when creating
sandboxes via the E2B SDK:

```bash
export CUBE_TEMPLATE_ID=tpl-748094d2f2374b0a8a37e6ec
python CubeAPI/examples/create.py
```


## Querying Templates

### List all templates

```bash
cubemastercli tpl list
```

Output:

```
TEMPLATE_ID                  INSTANCE_TYPE   STATUS   CREATED_AT             IMAGE_INFO
tpl-748094d2f2374b0a8a37e6ec cubebox         READY    2026-04-02T08:10:30Z   docker.io/library/nginx:latest@sha256:abcd...
tpl-4ff5adc5eea44c14b1c8dbb3 cubebox         READY    2026-04-01T17:42:11Z   docker.io/library/python:3.11
```

`CREATED_AT` is returned in UTC RFC3339 format. `IMAGE_INFO` shows image reference
and digest when available (`image@sha256:...`), and falls back to the image
reference when digest is unavailable.

Use wide output when you need `VERSION` and `LAST_ERROR`:

```bash
cubemastercli tpl list -o wide
```

Add `--json` to get the full JSON payload for scripting:

```bash
cubemastercli tpl list --json | jq '.data[].template_id'
```

### Inspect a single template

```bash
cubemastercli tpl info tpl-748094d2f2374b0a8a37e6ec
```

The template ID can be passed as a positional argument (docker/kubectl style) or with `--template-id`; both forms are equivalent.

Add `--json` for machine-readable output:

```bash
cubemastercli tpl info tpl-748094d2f2374b0a8a37e6ec --json
```

Add `--include-request` when you want to inspect the template create configuration. The returned `create_request` omits download credentials, image tokens, and inject secrets. See [Template Inspection and Request Preview](../template-inspection-and-preview.md).

```bash
cubemastercli tpl info tpl-748094d2f2374b0a8a37e6ec --json --include-request
```

If you want to preview the effective sandbox payload after template resolution, use:

```bash
cubemastercli tpl render --template-id tpl-748094d2f2374b0a8a37e6ec --json
```

For a user-oriented walkthrough of what each output means and how to preview the effective request, see [Template Inspection and Request Preview](../template-inspection-and-preview.md).

## Step 5 — (Optional) Migrate Legacy Local Artifacts

Most newly created `from-image` templates already build through the current TC data plane, so you usually do **not** need to run `tpl merge` for them. The typical migration case is older templates whose rootfs artifacts still live on CubeMaster local disk, and the cluster later enables `s3Backed=true` so those historical artifacts need to be moved into S3-backed storage.

Keep the wording consistent in operations docs: **`tpl merge` solves historical artifact storage convergence, while `tpl redo` solves node-side redistribution / rebuild when needed.** If the same maintenance window needs both storage migration and node repopulation, run them in this order:

```bash
cubemastercli tpl merge tpl-748094d2f2374b0a8a37e6ec
cubemastercli tpl redo --template-id tpl-748094d2f2374b0a8a37e6ec
```

> ⚠️ In default co-located / shared-PVC deployments, skipping `tpl merge` does not usually break downloads for existing `READY` templates immediately. The real issue is that those historical artifacts have not yet converged from local disk into S3-backed storage. If the local ext4 is already gone, rerunning `tpl merge` cannot recover it; for rebuildable `from-image` templates, `tpl redo` must fall back to rebuild.

## Step 6 — Deleting a Template

```bash
cubemastercli tpl delete tpl-748094d2f2374b0a8a37e6ec

# Delete multiple templates in one command
cubemastercli tpl delete tpl-first tpl-second tpl-third

# Clear stuck build work before deleting
cubemastercli tpl delete --force tpl-748094d2f2374b0a8a37e6ec
```

When multiple template IDs are provided, the CLI attempts every deletion even if one fails, then returns a combined error for the failed templates.

`--force` clears a stuck build job or definition build so deletion can proceed. It does **not** override the in-use check: the backend rejects deletion, even with `--force`, while a live sandbox still depends on the template.

On success:

```
template deleted: tpl-748094d2f2374b0a8a37e6ec
```

> ⚠️ A successful delete removes the template metadata and the replicas on every
> reachable node. New sandboxes can no longer be created from the template.

If a template's rootfs artifact is shared with other templates, deleting this
template keeps the artifact until the last template referencing it is deleted.

**Unreachable nodes.** A node CubeMaster has not heard from for more than 15
minutes does not block the delete: it is recorded for later cleanup and the
delete still succeeds, so that node may keep the template's local data for a
while. Once the node returns, CubeMaster finishes the cleanup in the background,
usually within 10 minutes. A node that never returns keeps its pending record.
A node unreachable for less than 15 minutes is still contacted; if that fails,
the delete returns an error and can be retried.

Do not reuse a deleted template ID until its pending cleanup has finished.

To follow pending cleanup, check the CubeMaster logs for these messages:

| Message | Meaning |
|---------|---------|
| `unreachable past grace` | A node was skipped and recorded for later cleanup |
| `orphan replica cleanup still failing` | The node is back but cleanup is still failing |
| `orphan replica cleanup converged` | The template's local data on that node is removed |
| `deferred placement cleanup converged` | The image file on that node is removed |

While `CUBE_MASTER_IMAGE_JOB_RECONCILE_DISABLED` is set on CubeMaster, the
template's local data on returning nodes is not cleaned up; image files still
are.


## Troubleshooting

| Symptom | Likely cause | Fix |
|---------|-------------|-----|
| `phase: PULLING` stuck for a long time | Image pull slow, registry unreachable from cluster nodes, or the TC process was restarted/OOM-killed mid-build | Check network/firewall and the TC logs for a restart; for private registries add `--registry-username` / `--registry-password` |
| Job stays `RUNNING` after a TC restart, or later fails with `image pull stalled` / `build was interrupted at phase ...` | Expected: the stale-job sweep takes ~30–40 minutes (`PULLING`) or ~60–70 minutes (other phases) to mark it `FAILED`; the message is a generic stall hint, not a root cause | Wait for the job to turn `FAILED` and retry, or delete the template with `tpl delete --force` (refused while a JFS/cubestor job is active) |
| Plain HTTP registry pull fails (`server gave HTTP response to HTTPS client`) | Image ref is missing the `http://` prefix | Use `http://harbor.internal:5000/ns/app:tag` |
| `status: FAILED` in `BUILDING_EXT4` | Build error (disk full, Dockerfile issue, etc.) | Re-run `tpl status --job-id <id> --json` and inspect `last_error` |
| Failure or timeout in `CREATING_TEMPLATE` | The entrypoint failed or the readiness probe timed out | Run `tpl status --job-id <id>` for the failing step and hint, then `tpl logs --job-id <id> --node <node_id_or_ip>` to inspect the affected node |
| `distribution: 0/N ready` after READY | Artifact distribution still in progress (normal briefly) | Wait and re-run `tpl info`; if stuck check Cubelet logs on target nodes |
| Sandbox readiness probe keeps failing after startup | The service is not listening on the expected port/path, or the HTTP server started before the service was fully ready | Ensure the HTTP server starts only after the application is fully ready, and verify that `--probe-path` is correct |
