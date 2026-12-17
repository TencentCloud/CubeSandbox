# Platform Global Egress Policy E2E

End-to-end tests for the platform global egress policy across CubeOps API, `cubeopscli`, OpsAgent, Cubelet hot-reload, and the dataplane.

## Test Files

- `test_framework.py` — Local unit tests for the test client (no cluster required).
- `test_policy_api.py` — Two-list GET/PUT, 512-entry limits, revision conflicts (`409`) and exact applied counts.
- `test_cli.py` — `cubeopscli cluster global-egress get|set`, list replacement/clearing, `.spec` restore, conflicts and warnings.
- `test_dataplane.py` — Allow precedence over both denies and L7, TCP survival/reset on the same socket, UDP/TCP isolation, ICMP echo, DNS grants, withdrawal and domain learning (including L7), static IP updates beyond eight ports and custom DNS alongside eight ports.
- `test_port_limits.py` — Eight port rules accepted and nine rejected for domains and L7 hosts.

## Requirements

- **Use an isolated test cluster only.** Tests replace the shared policy, including DNS grants, and may temporarily permit or block traffic for every sandbox. `GLOBAL_EGRESS_TEST_ALLOW_ALL=1` additionally tests `0.0.0.0/0`, which overrides all sandbox egress controls.
- Running CubeOps (`:3010`) and CubeAPI (`:3000`). By default OpsAgent pulls every 10s and Cubelet polls the JSON file every 5s. Convergence checks require the initially healthy nodes to be healthy at verification and all healthy nodes to report the exact target revision without errors.
- `CUBE_TEMPLATE_ID`: READY template with Python 3, platform DNS and no template network rules. Platform DNS cases first resolve `dns.google` in an internet-enabled sandbox before changing policy. If this baseline fails, check the reported resolvers, current global policy and DNS service. Domain allow tests also need TCP/443 connectivity. Enable CubeEgress for L7 checks.
  If the baseline still reports the old resolver after [changing platform DNS](../../../docs/guide/network-policy.md#changing-platform-dns), rebuild the default memory snapshot template and point `CUBE_TEMPLATE_ID` at the new template. Omit `--dns` when building it, as that option selects custom DNS authorization.
- For local traffic checks run on a compute node or set `SDK_E2E_NODE_IP` to the test host's sandbox-reachable IPv4 address. Allow TCP/UDP on ephemeral listener ports and ICMP echo to this host. The ICMP case requires `iputils ping` with `-e` in the sandbox. The TCP session tests use a local HTTP/1.1 listener, not an external service.
- `cubeopscli` on `PATH` (for `test_cli.py`).
- Every mutating live test snapshots and restores the cluster's global egress
  policy in teardown, **do not run in parallel (`-n`) against the same cluster**.
- Set `CUBEOPS_USERNAME` / `CUBEOPS_PASSWORD` for CubeOps login (defaults: `admin` / `admin`) and `CUBE_API_KEY` if CubeAPI requires it. `CUBE_PYTHON_SDK_PATH` can select a Python SDK directory instead of the repository's `sdk/python`.
- `GLOBAL_EGRESS_CONVERGE_TIMEOUT` (45 seconds) controls revision waits; `GLOBAL_EGRESS_PROBE_TIMEOUT` (5 seconds) configures the TCP priority probes.

## Run

Hermetic checks only:

```bash
cd tests/e2e/global_egress
python3 -m pytest
```

Regular live run (check the `-rs` output for missing prerequisites such as the CLI, template, test host IP or `ping`):

```bash
cd tests/e2e/global_egress
CUBEOPS_URL=http://127.0.0.1:3010 \
CUBE_API_URL=http://127.0.0.1:3000 \
CUBE_TEMPLATE_ID=tpl-xxxxxxxxxxxxxxxxxxxxxxxx \
python3 -m pytest --run-e2e -rs
```

Optional cases, enabled separately in the same environment:

- `CUBE_CUSTOM_DNS_TEMPLATE_ID`: template with explicit IPv4 DNS and no business rules. Its first IPv4 resolver must answer `dns.google` over UDP/53 and accept TCP/53.
- `GLOBAL_EGRESS_DNS_CONTROL_PORT`: a known listening TCP port other than 53 on that resolver. The test verifies reachability with a global grant before checking that custom DNS alone does not authorize it.
- `GLOBAL_EGRESS_TEST_ALLOW_ALL=1`: **disposable cluster only**. Checks the CLI warning and actual IPv4 access before, during and after a global `/0` grant.

> `tests/e2e/sdk_compat` does not change the global policy. Check the cluster's DNS grants and avoid global allows covering sandbox-deny or L7 test targets, even when node-local `common.global_egress_deny_enabled` is `false`. Dataplane deny cases in `test_dataplane.py` require `common.global_egress_deny_enabled: true` on the test nodes.
