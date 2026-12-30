# Enable mTLS between one CubeMaster and one Cubelet

Use an isolated scheduling domain with one Master and one node. This manual
trial covers the Master's worker connections and Cubelet's TCP gRPC listener.
Local sockets, HTTP, reverse reporting, and tenant access checks are unchanged.
Keep network isolation in place.

Install both binaries with `--management-tls-dir` omitted to keep plaintext.
To enable mTLS, schedule a maintenance window for both processes. An invalid
explicit configuration stops startup. Neither side retries in plaintext.
Legacy remote clients cannot use the authenticated listener.

## Prepare the credentials

Verify the Cubelet IPv4 address and TCP gRPC port that the Master will dial.
Check `tcp_address` under `[grpc]` in Cubelet's configuration. Enroll the
reachable endpoint, even if the listener binds to all interfaces. The Master
rejects unknown endpoints at dial time. The scheduler does not filter them.

Follow the [managecert instructions](cmd/managecert/README.md) to create,
check, and pin the first generation. The tool uses `namedNodes`. Deliver
only the matching files to each host. These examples use
`/var/lib/cube-management` as the parent directory.

| Process | Read-only bundle | Private writable state directory |
| --- | --- | --- |
| Cubelet | `node/bundle.json` | `node.state` |
| CubeMaster | `master/bundle.json` | `master.state` |

## Prepare durable state

Keep `<management-tls-dir>.state` on a trusted, persistent local filesystem
that supports atomic replacement and directory sync. Use one writer per role
on a fixed host. Give directories mode `0700` and files mode `0600`. Preserve
the exact bundle bytes, including line endings. Never pin from a restored file.

Strict processes record a revision, content digest, enrolled identities,
address ownership, and prior revocations in `floor.json` before publication.
The state contains no key material. Missing state, lower revisions, changed
bytes at the same revision and dropped revocations fail validation. The
checksum detects accidents. An administrator who can restore both the
bundle and state can also roll back trust. Keep an independent record of
approved revisions, identities and revocations outside their backup domain.

If `updating` remains after a crash, stop all writers. Verify the last
durable state against the external record and restore any missing state
from the last trusted copy. Only then remove the abandoned lock directory.
Never use a new pin to clear a failure. Keep the node isolated whenever
the last accepted state is uncertain.

## Start both processes

Pause scheduling and background calls. Drain work and stop both processes.
Keep the existing configuration, environment, and other startup flags. On the
node, set `CUBELET_CONFIG` and `CUBELET_DYNAMIC_CONFIG` to the existing files.
Start Cubelet under its usual supervisor.

```sh
cubelet --config "$CUBELET_CONFIG" --dynamic-conf-path "$CUBELET_DYNAMIC_CONFIG" \
  --management-tls-dir=/var/lib/cube-management/node
```

On the Master, keep `CUBE_MASTER_CONFIG_PATH` set to the existing configuration.

```sh
cubemaster --management-tls-dir=/var/lib/cube-management/master
```

## Verify the connection

Check both startup logs for the approved revision. For the first generation,
look for `management TLS revision 1 active` on Cubelet and
`Cubelet management transport: mTLS revision 1` on CubeMaster.

Set `MASTER_URL` to the internal CubeMaster HTTP base URL. Set `HOST_ID` to
the node's registered host ID, which can differ from the certificate name.
From an authorized management host, request that node's inventory.

```sh
curl -fsSG "$MASTER_URL/cube/sandbox/inventory" --data-urlencode "host_id=${HOST_ID:?}" |
  jq -e '.ret.ret_code == 200 and (.data | type == "array")'
```

Expect `true`. An empty inventory is valid. HTTP 200 alone can hide a
[failed Cubelet List RPC](../../../CubeMaster/pkg/service/httpservice/cube/inventory.go).
The default local `cubecli` socket bypasses the TCP listener.
Before resuming work, also verify that the listener rejects a client without
a trusted certificate. The [TCP gate](../../../Cubelet/services/server/management/server.go)
denies methods outside the Master allowlist, including new streams.

## Bundle format for external issuers

Use separate client and server trust roots. Keep CA signing keys outside both
processes. Give each peer its own key, one URI SAN, and one explicit EKU
(`clientAuth` for Master, `serverAuth` for Cubelet). Both peers use TLS 1.3.

