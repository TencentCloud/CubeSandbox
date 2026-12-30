# Prepare a single-node management TLS trial

Run this tool on a trusted offline workstation. Use a private parent directory
outside the repository. On Unix, set its permissions to `0700`. On Windows,
restrict access with ACLs. Do not share or mount the parent directory.
The tool writes unencrypted private keys and makes no network requests.
It issues credentials for one Master and one node with the
[`namedNodes` profile](../../README.md#bundle-format-for-external-issuers).

## Create and check the first generation

Run all commands from `pkgs/proto` with Go and the module dependencies
available locally. Set `P` to an existing private directory. Replace the
example address with the verified Cubelet address and port. Use a stable
lowercase DNS label for the node.

```sh
go run ./managementauth/cmd/managecert init -out "${P:?}/v1" -cluster trial -node n01 -addr 192.0.2.10:9999
go run ./managementauth/cmd/managecert check -in "$P/v1"
```

A successful command prints `OK`. Each new generation passes the runtime
loader and a mutual TLS handshake over an in-memory pipe.
`check` repeats those checks without opening the signing keys. It cannot verify
remote deployment, the endpoint's actual owner or the process revision history.

Keep `v1/issuer` offline. It contains separate signing keys for the two roles.
Record the approved generation, address, and revocations outside the peers.
Use one publisher and keep approved inputs immutable. Always select the latest
approved input and a fresh output directory.

## Pin the trusted first bundle

Only initialize state for a fresh installation. Pin each role separately.

```sh
go run ./managementauth/cmd/managecert pin -in "$P/v1/master" -role master -out "$P/v1/master.state"
go run ./managementauth/cmd/managecert pin -in "$P/v1/node" -role node -out "$P/v1/node.state"
```

Each command reads only the named peer's directory. Deliver `master/bundle.json`
and `master.state` to CubeMaster. Deliver `node/bundle.json` and `node.state` to
Cubelet. Follow the [directory layout](../../README.md#prepare-the-credentials).
Never transfer the parent directory that contains the signing keys.
Preserve the exact bytes of the pinned bundle. Keep the same state directory
across restarts, moves, and renewals. The command refuses an existing target.
If prior state is missing or damaged, stop and consult the trusted publication
record. Reinitializing from an old bundle could undo revocations.

Now [start both processes](../../README.md#start-both-processes) and
[verify the connection](../../README.md#verify-the-connection) before rotating.

## Rotate the leaf certificates

Use the initial issuer to replace both leaf keys and certificates.

```sh
go run ./managementauth/cmd/managecert rotate -in "$P/v1" -out "$P/v2" -issuer "$P/v1/issuer"
go run ./managementauth/cmd/managecert check -in "$P/v2"
```

Publish only the new bundles in [rotation order](../../README.md#operations).
Keep each peer's existing state. Confirm the new revision on both peers and
repeat the inventory check. Both `rotate` and `move` advance each revision by
one and retain existing revocations.
If omitted, `-issuer` defaults to the input's `issuer` directory. Only `init`
writes this directory. The tool cannot prevent forks from stale inputs.

For a coordinated maintenance window, add `-revoke-previous` to `rotate`
to deny both immediately preceding leaf certificates. This prevents mixed
generations from communicating. Earlier unrevoked leaves remain valid until
expiry. Keep scheduling paused until both peers accept the new generation.

## Check remaining lifetime

The trial roots last seven days. Leaves last up to 24 hours and expire no
later than their roots. Schedule this check against the latest approved
generation before each renewal window.

```sh
go run ./managementauth/cmd/managecert check -in "$P/v2" -min-validity 6h -min-root-validity 48h
```

Both durations default to zero. After the usual validation and handshake,
this example fails if any certificate expires within six hours or either
root expires within 48 hours. Root warnings take precedence. A normal
`rotate` cannot extend root lifetime. Plan a [trust rollover](../../README.md#operations)
before the first root expires.

Once a certificate expires, `check` and `rotate` reject the input. Isolate
the trial and follow the [recovery procedure](../../README.md#recovery).
Preserve the existing state directories and revocation history. This tool
does not recover expired credentials.

## Change an address

Only use `move` if the endpoint changes. Follow the
[address change procedure](../../README.md#change-an-address) before publishing.
This example assumes `v2` is the latest approved generation. It keeps both
leaf certificates and changes the Master's endpoint for `n01`.

```sh
go run ./managementauth/cmd/managecert move -in "$P/v2" -out "$P/v3" -addr 192.0.2.11:9999
go run ./managementauth/cmd/managecert check -in "$P/v3"
```

## Test

Run `go test -race -count=1 ./managementauth/cmd/managecert` from `pkgs/proto`.
The tests exercise independent issuers, rolling leaf rotation, revocation,
address changes, first pinning, invalid inputs, and existing destination refusal.
