# Session credentials for CubeEgress

This optional host service runs on the same node as the trusted SDK runner and
CubeEgress. Use it when a tool needs a nonempty token in its environment, but
only particular HTTPS destinations should see the value. It uses the existing
Cubelet mapping of sandbox ID to policy ID and rule name to rule ID. No new
secret field passes through the public API, microVM or policy shared memory.

## Start the broker

Run from `CubeEgress/` on Python 3.11+ with `pip install -r broker/requirements.txt`.
Install the Python SDK from `../sdk/python` in the runner environment. Install
only the KMS client you use. For example with boto3 and an existing symmetric key:

```python
import os
import boto3
from broker.kms import AWS, Envelope
from broker.vault import Vault
from broker.proxy import serve

vault = Vault(
    "/var/lib/cube-broker/vault.db", Envelope(AWS(boto3.client("kms"), os.environ["KEY_ARN"]))
)
if __name__ == "__main__":
    os.umask(0o007)
    serve(vault)
```

Use a private 0700 database directory. Pre-create `/run/cube-broker` owned by
the broker, with setgid and traversal for the CubeEgress worker group only.
Mount this directory read-only at the same path in the proxy container. **Only
trusted proxy workers may connect**: the Unix socket authenticates the proxy,
which overwrites sandbox, generation and destination headers. Do not publish it
over TCP or mount it in a guest. Provide a private temporary directory for Git
uploads and bound disk use. Use the updated image on every participating node
before issuing sessions. Existing images do not understand broker rules.

Other wrappers are `GCP(KeyManagementServiceClient(), crypto_key_name)`,
`Azure(CryptographyClient(...))` with an RSA key and `Transit(hvac_client, name)`
for HashiCorp Vault. Each version gets a fresh AES-256-GCM key; changing the
workspace, credential name or version invalidates the authenticated data.
The runner authenticates operators, selects the workspace and provisions keys.
Never expose the Python management functions or token endpoint settings to guests.

## Issue a session

In the trusted runner, construct a `Vault` against the same database and KMS.
For example, `read_secret()` below is your operator's secret source:

```python
from broker.session import Session

for name in ("primary", "secondary"):
    vault.put(
        "team",
        name,
        {
            "kind": "environment_variable",
            "value": read_secret(name),
            "allowed_hosts": ["api.example.org"],
            "injection_location": {"header": True, "body": True},
        },
    )
session = Session(
    "team", {"TOKEN_A": "primary", "TOKEN_B": "secondary"}, allow_package_managers=True
)
vm = session.create(
    vault,
    ["api.example.org", "public.example.org"],
    denied=["private.example.org"],
    ttl=600,
    template="my-template",
)
try:
    vm.commands.run('curl -fsS -H "Authorization: Bearer $TOKEN_B" https://api.example.org/me')
finally:
    session.fence(vault, vm)
    vm.kill()
```

This reserves rule names `broker-<32 lowercase hex digits>-<index>`. The host
selects the node and binds the ID returned by `Sandbox.create`; requests fail
closed until binding completes. Only use this on a runner that controls sandbox
creation, networking and lifecycle. Denies precede allows. `allow_package_managers`
adds a fixed list of HTTPS registry and mirror hosts, not arbitrary CDNs. Only
DNS-learned HTTPS port 443 traffic is eligible. `['*']` in network hosts and
in credential `allowed_hosts` are independent. A wildcard credential allows
any eligible destination the guest chooses to receive the token; prefer exact
hosts. A reachable but unauthorized destination gets the literal placeholder.

Placeholders use 32 random bytes per variable. The proxy matches literal
substrings, including decoded Basic authorization, but excludes routing and
framing headers. Body substitution is opt-in, for uncompressed JSON strings
and form values. The matcher retains partial tokens between chunks. Generic
requests are bounded to 8 MiB before and after rewriting and buffered before
forwarding to compute length. Values must be printable UTF-8 up to 4096 bytes.
Signed requests that derive a signature locally from the key, binary uploads
above that limit, upgrades and WebSockets require another route.

## Lifecycle and Git

* `vault.put(workspace, name, new_record)` rotates for subsequent requests;
  `put(..., None)` revokes sessions using that credential. `archive(workspace)`
  fences the workspace. Already forwarded requests cannot be recalled. Use
  `vault.events(workspace, after=id)` for paginated metadata only. Neither
  request text nor issued values are exported. This does not sanitize another
  application's logs or prevent a trusted destination from echoing credentials.
* `mcp_oauth` and `environment_variable` records accept `oauth` with `token_url`,
  `client_id`, `client_secret`, `refresh_token` and top-level `expires_at` in Unix
  seconds. An empty `value` or expiry within 60 seconds triggers renewal. For
  `kind='wag'`, set `audience`, supply `issuer=jwt_issuer(key, issuer, key_id)`
  from `broker.identity` to `Vault`, and configure the receiver to verify the
  Ed25519 public key, issuer, audience, subject and expiry (at most 300s).
* For a Git session, put a separate `github_repository` record with `value`,
  `repo='owner/project'`, `allowed_hosts=['github.com']` and optionally
  `allowed_push_refs=['refs/heads/team/*']`. Pass its name as `github_repository=`
  to `Session` and explicitly allow `github.com` in `create`. That host is
  reserved for this one repository. `session.checkout(vm, 'owner/project')`
  clones without putting credentials in the URL. Smart HTTP discovery and POST
  endpoints are exact. No redirects, deletion, tags or signed push commands.
  Use upstream branch protection for non-fast-forward checks. Quotas per binding
  are 2 GiB uploaded and 8 GiB downloaded, counting HTTP body bytes.
* Use `snapshot = session.snapshot(vault, vm)` before sharing a checkout and
  `next_session, next_vm = session.restore(vault, snapshot.snapshot_id, hosts)`
  for a fresh generation. Fence **before** raw rollback, destruction or migration.
  Native SDK lifecycle calls do not invoke these hooks. SQLite is node-local;
  cross-node restores need a new binding and provisioned target vault.

## Verify

Run `python -m unittest discover -s broker/tests` with `trustme` installed.
The tests use local TLS and Unix sockets, fake KMS clients and synthetic tokens.
For `tests/route.sh`, use an isolated OpenResty container with `curl`, mount
`CubeEgress` read-only at `/src`, and mount an ephemeral self-signed certificate
for `api.test` and its key at `/fixture/cert` and `/fixture/key`. Run
`sh /src/broker/tests/route.sh` with networking disabled.
