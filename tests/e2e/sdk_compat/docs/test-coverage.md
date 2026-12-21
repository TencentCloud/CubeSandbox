# SDK Compatibility E2E Test Coverage And Improvement Plan

## 1. Scope And Counting

This document audits the online compatibility cases under
`tests/e2e/sdk_compat/cases/`. A shared test function is parametrized by
`SDK_E2E_BACKENDS`, so the number of pytest nodes can be larger than the number
of Python test functions.

Use collection commands to inspect the exact scope for the current environment:

```bash
cd tests/e2e/sdk_compat
pytest --collect-only -q
SDK_E2E_BACKENDS=e2b,cubesandbox pytest --collect-only -q
```

Online execution always requires `--run-e2e`. Platform-managed lifecycle cases
also require:

```bash
SDK_E2E_PLATFORM_LIFECYCLE=true \
pytest --run-e2e -m "lifecycle and slow"
```

## 2. Current Coverage

### 2.1 Lifecycle

| File | Main Behavior | Capability / Prerequisite | Risk And Execution Guidance |
| --- | --- | --- | --- |
| `cases/lifecycle/test_create.py` | `info` after creation and Linux command smoke | `lifecycle` | P0 / PR gate candidate |
| `cases/lifecycle/test_connect.py` | connect to an existing sandbox, ID and file/command usability, and explicit timeout application for running/paused sandboxes | `lifecycle`; paused case also requires `pause_resume` | P1 |
| `cases/lifecycle/test_create_options.py` | metadata, env vars, timeout, command after create options | `lifecycle` | P1 |
| `cases/lifecycle/test_pause_resume.py` | SDK pause, connect resume, file/env/kernel preservation | `pause_resume`, partially Code Interpreter | P1 |
| `cases/lifecycle/test_pause_resume_network.py` | pause/resume keeps egress deny/allowlist and restricted public-access token | `pause_resume` + network capabilities; CubeProxy for ingress token case | P1 + `requires_internet` |
| `cases/lifecycle/test_rollback_clone.py` | Rollback errors/filesystem/kernel state; default/concurrent clone state and temporary-snapshot cleanup | `rollback_clone` (CubeSandbox only), partially Code Interpreter | P1 |
| `cases/lifecycle/test_negative_and_timeout.py` | Missing create/connect targets, pause-after-delete and online timeout update | `lifecycle`, `pause_resume`, `set_timeout` | P1 |
| `cases/lifecycle/test_kill.py` | unusable after kill, list removal, idempotent terminal semantics | `lifecycle` | P1 |
| `cases/lifecycle/test_list_metadata_filter.py` | sandbox list `metadata` filter: values E2B's SDKs percent-encode twice (space, `/`, non-ASCII, `=`, `&`, `%`), multi-key AND, single-encoded values from older callers (as written, `urlencode`, `quote`; an escaped `&` stays in the value), hand-built URL needs the value's `&`/`=` double-encoded, 400 on a value that is not key=value pairs (v1 and v2) | `lifecycle`; SDK cases run on the `e2b` backend only | P1 |
| `cases/lifecycle/test_list_state_filter.py` | `GET /v2/sandboxes` comma-separated `state`, whole-request 400 on any bad token, default list limited to states E2B can parse, paused/running separation; E2B SDK `SandboxQuery(state=...)` | `lifecycle`; paused cases also `pause_resume`; SDK cases run on the `e2b` backend only | P1 |
| `cases/lifecycle/test_auto_lifecycle.py` | business traffic keeps the sandbox running, idle auto-pause, manual/authorized wake, reentrant resume, auto-kill, manual pause before timeout | `platform_lifecycle`, node idle observation, CubeProxy, partially Code Interpreter | P1 + `slow`, daily run |
| `cases/lifecycle/test_restart_policy.py` | policy on info, default Never, rejected values, healthy sandbox stays up, guest crash keeps id and durable file, kill does not restart, maxRestarts gives up, exit 0 only restarts Always, non-zero main-process exit, backoff schedule, stable-period reset, pause during backoff, pause and resume after a cold restart, delete during backoff, liveness failure | `restart_policy` (CubeSandbox only). Runs with `--run-e2e`. Cluster needs envd on port 49983. Pause cases also need `pause_resume` | P1 control plane; P2/P3 + `slow` for crash, exit, backoff and give-up |

