# Platform Global Egress Policy E2E

End-to-end tests for Cubelet `dynamicconf/conf.yaml` hot reload and the CubeVS eBPF maps `global_egress` and `dns_learn_ipchk`.

Fresh installs enable `common.global_egress_policy.deny_enabled` with 14 IPv4 CIDRs. Upgrades retain the previous policy. A missing or false switch leaves `global_egress` empty. When enabled, even with an empty `deny_out`, Cubelet reconciles three node settings together:

- `common.global_egress_policy.deny_out` supplies denylist CIDRs.
- `common.operator_allow_out` (the global allowlist) supplies allowlist CIDRs and exact TCP, UDP or ICMP targets.
- Explicit IPv4 addresses in `common.default_dns_servers` are added to the allowlist for UDP/53 and TCP/53 only. Tenant DNS settings never add allowlist entries.

Longest matching mask wins (`/56` protocol targets beat `/32`); identical keys favor the denylist. An allowlist match still requires sandbox and L7 approval. Dump `action` is `deny` for denylist entries and `skip` for allowlist entries. Global changes apply on the next packet. New or policy-updated sandboxes pick up global-allowlist grants without restarting Cubelet; existing grants stay until policy replacement or recreation. Automatic sandbox DNS grants require domain rules.

## Test Files

- `test_framework.py` — Offline checks for editing and restoring the packaged YAML, delayed map updates, timeouts and dump errors. See `Cubelet/pkg/config/stage_test.go` for policy inheritance on install and upgrade, and `deploy/kubernetes/images/scripts/test-cubelet-policy.sh` for repeated container staging.
- `test_dataplane.py` — Deny/skip precedence, hot reload of the global allowlist and DNS, L7 rejection, toggling, clearing a live deny via omitted/`null`/`[]` lists or policy removal, invalid reload and correction, TCP session revocation, UDP/TCP/ICMP and static IP port limits. When `dns_learn_server_ip_check_enabled` is on, a `/32` grant to an unauthorized resolver restores UDP/53 without learning; turning the switch off restores the previous learning path.
- `test_port_limits.py` — Eight port rules accepted and nine rejected for domains and L7 hosts.

## Requirements

- **Use an isolated single-node test environment only.** Tests atomically edit all three settings above and the DNS learning switch, affecting every sandbox on the node. Start with `operator_allow_out: []` so unrelated grants do not affect negative tests.
- Install `pytest` and `PyYAML` for offline checks. Live tests also need the Python SDK dependencies and permission to run `cubevsmapdump --map global_egress` and `cubevsmapdump --map dns_learn_ipchk` on the compute node.
- Running Cubelet, CubeEgress and CubeAPI (`:3000`). Set `CUBELET_DYNAMICCONF_PATH` to the compute node's `Cubelet/dynamicconf/conf.yaml` (default `/usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml`).
- `CUBE_TEMPLATE_ID`: READY template with Python 3, platform DNS and no template network rules. The first IPv4 resolver must be listed in `common.default_dns_servers`, answer `dns.google` over UDP/53 and accept TCP/53. Platform DNS cases first clear global denies and resolve `dns.google` in an internet-enabled sandbox to establish the baseline. Domain allow tests also need TCP/443 connectivity. The unauthorized-resolver case grants a working DNS server that is not the sandbox resolver as `/32` and queries it directly. Set `GLOBAL_EGRESS_UNAUTHORIZED_DNS` when public resolvers are unreachable. When `common.dns_learn_server_ip_check_enabled` is on, learning also requires a static `allow_out_v3` `/56` row for `(resolver, 53, UDP)`; a `/32` resolver grant is not enough. See [network policy](../../../docs/guide/network-policy.md#platform-global-egress-policy).
- For local traffic checks run on the compute node or set `SDK_E2E_NODE_IP` to the test host's sandbox-reachable IPv4 address. Allow TCP/UDP on ephemeral listener ports and ICMP echo to this host. The ICMP case requires `iputils ping` with `-e` in the sandbox.
- Every mutating live test snapshots and restores `Cubelet/dynamicconf/conf.yaml` in teardown; **do not run in parallel (`-n`) against the same node**.
- Set `CUBE_API_KEY` if CubeAPI requires authentication. `CUBE_PYTHON_SDK_PATH` can select a Python SDK directory instead of the repository's `sdk/python`.
- Tests poll `global_egress` for the complete set of `(target, action)` pairs, including skips, and `dns_learn_ipchk` for `common.dns_learn_server_ip_check_enabled` (missing key is `false`). `GLOBAL_EGRESS_RELOAD_TIMEOUT` defaults to `30` seconds. Invalid edits are checked across a full 10-second file check interval. `GLOBAL_EGRESS_PROBE_TIMEOUT` (default `5` seconds) configures the TCP priority probes.

## Run

Hermetic checks only:

```bash
cd tests/e2e/global_egress
python3 -m pytest
```

Regular live run (check the `-rs` output for missing prerequisites such as `conf.yaml`, template, test host IP or `ping`):

```bash
cd tests/e2e/global_egress
CUBELET_DYNAMICCONF_PATH=/usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml \
CUBE_API_URL=http://127.0.0.1:3000 \
CUBE_TEMPLATE_ID=tpl-xxxxxxxxxxxxxxxxxxxxxxxx \
python3 -m pytest --run-e2e -rs
```

Optional cases, enabled separately in the same environment:

- `GLOBAL_EGRESS_UNAUTHORIZED_DNS`: IPv4 DNS server that is not the template resolver and answers `dns.google` over UDP/53. Used by the DNS-learn IP check case when `1.1.1.1`, `8.8.8.8` and `9.9.9.9` are unreachable.
- `CUBE_CUSTOM_DNS_TEMPLATE_ID`: template with explicit IPv4 DNS and no business rules. Its first IPv4 resolver must answer `dns.google` over UDP/53 and accept TCP/53.
- `GLOBAL_EGRESS_DNS_CONTROL_PORT`: a known listening TCP port other than 53 on that resolver. The test verifies reachability when explicitly allowed before checking that custom DNS alone does not authorize it.
- `GLOBAL_EGRESS_LEGACY_SANDBOX_ID`: a disposable, running sandbox created before upgrade with an explicit IPv4 resolver recorded in `dnsAllowOutCIDRs` (and a domain rule). The test replaces its network policy with a domain allow rule + deny-all and checks UDP/TCP 53 before and after. It does **not** restore the sandbox policy or delete the sandbox; remove it after testing.
