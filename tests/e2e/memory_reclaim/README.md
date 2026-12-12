# Free Page Reporting E2E

This node-local test validates that a sandbox created through CubeAPI returns Guest-free pages to the host while it remains running. It repeats the same high/low memory cycle after Cube pause/resume, which exercises snapshot restore.

The runner must execute on the selected Cubelet node because it reads the VMM process RSS from `/proc/<pid>/status`. It resolves the process from `vmm.pid` when that file is available, verifies that the PID belongs to the requested sandbox, then falls back to the CubeShim command line for runtimes that remove the containerd task-state directory after startup. Pinning the sandbox with `--node` prevents a host RSS sample from being associated with a sandbox running elsewhere.

```bash
CUBE_API_URL=http://127.0.0.1:3000 \
CUBE_E2E_IMAGE=registry.example.com/sandbox-code:tag \
CUBE_E2E_NODE=node-name \
tests/e2e/memory_reclaim/free_page_reporting.sh
```

Using `--image` builds a temporary 2 GiB template with the currently deployed components, then deletes it after the test. The runner tracks the template as soon as the create response returns, including build failure and timeout paths. This is the preferred default-wiring check: a legacy template keeps the device topology saved by its older snapshot and therefore does not gain a balloon when restored.

To validate the upgrade path for an old template, redo that template with the upgraded components before running this test, then pass its ID with `--template`. Redo is an explicit test prerequisite and is intentionally not performed by the E2E runner.

The default workload allocates and touches 1,536 MiB. The test waits for the Guest workload's ready marker before sampling the peak, so the complete mapping has been touched before release. It checks for at least a 1,024 MiB rise, then waits for released RSS to return within 384 MiB of the pre-workload baseline without enforcing a fixed reclamation latency. The result records the actual reclaimed amount for both cold boot and pause/resume.

Use `--runtime-state-root` when the Cubelet containerd task-state directory differs from the standard `/data/cubelet/state` or `/data/cubelet/root` layouts. The script destroys its sandbox by default and waits for the API resource, shim process, and task-state directory to disappear. Cleanup failures make the E2E fail; `--keep-resources` is only intended for debugging.

## Guest Kernel Cmdline Append E2E

`cmdline_append.sh` verifies `cube.vm.kernel.cmdline.append` end-to-end: it builds a temporary template with DAMON/page_reporting parameters via CubeMaster's API (since CubeAPI `/templates` does not expose container annotations), creates a sandbox from that template via the SDK, and asserts that `/proc/cmdline` in the guest contains the injected parameters plus the auto-filled `damon_reclaim.monitor_region_start/end` pair. The annotation omits the region, so CubeShim derives it from the template RAM at build time.

In `enforce` mode, run this test on an all-in-one test host with `CUBE_CONTROL_PLANE_TOKEN` set for the test process. Do not copy the control-plane token to a compute-only node.

```bash
CUBE_MASTER_URL=http://127.0.0.1:8089 \
CUBE_API_URL=http://127.0.0.1:3000 \
CUBE_E2E_IMAGE=registry.example.com/sandbox-code:tag \
CUBE_E2E_NODE=node-name \
tests/e2e/memory_reclaim/cmdline_append.sh
```

- `--expected-memory-mib` (default `2048`): guest RAM in MiB for the temporary template and the sandbox restored from it. This script targets `amd64` and accounts for the 3–4 GiB PCI hole when computing the expected `damon_reclaim.monitor_region_end` (for example, `2048` MiB expects `2147483648` and `4096` MiB expects `5368709120`).
- `--expect-kernel {none,default,damon}`: optionally checks the guest kernel build — `damon` requires `/sys/module/damon_reclaim/parameters/enabled` to be `Y` (requires a DAMON-enabled guest kernel), while `default` expects it to be absent (for the stock quickstart guest kernel).