`platform_lifecycle` exercises node idle timeouts and traffic-triggered wake via CubeProxy.
E2B is not enabled yet because its lifecycle create parameters must be aligned
with the CubeAPI create fields. That compatibility work is tracked by
[PR #988](https://github.com/TencentCloud/CubeSandbox/pull/988). After that
change is merged and verified in the target environment, E2B capabilities and
dual-backend lifecycle coverage should be revisited.

Lifecycle coverage is strongest when it verifies control-plane state together
with file, kernel and command data-plane behavior. A sandbox reported as
`running` is expected to have a working data plane; data-plane failures after
`running` should be reported as backend regressions, not hidden behind extra
readiness sleeps.

The manual-pause/auto-kill case verifies that the lifecycle timeout destroys a
manually paused sandbox and removes it from sandbox listings.

### 2.2 Commands

`cases/commands/test_run.py` covers:

- stdout, stderr and non-zero exit code;
- environment variables;
- special characters and multiline output;
- missing command exit code `127`;
- command timeout error semantics.

These cases verify adapter-level command result normalization and are good P0/P1
data-plane regressions.

### 2.3 Filesystem

`cases/filesystem/test_read_write.py` covers:

- file write/read round-trip;
- overwrite, multiline text and deep paths;
- larger text content;
- interoperability between file API and shell;
- missing file error semantics;
- binary `bytes` and `stream` reads, including an empty file and a file created by the shell.

`cases/filesystem/test_extended.py` covers directory and file metadata, nested
and empty directory listing, exists, remove, rename and mkdir through the SDK
filesystem API.

`cases/filesystem/test_batch_and_watch.py` covers multi-file writes and live
directory create/write/remove events through both SDK backends.

Binary content is covered for `bytes` and `stream` reads. Non-root permission
behavior, atomic replace and concurrent file access are not covered yet.

### 2.4 Run Code

`cases/run_code/test_python.py` covers:

- expression result text;
- stdout and stderr capture;
- Python errors and syntax errors;
- create-time env inheritance and temporary per-call env overrides, enabled with `SDK_E2E_RUN_CODE_ENV_INHERITANCE=true` for compatible templates;
- stateful kernel variable preservation.

These scenarios require Code Interpreter support and validate normalized `CodeResult` values rather than SDK-private response objects. The environment-inheritance case is skipped unless explicitly enabled because the default template may not provide that behavior.

### 2.5 Network

`cases/network/test_policy.py` covers create-time network policy behavior:

- `allow_out` punching through `deny_out=0.0.0.0/0`;
- deny-all blocking public TCP;
- `allow_internet_access=False` blocking public TCP;
- explicit allowlist still working when public internet is disabled;
- denying a selected target while preserving other public access;
- global deny overriding explicit grants while public TCP still works (requires
  an otherwise reachable listener configured via `SDK_E2E_ALWAYS_DENIED_LINK_LOCAL_IP`
  or `SDK_E2E_ALWAYS_DENIED_PRIVATE_IP`);
- internal command execution without public internet;
- restricted public URL access: missing or invalid token returns 403, while
  `e2b-traffic-access-token` and `cube-traffic-access-token` both work with the
  correct token.

`cases/network/test_dns_allow.py` (`network_dns_allow`, CubeSandbox only)
checks IPv4 resolution and HTTP Host or TLS SNI under deny-all, not just TCP
connectivity. Exact grants reject unrelated names; `*.example.com` allows a
subdomain but rejects the apex and unrelated names.

`cases/network/test_port_scoped_allow.py` (`network_port_scoped`, both SDKs)
checks host, port and protocol isolation for node-local TCP, UDP and ICMP under
deny-all. Creation rejects zero addresses, invalid port/protocol combinations
and port-scoped subnets wider than `/32`. The HTTPS case also requires
`network_dns_allow`: matching SNI passes without MITM, another name is denied
and another TCP port on the resolved IP stays blocked.

`cases/network/test_policy_update.py` covers in-place policy replacement on a
running sandbox (`network_dynamic_update`, CubeSandbox only):

- granting a destination that was blocked at create time;
- omitting `allow_out` while retaining `allow_internet_access=False` revokes
  the grant; an empty replacement also clears the implicit deny-all;
- swapping the allow list so access moves instead of accumulating;
- **tearing down an established connection whose policy was revoked** — the case
  that distinguishes this feature from create-time policy, because without
  datapath re-evaluation an open channel would keep its create-time verdict;
- **leaving an established connection alone when the update still permits it** —
  the necessary counterpart, since a datapath that killed every session on any
  update would otherwise pass the case above;
- preserving a domain grant when adding an unrelated IP and keeping DNS
  working after a domain-policy update, guarding the runtime's
  on-demand resolver TCP/UDP 53 allowance (for domain rules, subject to global
  policy). After the last domain is removed, probe the previously resolved IPv4
  address to check L4 revocation independently of DNS;
- withdrawing one HTTPS domain while keeping another: the revoked idle TLS
  connection closes, a new connection is denied, and the other socket is reused.
  `SDK_E2E_DNS_ALLOW_DOMAIN` and `SDK_E2E_DNS_ALLOW_ALTERNATE_DOMAIN` must be
  distinct and support `HEAD /` with HTTP/1.1 keep-alive on port 443;
- **a clone inheriting the updated policy rather than the create-time one**, which
  also covers read-your-writes: clone snapshots immediately after the update
  returns, so it fails if the spec write lagged the response;
- **a clone of a narrowed policy not being more permissive** — the direction where
  a stale spec would silently widen access for every descendant;
- a clone inheriting an exact deny rule over the same domain grant while a
  second domain stays reachable. Replacing the clone's policy without `rules`
  restores the first grant;
- **the updated policy surviving pause/resume**, since pause packages the sandbox
  from Cubelet's own store rather than from the network runtime state file;
- converging under repeated updates, guarding the incremental map diff against
  leaked or double-freed entries.

The L4 established-connection cases use the guest-side holder in
`framework/network_probe.py`, which keeps poking the peer on purpose: a revoked
flow is re-evaluated when the guest next sends, so nothing would be observed on
an idle socket.

`cases/network/test_sandbox_to_sandbox.py` covers sandbox-to-sandbox
data-plane access (`network_sandbox_to_sandbox`, CubeSandbox only), mirroring
`examples/code-sandbox-quickstart/sandbox-curl-sandbox.py` and
`sandbox-port-mapping.py`:

- an HTTP service in sandbox B reached from sandbox A through CubeProxy Host
  routing (`curl --resolve` pins `<port>-<sandboxID>.<domain>` to the proxy
  node IP, so no wildcard DNS is needed inside the sandbox);
- the same path with B created `allow_public_traffic=False`: no token gets
  HTTP 403, B's traffic access token gets 200;
- node host-port mapping: B is created from a module-provisioned template
  exposing the service port, the `hostIP:hostPort` endpoint is discovered via
  the SDK's `get_exposed_port_endpoint` (a caller-IP override forces
  `host_port` mode),
  and A is created with `allow_out` for the node IP. The global policy must
  leave the target to the sandbox policy;