Publish a complete UTF-8 `bundle.json` in the directory. The template below
shows Master fields with placeholders for PEM strings. Use JSON-escaped
newlines. Protect the file and parent directory against reads and writes by
other principals. Never log the file.

```json
{
  "revision": 1,
  "selfURI": "urn:cubesandbox:trial:master",
  "certChainPEM": "<leaf followed by intermediates>",
  "keyPEM": "<matching private key>",
  "ownRootsPEM": "<Master roots>",
  "peerRootsPEM": "<Node roots>",
  "revokedPeerLeafSHA256": [],
  "namedNodes": {"192.0.2.10:9999": "urn:cubesandbox:trial:node:n01"}
}
```

For Cubelet, use the node URI, key, and chain. Swap the root sets and replace
`namedNodes` with `"masterURI": "urn:cubesandbox:trial:master"`. Use one
canonical IPv4 address and port per node identity. For `namedNodes`, use a
stable lowercase DNS-compatible node ID. The node certificate must have one
DNS SAN, `n01.cubelet.invalid` in this example, and no IP SAN. TLS checks the
name while the Master dials the literal IP without a DNS lookup.

An external issuer can instead supply a fixed address profile with `nodes`
and a matching IPv4 SAN. Choose the profile before pinning. The fixed address
survives restarts and cannot change. The `managecert` pair commands
(`check`, `rotate`, and `move`) require `namedNodes`.

## Change an address

Pause scheduling and drain work. Verify the new endpoint independently.
Update the node address in the deployment and publish a
[new generation](cmd/managecert/README.md#change-an-address). There is no
endpoint discovery. Repeat the [inventory check](#verify-the-connection)
before restoring service.

The identity set must remain unchanged. The Master retires old connections
for the moved endpoint. An old address cannot be reassigned to another
identity, even after restart. Reverting a move requires a higher revision.

## Operations

1. For [routine renewal](cmd/managecert/README.md#rotate-the-leaf-certificates),
   atomically replace each `bundle.json` with a higher positive revision.
   Reload polls every second. A read or validation failure retains the previous
   valid snapshot for up to one minute since its last successful read, bounded
   by certificate validity. A readable obsolete file can still be read
   successfully if that process never observed a newer revision. Verify
   dissemination on each process.
2. Publish node leaves first, verify fresh handshakes, then rotate the Master.
   Master retires old pools and lets outstanding leases drain within a budget.
   For root changes, first add the new roots on both sides, rotate the leaves
   and verify new handshakes before removing old roots. To recover, publish a
   higher valid revision that retains revocations.
3. For emergency revocation, add the peer leaf's 64-hex-digit SHA-256 digest
   over DER to the verifier's array. At the next call the node rechecks the
   Master. On a new denial or peer root removal, Master conservatively blocks
   further dispatch on **all** previous pool generations. Borrow a new
   connection to revalidate the node. Already admitted RPCs may finish.
   Isolate unconfirmed nodes. Local polling gives no fleet-wide deadline.

## Recovery

Prefer keeping both sides in strict mode. Publish a new, higher revision
with valid credentials and the full revocation set. Do not restore an older
state directory. Verify both a fresh authenticated connection and
the rejection of retired credentials before reopening the domain.

If an operator explicitly needs the legacy transport, isolate the domain
and drain work first. Stop both peers, remove the flag from both startup
commands and restart under network restrictions. Verify the legacy path
before restoring older binaries. This step removes transport authentication
and encryption. Never leave one side in strict mode during a rollback.

## Volume admission regression tests

From the repository root on Linux, run
`python3 -B CubeMaster/scripts/management_tls/run.py` with the Go race
detector prerequisites installed. A Go overlay runs the Master admission
fixture against the Cubelet gate over loopback with mTLS on and off. The tests use SQLite
and a counting handler, with no VM or external storage service. The Linux
CubeMaster `test-race` target runs the same checks.

The tests cover creation, hotplug, and resume. A confirmed rejection before
the handler starts allows the Master to release that attempt's reservation.
If the refusal receipt is missing or a status probe fails after dispatch,
the Master must keep the reservation until it can confirm the outcome.
