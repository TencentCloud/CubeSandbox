# CubeProxy worker CPU affinity

A long-lived SDK connection stays with the nginx worker that accepted it. If that worker is pinned to a busy CPU, other CPUs can be idle while the request waits. CubeProxy lets you choose which CPUs each worker may run on at startup.

## Choose a policy

Set `CUBE_PROXY_WORKER_AFFINITY` in the **CubeProxy container** running the updated `start.sh`. Values are case-sensitive.

| Value | What changes | When to try it |
| --- | --- | --- |
| `auto` (default) | Uses the original `nginx.conf`. The stock `worker_cpu_affinity auto;` binds each worker to one CPU. | Keep the existing behavior or a custom affinity configuration. |
| `off` | Omits the stock affinity directive. Workers inherit the CPU set allowed for the launching process. | A worker frequently waits for CPU time and you want the scheduler to use the whole allowed set. |
| `group` | Gives each worker a group of allowed logical CPUs. | You want a worker to move between CPUs within a limited set. |

An unset or empty value behaves like `auto`. Other values cause startup to fail. None of the policies reserves CPUs or increases a CPU time quota.

## Configure and verify

None of the deployers in this repository passes the variable through, so add it where the environment of the CubeProxy container is defined. A host-side `.env` entry alone has no effect.

```yaml
services:
  cube-proxy:
    environment:
      CUBE_PROXY_WORKER_AFFINITY: "group"
```

- **One-click installation:** add the variable to the `environment` section of the `cube-proxy` service in `/usr/local/services/cubetoolbox/cubeproxy/docker-compose.yaml.template`, then restart the CubeProxy service. `up-cube-proxy.sh` regenerates `docker-compose.yaml` from this template on every start, so changes to the generated file and Compose override files are not picked up. Reapply the change after reinstalling or upgrading, which replaces the template.
- **Helm chart:** add the variable to the `env` list of the proxy container in `templates/proxy.yaml`. The chart has no value for it.

After startup, run this inside the Linux container to inspect the workers. Each line shows a PID and the logical CPUs on which it can run.

```sh
for pid in $(pgrep -f '^nginx: worker process'); do
  printf '%s ' "$pid"
  grep '^Cpus_allowed_list:' "/proc/$pid/status"
done
```

With `off` or `group`, the entrypoint writes `nginx.conf.runtime` beside the original file and starts nginx with that copy. The original file can be mounted read-only. Its directory must be writable. A HUP reload reads the runtime copy. Recreate the container after changing the policy, source configuration or CPU set. To restore the original behavior, remove the variable or set it to `auto` and recreate the container.

## How grouping works

The entrypoint reads `Cpus_allowed_list` from `/proc/self/status`. It partitions the sorted CPU IDs into balanced groups, targeting four CPUs per group and never creating more groups than workers. It then distributes workers across the groups. With five allowed IDs such as `0-1,4,6-7` and five workers, the first three workers share CPUs `0,1,4` and the last two share `6,7`.

| Allowed logical CPUs | Source directive | Workers in group mode | CPUs per group |
| ---: | --- | ---: | ---: |
| 96 | `worker_processes auto;` | 96 | 4 |
| 96 | `worker_processes 12;` | 12 | 8 |

In group mode, `auto` resolves to the number of allowed logical CPUs. This can change the worker count in a restricted container. Explicit worker counts are preserved. Grouping uses CPU numbers and does not track load, SMT siblings or NUMA topology. A whole group can still be busy.

Both opt-in policies expect exactly one stock `worker_cpu_affinity auto;` line. For `group`, put a single `worker_processes` line before it. Use `auto` or a count from 1 to 1024. CPU IDs must be in the range 0–127: the shipped OpenResty image accepts affinity masks of up to 128 bits. If the entrypoint rejects a custom configuration, leave the variable unset to use the original file.

## Example measurements

One Intel Xeon Gold 6271C host running Linux 6.6 used OpenResty 1.21.4.1 with 96 allowed logical CPUs, 96 workers and 20 concurrent SDK clients issuing short commands through isolated loopback proxies. The test used the affinity renderer with a minimal forwarding configuration and the existing OpenResty binary. It excluded startup and connection warm-up. The test verified each worker's CPU set. Two fresh sets of proxies ran on the same host boot. Each set used all six policy orders once per scenario.

In the busy-CPU scenario, two connections went to workers pinned to busy CPUs under `auto`. Those workers were bound to two heavily loaded CPUs and waited a long time for CPU time. The control changed only those two connections. The third scenario used fresh, unselected connections. In that scenario the kernel placed a different number of connections on the busy workers for each policy: 6 of 240 for `auto`, 7 for `group` and 4 for `off`. The policies were therefore not exposed to the same stalls, and their results in that scenario should not be compared with each other. Each policy and scenario had 36 bursts of 20 commands and twelve one-second closed-loop windows.

| Scenario | Mode | Burst p99 (ms) | Sustained >100 ms / total | Commands/s | Worker CPU (s/1k) |
| --- | --- | ---: | ---: | ---: | ---: |
| Busy CPUs | `auto` | 87.6 | 31 / 9517 | 773.1 | 0.377 |
| Busy CPUs | `group` | 27.5 | 6 / 9499 | 771.6 | 0.373 |
| Busy CPUs | `off` | 90.4 | 0 / 9569 | 777.4 | 0.362 |
| Control | `auto` | 48.5 | 0 / 9436 | 766.3 | 0.394 |
| Control | `group` | 86.1 | 4 / 9483 | 770.3 | 0.378 |
| Control | `off` | 33.2 | 0 / 9468 | 769.0 | 0.369 |
| Unselected | `auto` | 51.1 | 13 / 9468 | 769.0 | 0.386 |
| Unselected | `group` | 29.7 | 0 / 9512 | 772.7 | 0.394 |
| Unselected | `off` | 29.5 | 0 / 9619 | 781.6 | 0.387 |

Burst p99 uses all 720 commands in a cell. The slow count, completions per second and worker CPU seconds per 1,000 commands come from the sustained windows. Throughput counts completions before the one-second deadline. The slow count and CPU cost include requests still in flight at the deadline.

For the busy-CPU scenario, the median paired reduction in burst completion time was **27.2%** for `group` and **24.6%** for `off` versus `auto`. For each block we took the median of the slowest command in each of three bursts, then computed the percentage reduction relative to `auto`. The 95% bootstrap intervals across blocks were 10.7–38.9% and 17.9–40.5%, respectively.

The two opt-in policies had similar throughput. In the control, `group` raised burst p99 from 48.5 to 86.1 ms. These measurements do not establish a winner across hosts or cover the fixed 12-worker configuration. We found no clear difference in the paired metric between `group` and `off` in the busy-CPU scenario: relative to `off`, `group` increased the median paired burst completion time by 1.3%, with a 95% interval of -5.0% to +6.2%. The paired metric takes, for each block, the median of the slowest command of three bursts. The pooled p99 in the table uses all 720 commands of a cell instead, so it is more sensitive to a single delayed burst: with `off`, the 20 slowest commands of the cell all came from one burst, which raised its pooled p99 to 90.4 ms without changing the paired result much. `off` varied no more than `group` between blocks in this test. Neither policy was measured on a host with several sockets or NUMA nodes, where limiting each worker to one group could matter. Compare both policies under your own load and check tail latency and CPU cost alongside throughput.