- egress policy applied to hairpin traffic: a deny-all A is rejected when
  curling `nodeIP:hostPort`;
- a paused B has no host-port endpoint: the exposed-port API answers 404 (the
  SDK raises its not-found error), a port B never exposed stays 404, and after
  resume a new endpoint is published and reachable from A (requires
  `pause_resume`);
- a restricted B (`allow_public_traffic=False`) still answers 403 without a
  token and 200 with its original token after pause/resume through CubeProxy,
  i.e. pause releases only the route's dial addresses (requires
  `pause_resume`);
- after A is paused and a new B receives A's released sandbox IP or host
  port, requests for A through CubeProxy never reach B: with auto-resume
  disabled they return 502 "The sandbox was not found". A's exposed-port
  answers 404, and after resume A and B each
  serve their own traffic (requires `pause_resume`; skipped when the node
  does not recycle A's address within four creates).

All cases create B from a module-provisioned template that declares the
service port (same pattern as `test_mask_request_host.py`), which makes them
scheduler-placement independent: the CubeProxy route resolves cross-node via
the host-port mapping, and same-node pairs exercise the in-software hairpin
loopback while cross-node pairs traverse the wire, both satisfying the same
assertions. Neither group needs public internet. Five cases need the
deployment to set `CUBE_API_ALLOW_GET_HOST_PORT=true`: the three host-port
mapping cases, the pause/resume endpoint case, and the paused-address-reuse
case, which uses the exposed-port lookup to tell when a new sandbox got A's
released address. With the default (off) a module fixture probes the lookup
once, sees CubeAPI's gate 403, and skips all five before building the template
or creating sandboxes. **This also drops the CubeProxy cross-tenant routing
regression (paused-address reuse) on default deployments**, so the live E2E
deployment should enable the switch. Only the gate's own 403 (naming
`CUBE_API_ALLOW_GET_HOST_PORT`) skips; any other 403 fails the case.

