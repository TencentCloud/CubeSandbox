# Network Policy

Control outbound network access for a Cube Sandbox. Three modes are set at
creation time — default deny, CIDR allowlist, CIDR denylist — and a fourth
example changes the policy of a sandbox that is already running.

## 1. Background

**Cube Sandbox** is a lightweight MicroVM platform compatible with the
[E2B SDK](https://e2b.dev). The host enforces global and sandbox egress
policies at the MicroVM's TAP device.

```
Sandbox VM
    │  outbound packet
    ▼
Cubelet tap network layer  ◄── policy applied here
    │  allowed
    ▼
Public internet / internal network
```

## 2. Policy Modes

These are **sandbox defaults, not complete isolation**. A `global_allow_out`
match permits direct access, bypassing sandbox rules and CubeEgress L7
filtering, audit logging, and credential injection. Otherwise, an enabled
`global_deny_out` match overrides sandbox allows. Only the remaining traffic
uses the sandbox policy, where allows take precedence over denies.

Platform DNS normally relies on global TCP/UDP 53 grants. Explicit custom
IPv4 resolvers automatically get sandbox exceptions for TCP/UDP 53, subject
to global policy. Adding a domain rule does not grant resolver access.

### Mode 1 — No Internet (`network_no_internet.py`)

The sandbox denies outbound traffic by default. Global grants and custom DNS
exceptions still apply.

```python
Sandbox.create(
    template=template_id,
    allow_internet_access=False,
)
```

### Mode 2 — Allowlist (`network_allowlist.py`)

The sandbox allows the listed CIDRs and denies other traffic by default.

```python
Sandbox.create(
    template=template_id,
    allow_internet_access=False,
    network={
        "allow_out": ["10.0.0.53/32", "10.0.1.0/24"],
    },
)
```

### Mode 3 — Denylist (`network_denylist.py`)

The sandbox denies the listed CIDRs and allows other traffic by default.
Check for overlapping grants before relying on a deny to protect a metadata
endpoint or internal subnet.

```python
Sandbox.create(
    template=template_id,
    allow_internet_access=True,
    network={
        "deny_out": ["169.254.0.0/16", "10.0.0.0/8"],
    },
)
```

### Mode 4 — Update a running sandbox (`network_dynamic_update.py`)

Replace the sandbox's egress policy while it is running, without losing
its filesystem or process state. Use this when an agent must be granted a
destination partway through a task, or must lose one as soon as a step finishes.

```python
sandbox.update_network(
    network={"allow_out": ["8.8.8.8/32"], "allow_internet_access": False}
)
```

It takes the whole policy as one object, `allow_internet_access` included,
matching E2B's `update_network`. `Sandbox.create` keeps that flag as a separate
argument because E2B's create does the same — the asymmetry is upstream's, and
following it is what lets code written against either SDK work unchanged.

Two things set this apart from the create-time modes:

- **It is a replacement, not a patch.** A key you leave out is cleared, so
  `sandbox.update_network(network={"allow_internet_access": False})` clears
  the sandbox allowlist but leaves global grants and custom DNS exceptions intact.
- **It reaches connections that are already open.** A connection the new policy
  no longer permits is reset, rather than surviving until the peer closes it.
  This is what makes revocation take effect rather than merely apply to future
  connections.

This is a CubeSandbox extension, so the example uses the `cubesandbox` SDK
(`sandbox.updateNetwork(...)` in Node, `sandbox.UpdateNetwork(...)` in Go).

The script walks five scenarios, in order: an IP allow list, a live connection
carried across a revoking update, a domain allow list, revoking a domain seen
from the address it taught, and switching on L7 interception mid-run. Unlike
E2B — where `network.rules` is create-only — L7 rules can be changed on a
running sandbox.

The fourth is worth calling out. A domain rule does not filter by name at
connect time: DNS replies are learned, and the addresses they carry become
allow entries carrying the record's TTL. Revoking the rule retires those
entries immediately, without waiting for the TTL to expire. Probe the resolved
address to verify revocation, and make sure no other rule grants access to it.

## 3. Policy Summary

| Mode | `allow_internet_access` | `network` key | Sandbox policy |
|------|------------------------|---------------|--------|
| No internet | `False` | _(none)_ | Deny by default |
| Allowlist | `False` | `allow_out` | Allow listed CIDRs, otherwise default deny |
| Denylist | `True` | `deny_out` | Deny listed CIDRs, otherwise default allow |
| Dynamic update | either | any of the above | Replaces the policy of a running sandbox, resetting connections it no longer permits |

## 4. Prerequisites

- A running Cube Sandbox deployment
- Python 3.8+
- A reachable guest resolver and probe destinations not covered by global
  policy or custom DNS grants. For `network_dynamic_update.py`, override
  `GRANTED_IP`, `OTHER_IP`, or `PROBE_PORT` if TCP/53 is already allowed.

```bash
pip install -r requirements.txt
```

## 5. Quick Start

### Step 1 — Create a Template

```bash
cubemastercli tpl create-from-image \
  --image cube-sandbox-int.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
  --writable-layer-size 1G \
  --expose-port 49999 \
  --expose-port 49983 \
  --probe 49999
```

> **Image registry:** Use `cube-sandbox-int.tencentcloudcr.com` (international)
> or `cube-sandbox-cn.tencentcloudcr.com` (mainland China).

Note the `template_id` printed on success.

### Step 2 — Configure Environment Variables

```bash
cp .env.example .env
# edit .env and fill in E2B_API_URL and CUBE_TEMPLATE_ID
```

Or export directly:

```bash
export E2B_API_KEY=e2b_000000
export E2B_API_URL=http://<your-node-ip>:3000
export CUBE_TEMPLATE_ID=<template-id>
```

### Step 3 — Run an Example

```bash
# Default-deny sandbox
python network_no_internet.py

# Allowlist: allow specific CIDRs, deny by default
python network_allowlist.py

# Denylist: deny specific CIDRs, allow by default
python network_denylist.py

# Grant, then revoke, a destination on a running sandbox
python network_dynamic_update.py
```

These probes check individual endpoints. A failed request alone does not
prove a policy denial: DNS or the service itself may be unavailable.

Expected output for `network_no_internet.py`:

```
example.com HTTPS probe failed: True
local execution ok
```

Expected output for `network_denylist.py`:

```
public internet: 200
metadata endpoint probe failed: True
denylist network ok
```

## 6. How It Works

Cube Sandbox translates the `network` parameter into a `CubeVSContext` struct
that is passed to Cubelet when the VM is created:

| SDK parameter | Cubelet field | Sandbox policy |
|---------------|---------------|-------------|
| `allow_internet_access=False` | `AllowInternetAccess=false` | Deny by default |
| `network.allow_out` | `AllowOut` (CIDR list) | Allow matching destinations |
| `network.deny_out` | `DenyOut` (CIDR list) | Drop matching destinations |
| `update_network(...)` | `UpdateNetworkPolicy` | Converge the live policy maps, then re-evaluate established connections |

The host enforces global and sandbox L3/L4 policies at the MicroVM's TAP
device. CubeEgress handles L7 rules for traffic redirected to the proxy.

## 7. Troubleshooting

| Symptom | Likely Cause | Fix |
|---------|-------------|-----|
| Sandbox cannot reach expected address | Wrong allowlist CIDR or global deny | Check the target IP against both policies |
| Metadata endpoint still reachable | Missing deny or overlapping allow | Check global and sandbox grants as well as `deny_out` |
| `Template not found` | Wrong template ID | Run `cubemastercli tpl list` |
| `Connection refused` | CubeAPI not reachable | Check `E2B_API_URL` and port 3000 |
| `update_network` returns 409 | Sandbox is paused or already gone | Resume it first; a paused sandbox has no live policy to update |
| A domain does not resolve with `allow_internet_access=False` | A domain rule does not grant access to the DNS server | Check TCP/UDP 53 for the guest's resolver. Platform DNS normally uses global `allow_out`; explicit custom DNS gets sandbox grants subject to global deny rules. |

## 8. Directory Structure

```
network-policy/
├── README.md                  # This file
├── network_no_internet.py     # Mode 1: default-deny sandbox
├── network_allowlist.py       # Mode 2: outbound CIDR allowlist
├── network_denylist.py        # Mode 3: outbound CIDR denylist
├── network_dynamic_update.py  # Mode 4: change the policy of a running sandbox
├── env_utils.py               # .env loader utility
├── requirements.txt           # Python dependencies
└── .env.example               # Environment variable template
```