`cases/lifecycle/test_pause_resume_network.py` covers the same create-time
policies after an SDK pause + connect resume:

- `allow_internet_access=False` and `deny_out=0.0.0.0/0` still block egress;
- allowlist (`allow_out` with public internet disabled) still permits only the
  listed target;
- restricted public access still requires a traffic access token after resume
  (CubeProxy HostIP rewrite path).

`cases/network/test_l7_catch_all.py` covers a `"*"` L7 rule under static port
steering (`network_l7_egress` + `network_dns_allow`, CubeSandbox only):

- ports 80 and 443 are statically steered to CubeEgress and allowed by the
  catch-all for HTTP/HTTPS hosts;
- another open port on that name stays closed at L4;
- direct HTTPS without SNI is rejected on the steered port;
- a rule listed before the catch-all wins when both match;
- creating a catch-all rule that injects credentials is accepted.

`cases/network/test_l7_static_port_steer.py` covers static per-sandbox port
steering and cross-rule validation invariants
(`network_l7_egress` + `network_l7_custom_port`, CubeSandbox only):

- creation rejects conflicting schemes on one port and bare or port-scoped
  domain grants without deny-all;
- invalid rule identities include zero targets (`0.0.0.0:80`, `0.0.0.0/32`,
  SNI `0.0.0.0`), IP Host without a scheme, HTTPS IP Host with a port suffix
  (`192.0.2.7/32:443`), IP SNI for HTTPS and wildcard SNI for HTTP;
- an unlisted `Host:port` returns HTTP 403 on every port from 8001 to 8009,
  proving the requests reached CubeEgress;
- overlapping HTTPS policies (`network_dynamic_update`): exact domain beats
  wildcard, longer wildcard suffix beats shorter, and wildcard beats catch-all.
  Winning domain grants use SNI passthrough without MITM and require SNI.
  `SDK_E2E_L7_LONGER_WILDCARD_HOST` defaults to `docs.cloud.google.com`.
  Choose an HTTPS host with at least four labels returning 2xx or 3xx for `/`.
  The test checks an exact grant before comparing the two wildcard suffixes.

`cases/network/test_template_network_merge.py` checks that creation merges
`allow_out` with the template's IP grant and inherits deny-all, while a
rules-only replacement clears both.
Only bare or port-scoped domains in `allow_out` require deny-all. `rules` alone
or with IP/CIDR entries do not require or add it.

Domain and policy-update probes use `SDK_E2E_DNS_ALLOW_TCP_PORT` (default 443)
and `SDK_E2E_DNS_ALLOW_SCHEME` (`http` on 80, `https` otherwise). Nonstandard
pairs use `<domain>:<port>:<scheme>` grants. The issuer check uses 443 for
HTTP configurations; the idle domain-revocation test always uses HTTPS on 443.

`cases/network/test_node_local_service.py` runs on the sandbox's compute node
(`cube-dev`, `ip`; override the default-route address with `SDK_E2E_NODE_IP`).
Its policy-update cases use ephemeral ports and guest Python 3 (`mktemp` for
the idle connection's readiness signal). TLS cases use `openssl req -addext`
on the runner to generate a certificate trusted only by the probe. They need
neither public DNS nor an external origin. Node policy must leave the
destination to sandbox policy.

- Direct TCP/UDP and ICMP probes check node access; an HTTP rule on the
  node IP checks header injection through CubeEgress.
- An unrelated HTTPS rule steers the port. Adding a sandbox `/32` `deny_out`
  must close the idle IP-fallback stream (EOF or reset without another request)
  and reject a new handshake. Removing the deny restores passthrough.
- For both HTTP and HTTPS, the origin sees the sandbox IP, then a proxy peer
  outside the `cube-dev` subnet under a single domain grant, then the original
  sandbox IP on the same port after restoring default allow. Both this and the
  idle case skip private node addresses because they require default allow.
- On a port steered by a domain grant with no covering rule, an explicit
  IP/TCP grant allows HTTPS without SNI through the proxy, even under deny-all.

`cases/network/test_l7_egress.py` pins one public IPv4 on port 443 steered by
a rule for another name. It checks TLS passthrough by default, rejection after
a `/32` deny, then passthrough with a matching TCP grant. Missing SNI is still
rejected on this rules port. For a valid HTTP Host or HTTPS domain SNI outside
both rules and domain grants, CubeEgress checks sandbox IP/TCP grants first,
then sandbox denies (including built-in private ranges and `allow_internet_access=False`
as `0.0.0.0/0`), then allows by default. Only CubeVS enforces global denies.

The same file covers an exact domain tie: `rules` wins,
the first full match in list order applies even if a later rule has a more
specific domain. Explicit denies and path misses cannot fall back to `allow_out`
or default public access once rules govern the name.
It also checks header injection, the MITM issuer and HTTP 403 for an HTTPS
Host/SNI mismatch. Exact and trailing-star prefix rules match the normalized
URI without the query.
Domain denial requires HTTP 403 or a TLS handshake rejection, never a local
encoding error, DNS failure or timeout. Use a reachable, ungranted
`SDK_E2E_DNS_ALLOW_BLOCKED_DOMAIN` (default `example.org`) to avoid mistaking
upstream handshake failures for denial.

`cases/network/test_l7_custom_port.py` checks the HTTP default port (80) and
rejects a port without a scheme or a subnet Host. It sends both an IP literal and
`echo.example.test` as Host to one local HTTP server and checks the echoed Host
and injected marker. For HTTPS it checks the MITM issuer separately, retries
transient failures in fresh curl processes and reports each attempt on failure.

`cases/framework/test_l7_egress_retry.py` is a local `framework` test, not
live E2E. Loopback and mocks check retry budgets (retry transport errors and
502/504, not 403 or success), denial classification, DNS failure handling,
scheme/port agreement between grants and probes, and per-attempt curl diagnostics.

The current network suite uses configurable public TCP targets for L3/L4 egress
checks. Only internet-dependent cases carry `requires_internet`; runners without stable public
egress should set `SDK_E2E_SKIP_INTERNET_TESTS=true`.

### 2.6 Templates

`cases/templates/test_alias.py` covers list/get/build/delete and alias lifecycle.
It also builds a template with writable-layer size, exposed ports, HTTP probe
and environment variables, then verifies those advanced parameters in the
template detail returned by CubeAPI. Template operations are CubeSandbox-only.

`cases/mcp/test_mcp_gateway.py` covers the E2B-compatible `mcp` create option on
both backends: tool listing and calls through CubeProxy, `401` without a valid
token, token recovery after `connect`, pause/resume, clone (CubeSandbox only),
CubeAPI `400` for malformed `mcp`, and SDK failure on an unknown server. It needs
a template built from `examples/mcp-gateway/template/Dockerfile`, selected with
`SDK_E2E_MCP_TEMPLATE_ID` (default alias `mcp-gateway`). When that template does
not exist, the module is skipped and the rest of the suite still runs.

### 2.7 Concurrency

`cases/concurrency/test_isolation.py` currently validates file isolation between
two sandboxes writing different content to the same path. The peer sandbox is
created and cleaned up through `managed_control_sandbox`.

This proves basic instance isolation, but it is not a concurrency stress test,
resource contention test or multi-worker safety validation.

### 2.8 Volume

`cases/volume/test_runtime_attach.py` attaches a plugin volume to a sandbox that is already running, through the CubeSandbox SDK `attach_volume` method. It checks an idempotent re-attach, path and read-only conflicts, rejection while paused, and that the mount and file survive resume, snapshot plus rollback, create-from-snapshot, and an OnFailure restart. A shim that does not declare the hotplug capability is not covered here; that check needs a binary swap on the node.

`cases/volume/` covers Volume Plugin CRUD, sandbox bind/unbind and delete-while-bound behavior. It also verifies that one Volume can remain writable in one sandbox while a concurrent attachment is read-only in another sandbox, including read access and rejected create, write, rename and delete operations. These cases are CubeSandbox-only, default to the S3 driver, and run with `--run-e2e` unless `SDK_E2E_VOLUME_PLUGIN=false`.

`cases/volume/test_private_data.py` requires **CubeAPI, CubeMaster and
Cubelet >= 0.8.0** and a plugin supporting `private_data`. Its creates use the test
adapter's HTTP client, rather than the SDK's new create method. It defines
these additional cases:

| Case | Assertion | Additional prerequisite |
| --- | --- | --- |
| Same-volume readback | Write and `sync` in sandbox 1, kill it, then read the exact content from the original volume ID in sandbox 2; create/GET/list omit `private_data` and list contains that volume | Valid `SDK_E2E_VOLUME_CRED_REF` |
| Sibling-prefix delete | Write different content to sibling `a/` and `b/`, kill the writer, require DELETE A=204 and GET A=404, then read original B from a new sandbox | Valid `SDK_E2E_VOLUME_CRED_REF` |
| Raw v2 input rejection | ASCII and multibyte input over 1024 UTF-8 bytes, real NUL and real non-BMP input return 400, omit the submitted value and leave no GET-visible record | No credential reference required; current BMP-only API contract |

Unset or blank `SDK_E2E_VOLUME_CRED_REF` skips only the two dynamic mount cases.
The four raw input checks still run and require the v2 platform above.
A configured bad reference, HTTP error or mount failure fails. The Controller
and applicable Cubelet hosts must configure the reference and access the
existing plugin default bucket. `SDK_E2E_VOLUME_PREFIX` is an optional relative
root (unset or blank uses `sdk-e2e/`); each case appends its own UUID and sibling
suffixes.
Runner storage credentials, object storage SDKs and direct MinIO access are not
required. The existing Volume capability and plugin-disable gates still apply.
Plugin-dependent cases also probe the selected driver and skip when the driver,
its config file, or the Volume API is absent; the raw API input checks bypass
that probe because CubeAPI rejects them before plugin dispatch.

`cases/framework/test_volume_api_adapter.py` checks legacy/v2 routing, exact
opaque input forwarding, no fallback, raw error responses, the credential gate
and local cleanup behavior without a network. Live cleanup kills sandboxes
before deleting volumes, reports cleanup errors and identifies unknown create
results for inspection. Collection or skips do not establish live success.
A new sandbox does not guarantee another node or a cold host FUSE cache; these
cases do not assert object counts, full bucket cleanup or other S3 providers.

### 2.9 Host Mount

`cases/host-mount/` covers raw host-directory mount validation, runtime bind
failures, read-only enforcement, nested mounts, public mount metadata, and
cross-sandbox sharing. `test_snapshot_clone_rollback.py` additionally verifies:

- creating a new sandbox from an exact snapshot restores guest rootfs state
  while retaining current external data, remapping both RW and RO mounts, and
  preserving their access modes;
- snapshots created from a restored sandbox can be restored again after the
  intermediate sandbox is destroyed, remapping both mounts on every generation;
- rollback restores guest rootfs state while retaining external file content,
  creations, deletions, mount access modes, and the writable channel;
- fork-style concurrent clones inherit and isolate guest state while sharing
  the writable raw host mount and preserving the read-only mount.

These cases require both the CubeSandbox-only `host_mount` and
`rollback_clone` capabilities. They mount the configured allowed-prefix root
read-write and a provisioned child read-only, then isolate payloads in
UUID-named directories so parallel runs do not collide.

## 3. Coverage Boundaries

The current suite mainly validates synchronous Python SDK paths and the
CubeSandbox/E2B compatibility surface:

- covered: create, info, command, text and binary file reads, Python code, pause/resume, kill,
  partial platform lifecycle, basic egress policy and two-sandbox file
  isolation;
- not covered: async SDK, streaming output, complete template/snapshot/metadata
  APIs, non-root filesystem permissions, full HTTP/HTTPS/L7/UDP-DNS
  network semantics, cancellation/resource limits, real concurrency load and
  multi-node failure recovery.

This is not a defect list by itself. Whether to add a case depends on API
contract maturity, environment reproducibility and CI budget.

## 4. Recommended Additional Cases

### P0: Prevent Compatibility False Positives

| Topic | Suggested Case | Benefit | Suggested Location |
| --- | --- | --- | --- |
| Adapter contract | Hermetic tests for parameter mapping, result normalization, exception mapping and unsupported capability | Find adapter regressions without a live cluster | `tests/e2e/sdk_compat/tests/` or adapter-near unit tests |
| Cleanup semantics | running, paused, resume failure, REST fallback and repeated teardown | Prevent leaked sandboxes in online suites | `framework/cleanup` unit tests |
| Preflight | missing SDK/key, unhealthy API, missing/non-ready template | Fail configuration errors before creating sandboxes | `framework/preflight` unit tests |
| Lifecycle terminal states | connect, command, list and REST consistency after auto-kill | Prevent “request failed but instance leaked” regressions | `cases/lifecycle/` |
| Reporting contract | JSONL schema, trace truncation, redaction and file length summaries | Keep CI-consumable diagnostics safe and stable | `framework/trace`, `framework/reporting` unit tests |

### P1: Daily Compatibility Coverage

| Topic | Suggested Case | Benefit | Suggested Location |
| --- | --- | --- | --- |
| Lifecycle races | pause vs timeout, reentrant resume, kill vs resume | Expose state-machine and distributed lock issues | `cases/lifecycle/` |
| Lifecycle timing | timeout refresh, manual pause before timeout, new idle cycle after manual connect, `endAt` drift | Validate lifecycle contract across time windows | `cases/lifecycle/` |
| Filesystem | non-root permissions, atomic replace, concurrent file access | Expand SDK file API compatibility | `cases/filesystem/` |
| Commands | working directory, user switching, signal/cancel, large output and resource cleanup after timeout | Catch process/stream cleanup bugs | `cases/commands/` |
| Run code | kernel usability after errors, timeout, resource limit, rich output, language parameters | Validate interpreter resilience | `cases/run_code/` |
| Network DNS/UDP | domain allow/deny, DNS failure, UDP DNS request/response | Avoid using TCP as a proxy for DNS/UDP policy | `cases/network/` |
| Network HTTP/HTTPS | HTTP host/path/method, HTTPS SNI and certificates, proxy behavior | Validate real application traffic | `cases/network/` |
| Two sandboxes | concurrent create/run/kill, file/env/network isolation | Find ID/session/network policy cross-talk | `cases/concurrency/` |

### P2: Platform, Performance And Release Qualification

| Topic | Suggested Case | Benefit | Suggested Location |
| --- | --- | --- | --- |
| L7 policy | rule priority, header injection, audit, deny/allow precedence | Cover policy behavior beyond L3/L4 | `cases/network/` |
| Multi-node | create/connect/pause/resume when sandboxes land on different compute nodes | Find template and routing inconsistencies | `cases/lifecycle/` or new `scheduling/` |
| Scale | bounded small concurrency, for example 5 or 10 create-command-kill loops | Detect resource contention while controlling CI cost | `cases/concurrency/` |
| Fault injection | temporary CubeProxy outage, CubeAPI 5xx, unstable network target | Validate error classification and reporting quality | Dedicated chaos environment |
| Long-running | repeated auto-pause/resume cycles, state retention after disk writes, continuous idle timer refresh | Find release-time leaks and drift | `p3` lifecycle suite |

## 5. Framework Improvements

### 5.1 P0: Add Offline Tests For The Framework

Current framework and adapter correctness mostly depends on online E2E coverage.
Add pure Python contract/unit tests for adapters, cleanup, preflight, waits and
trace redaction, and include them in the default PR gate.

### 5.2 P0: Version The Report Schema

JSONL is the main diagnostic output, but event fields are mostly code
conventions today. Define an event schema/version near `framework/reporting.py`,
add schema tests and write the schema version into every report.

### 5.3 P1: Turn External Dependencies Into Executable Preconditions

Network targets, CubeProxy admin health, template readiness and Code Interpreter
availability should be probed early where possible. Failures should report the
target and suggested action instead of surfacing as unrelated business
assertions.

### 5.4 P1: Improve Wait Diagnostics

Platform wait helpers use backoff polling, but failures often keep only the last
state. Record a bounded state timeline with state, time, exception and list
results, and attach it to assertion failures and JSONL events.

### 5.5 P1: Provide A Standard Peer Sandbox Fixture

`managed_control_sandbox` works for a few cases. If multi-sandbox tests grow,
add `sdk_peer_sandbox` or a named peer factory fixture with uniform metadata and
cleanup.

### 5.6 P2: Make The CI Matrix Explicit

README describes smoke/P0/P1/P2 scopes, but the directory does not own an
auditable CI matrix. Version jobs for offline framework tests, CubeSandbox P0,
dual-SDK P1, network, platform lifecycle and P3 long-running coverage.

### 5.7 P2: Define Parallel Execution Admission

Lifecycle, shared public network targets and cluster capacity are sensitive to
parallel execution. Explicitly define which markers can use `pytest-xdist` and
which must stay serial; record worker IDs and sandbox counts in reports.

## 6. Recommended Implementation Order

1. Add offline unit tests for trace/reporting, preflight, cleanup and adapters.
2. Expand lifecycle terminal/timing semantics and network DNS/HTTP/HTTPS cases.
3. Add a standard peer fixture before growing small-concurrency isolation cases.
4. Add multi-node, fault-injection and P3 long-running coverage last.

When adding new coverage, update the [case authoring guide](case-authoring.md)
and this document’s current coverage inventory.
