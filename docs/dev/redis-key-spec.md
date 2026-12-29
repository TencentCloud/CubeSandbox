# Redis Key Naming Convention

> Scope: the Redis instance shared by CubeOps, CubeMaster, and CubeProxy; CubeAPI must follow this convention when it onboards in the future.

## 1. Overview

Multiple CubeSandbox services (CubeOps, CubeMaster, CubeProxy, and potentially CubeAPI in the future) share the same Redis instance. To prevent key collisions, accidental deletes/overwrites, and to enable `SCAN`-based governance and auditing, every Redis key must follow a unified namespace convention.

**Core principles**:

- Bare entity IDs as top-level keys are forbidden.
- All keys must be produced by each service's **unified key-builder module**; scattered literal concatenation is forbidden.
- Cross-service shared data uses the `shared` namespace; changes require multi-side coordination.

## 2. Naming format

```
cube:{ver}:{scope}:{resource}[:{sub}...]:{id}
```

| Segment | Meaning | Values |
| --- | --- | --- |
| `cube` | Fixed product prefix, prevents collisions with third-party keys | constant `cube` |
| `ver` | Schema version; bump on **breaking** value-structure changes | currently `v1` |
| `scope` | Ownership namespace (by ownership/sharing, not by language) | see §3 |
| `resource[:sub]` | Business entity, lowercase, colon-separated | e.g. `node:metric`, `instance:info` |
| `id` | Entity ID (sandboxID, nodeID, taskID, etc.) | must not be omitted |

**Example**: `cube:v1:shared:sandbox:proxy:7c8fbcd45ffe450fb8f7fb223ad45507`

## 3. Scope enumeration

| scope | Meaning | Readers / writers |
| --- | --- | --- |
| `master` | CubeMaster-private data | CubeMaster only |
| `proxy` | CubeProxy-private data | CubeProxy only |
| `api` | CubeAPI-private data (reserved) | CubeAPI only |
| `shared` | Cross-service contract | multiple services |

Keys under `shared` are cross-service contracts: adding, renaming, or changing the data structure requires **all readers and writers to change in lockstep**; no single service may change unilaterally.

## 4. Mandatory rules

1. **Centralized construction**: CubeMaster uses [`CubeMaster/pkg/base/rediskey/rediskey.go`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeMaster/pkg/base/rediskey/rediskey.go); CubeProxy uses [`CubeProxy/lua/redis_keys.lua`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeProxy/lua/redis_keys.lua). When adding a new key, register a builder there first (or in the CubeAPI equivalent), then call it from business code.
2. **Explicit TTL**: cache keys must set a TTL; keys whose lifecycle is managed by an explicit business `DEL` (e.g. sandbox routes) default to no TTL. A fallback TTL is only allowed when there is a refresh path, or when the TTL exceeds the entity's maximum lifetime.
3. **Reserved semantic segments** (use when adding locks, idempotency keys, etc.):
   - Distributed lock: `cube:v1:{scope}:lock:{resource}:{id}`
   - Idempotency key: `cube:v1:{scope}:idemp:{resource}:{id}`
4. **Governance friendly**: keys of the same kind must be enumerable via `SCAN cube:v1:{scope}:{resource}:*`; do not embed a variable ID in the middle of the prefix in a way that breaks bulk matching.
5. **Version evolution**: bump `ver` only on breaking value-structure changes; adding Hash fields or extending fields does not require a bump.
6. **ID safety**: the `id` segment must not contain unescaped `:`; validate entity IDs before construction to prevent key injection and unauthorized reads.

## 5. Registered key catalog

The following are the standard keys currently registered in the system (`v1`). New business keys must be added here.

| Meaning | Key pattern | Type | scope | Writer | Reader | TTL |
| --- | --- | --- | --- | --- | --- | --- |
| Node resource metrics | `cube:v1:master:node:metric:{nodeID}` | Hash | master | CubeMaster | CubeMaster | refresh-style (heartbeat, default 600s) |
| Node live endpoint table | `cube:v1:shared:node:endpoint` | Hash | shared | CubeOps | CubeProxy | none (`HSET` on register/heartbeat, `HDEL` on node delete) |
| Sandbox proxy route | `cube:v1:shared:sandbox:proxy:{sandboxID}` | Hash | shared | CubeMaster | CubeProxy | none (lifecycle via `DEL`) |
| Sandbox route owner (host port) | `cube:v1:master:sandbox:route-owner:hostport:{id\|ip}:{node}:{hostPort}` | String | master | CubeMaster | CubeMaster | none (taken over on eviction; best-effort release on pause/resume/delete; see below) |
| Sandbox route owner (VM IP) | `cube:v1:master:sandbox:route-owner:vmip:{id\|ip}:{node}:{sandboxIP}` | String | master | CubeMaster | CubeMaster | none (taken over on eviction; best-effort release on pause/resume/delete; see below) |
| Sandbox, node, and template invalidation events | `cube:v1:master:sandbox:route:events` | Stream | master | CubeMaster | CubeMaster | MAXLEN ~ 100000 |
| Instance info | `cube:v1:master:instance:info:{insID}` | Hash | master | CubeMaster | CubeMaster | none |
| Describe task result | `cube:v1:master:task:describe:{taskID}` | Hash | master | CubeMaster | CubeMaster / external | 86400s (configurable) |
| Instance metadata (reserved) | `cube:v1:master:instance:meta:{...}` | string / list | master | CubeMaster | CubeMaster | none |
| Sandbox timeout and wake policy | `cube:v1:shared:sandbox:lifecycle:meta` | Hash | shared | CubeMaster | CubeMaster (also serves policy lookups for Cubelet) | none (lifecycle via `HDEL`) |
| Proxy admin endpoint registry | `cube:v1:shared:cube_proxy:registry` | Hash | shared | CubeProxy | CubeMaster (route-cache purge) | no key TTL |
| Proxy replica heartbeats | `cube:v1:shared:cube_proxy:heartbeat` | Sorted Set | shared | CubeProxy | CubeMaster (route-cache purge) | no key TTL; scores are heartbeat times in Unix milliseconds |
| Sandbox op lock (pause/resume/delete) | `cube:v1:master:lock:sandbox:{sandboxID}` | String | master | CubeMaster | CubeMaster | SET NX EX by op: pause **180s**, resume/delete **120s**, other **60s**; unlock = token-matched Lua GET+DEL (no renew) |

`sandbox:route:events` reuses one stream for the following invalidation hints:

| `event_type` | Fields | Local effect |
| --- | --- | --- |
| absent (legacy) | required `sandbox_id` | Expire the sandbox route cache entry |
| `node_deleted` | required `node_id`, optional `node_ip` | Evict the node and its local routes |
| `template_cache_invalidate` | required `template_id` (one ID per entry) | Invalidate that template/snapshot's metadata and affected template query caches |

`origin` is the publishing replica ID; consumers skip their own events. It remains optional for legacy compatibility. Unrecognized event types retain the legacy `sandbox_id` fallback.

Each CubeMaster process uses ordinary `XREAD` with its own cursor, **not a consumer group**, so hints are independently consumed rather than divided among replicas. Existing sandbox/node and template/snapshot deletion notifications remain unchanged. Alias/state updates, including build-time alias publication, invalidate locally and queue the existing `template_cache_invalidate` message once per actually affected template ID only when metadata changes and the transaction commits successfully. An alias transfer sends separate single-ID messages for the new and previous holders. Repeating requests that leave `display_name`, `status`, and `last_error` unchanged, or clearing an already-empty alias, does not broadcast; **not every template write broadcasts**. `PublishTemplateCacheInvalidate` itself only queues a hint; its callers invalidate locally. Template receive callbacks only remove local caches: they neither write the database nor republish.

Hints remain best-effort: a full local queue drops them, Redis publication failures are not retried, and `XADD MAXLEN ~ 100000` bounds retention. Sandbox convergence still relies on `common.sandbox_cache_ttl` (default `1m`, negative disables natural expiry) and proxy-key checks. Template caches retain the existing `common.template_cache_ttl` (default `1m`) and ±10% jitter behavior; lost hints rely on expiration or a successful refresh. This is **eventual consistency**, not synchronous cross-replica read-after-write: neither a one-TTL bound nor convergence within 15 seconds under arbitrary failures is guaranteed. The stream provides no durable delivery or global ordering guarantee for database updates.

**Upgrade all CubeMaster writers** to obtain alias-change broadcasts. Consumers with the template stream support introduced in #2997 already recognize these single-ID hints, but older writers do not publish alias changes. Versions without template stream support rely on their existing TTLs; rolling-upgrade traffic can still read stale metadata.

### 5.1 Hash field conventions

**`node:metric`** (node metrics)

| field | Meaning |
| --- | --- |
| `ins_id` | Node ID |
| `update_at` | Metric update time |
| `quota_cpu_usage` | CPU quota usage (milli-cpu) |
| `quota_mem_mb_usage` | Memory quota usage (MB) |
| `mvm_num` | VM count |
| `nic_queues` | NIC queue count |
| `data_disk_usage_per` / `storage_disk_usage_per` / `sys_disk_usage_per` | Disk usage (%) |

**`node:endpoint`** (live node endpoint table, cross-service contract)

| field | Meaning |
| --- | --- |
| `{nodeID}` | Current dialable `HostIP` of the compute node (written by CubeOps on register/heartbeat and removed on node delete) |

**`sandbox:proxy`** (sandbox route, cross-service contract)

| field | Meaning |
| --- | --- |
| `HostID` | Stable compute node ID (optional for legacy entries; used by CubeMaster and CubeProxy to resolve the live node IP dynamically, falling back to `HostIP` when absent) |
| `HostIP` | Host IP recorded when the route was written (fallback when `HostID` is absent or unresolved) |
| `SandboxIP` | Sandbox internal IP (optional) |
| `CreatedAt` | Creation time |
| `AllowPublicTraffic` | Whether the public URL is accessible without a traffic token |
| `TrafficAccessToken` | Private public-URL access token (optional) |
| `MaskRequestHost` | Host template CubeProxy forwards to user services (optional; `${PORT}` expands per request) |
| `{containerPort}` | Container port → host mapped port (dynamic field) |

**`instance:info`** (instance info)

See the `redis` tags on `InstanceInfoMap` in [`CubeMaster/pkg/base/types/redis.go`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeMaster/pkg/base/types/redis.go).

**`task:describe`** (async task)

| field | Meaning |
| --- | --- |
| `task_id` | Task ID |
| `status` | Task status |
| `error_code` | Error code |
| `error_message` | Error message |

**`sandbox:lifecycle:meta`** (authoritative policy, shared namespace)

| field | Meaning |
| --- | --- |
| `{sandboxID}` | JSON-encoded `SandboxLifecycleMeta`: timeout, automatic pause/wake policy, policy ID and timing projection (see [`CubeMaster/pkg/lifecycle/schema.go`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeMaster/pkg/lifecycle/schema.go)). Node-local inbound activity is not written to Redis. |

## 6. TTL policy

| Key type | Policy | Notes |
| --- | --- | --- |
| `node:metric` | Refresh-style TTL | `EXPIRE` after each heartbeat write (default 600s); live nodes keep refreshing, offline nodes auto-expire |
| `node:endpoint` | No TTL | Maintained by CubeOps: `HSET` on node register and every heartbeat, `HDEL` on node deletion. CubeProxy caches lookups in `ngx.shared.local_cache` with a fixed 10s TTL (not renewed on hit) |
| `sandbox:proxy` | No TTL | Written by CubeMaster on create and on every resume; pause and eviction remove its dial fields (`SandboxIP` and the port mappings) and keep the rest; lifecycle managed by CubeMaster `DEL` on teardown. **Do not** set a TTL shorter than the max sandbox lifetime |
| `sandbox:route:events` | MAXLEN ~ | Trimmed on each `XADD` (~100000); invalidation hints are not archived |
| `sandbox:route-owner:*` | No TTL | Every address is indexed twice: under `id:{HostID}` and under `ip:{HostIP}` as written in the route, because CubeProxy dials `node:endpoint[HostID]` and falls back to `HostIP`. A claim through either index evicts the old owner, so a stale route is caught whether the node came back on a new IP or another node took over the old IP. When one live node moves to a new IP and another live node takes over the old one, a sandbox on the first node can be evicted by a claim on the second: it answers 502 until its route is rewritten (pause and resume it, or recreate it), never reaching the wrong sandbox. Indexes written on create/resume; an evicting sandbox overwrites the entry it takes over. Pause, delete, and a resume that drops an address release the sandbox's own entries with a compare-and-delete Lua script. Release is best-effort: a failed DEL is logged, so a claim can survive until the next write or a manual cleanup. No TTL by design — a paused sandbox can outlive any fixed TTL and a stale claim is harmless (the eviction check verifies the owner still routes to the address) |
| `task:describe` | Fixed TTL | `EXPIRE` on write, default 86400s (`describe_task_expire_time`) |
| `instance:info` / `instance:meta` | No TTL | Managed per instance lifecycle; may be augmented later |
| `sandbox:lifecycle:meta` | No TTL | Written on sandbox create, `HDEL` on destroy |
| `lock:sandbox` | SET NX EX (op-specific) | Crash/leak safety net only; normal unlock is token-safe Lua (`GET` must match holder token before `DEL`). TTLs: pause **180s**, resume/delete **120s**, default **60s** (`CubeMaster/pkg/sandboxlock`). No renew. |
| Cache keys (future) | TTL required | Must be declared on write and registered in this document |

## 7. Per-service implementation

### CubeOps (Go)

- Node endpoint sync: [`internal/nodemanagement/nodemetric/node_snapshot_store.go`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeOps/internal/nodemanagement/nodemetric/node_snapshot_store.go) maintains `cube:v1:shared:node:endpoint` alongside node snapshots (`HSET` on register/heartbeat, `HDEL` on node delete)

### CubeMaster (Go)

- Key builders: [`pkg/base/rediskey`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeMaster/pkg/base/rediskey/rediskey.go)
- Business read/write: [`pkg/localcache`](https://github.com/tencentcloud/CubeSandbox/tree/master/CubeMaster/pkg/localcache), [`pkg/instancecache`](https://github.com/tencentcloud/CubeSandbox/tree/master/CubeMaster/pkg/instancecache)
- Sandbox lifecycle lock: [`pkg/sandboxlock`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeMaster/pkg/sandboxlock/lock.go)
- Config (`redis:` block): `node_metric_ttl_sec` (node-metric TTL in seconds)
- Route writes on every create and resume, eviction, the pause strip and owner-index release run single-key Lua scripts (`EVAL`). Redis must allow scripting: if `EVAL` is disabled or denied by ACL, create and resume fail.

### CubeProxy (OpenResty / Lua)

- Key builders: [`lua/redis_keys.lua`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeProxy/lua/redis_keys.lua)
- Business reads: [`lua/sandbox_backend.lua`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeProxy/lua/sandbox_backend.lua), [`lua/utils.lua`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeProxy/lua/utils.lua)
- CubeProxy resolves `HostID` via `cube:v1:shared:node:endpoint` with a fixed 10s local cache TTL, falling back to `HostIP` when `HostID` is absent or unresolved
- CubeProxy reads sandbox routes and node endpoints; its registration worker writes only replica endpoints and heartbeats for CubeMaster's route-cache purge. These are not sandbox activity signals.

### CubeAPI (Rust, reserved)

CubeAPI does not use Redis today. If it onboards in the future, it must follow:

- Private data: `cube:v1:api:{resource}:{id}`
  - Session: `cube:v1:api:session:{token}`
  - Rate limit: `cube:v1:api:ratelimit:{apikey}`
  - Config cache: `cube:v1:api:setting:{setting_key}`
- Shared data: reuse `cube:v1:shared:*`; never create prefix-less keys
- Implement a key-builder module equivalent to CubeMaster / CubeProxy

## 8. Adding a new key

1. Register the key pattern, data type, scope, readers/writers, and TTL in §5 of this document.
2. Add a builder function in the service's key-builder module (Go `rediskey` / Lua `redis_keys`).
3. If `shared` scope, update all readers and writers together and add integration tests.
4. Confirm `SCAN cube:v1:{scope}:{resource}:*` enumerates correctly.

---

## Appendix: Legacy key crosswalk

The table below maps pre-standardization keys to the keys defined in this convention. Use it when investigating legacy data, logs, or ops scripts. **New code must use only the standard keys on the right.**

| Meaning | Legacy key (deprecated) | Standard key | Type | scope |
| --- | --- | --- | --- | --- |
| Node resource metrics | `{nodeID}` (bare ID) | `cube:v1:master:node:metric:{nodeID}` | Hash | master |
| Sandbox proxy route | `bypass_host_proxy:{sandboxID}` | `cube:v1:shared:sandbox:proxy:{sandboxID}` | Hash | shared |
| Instance info | `cube_instance_info:{insID}` | `cube:v1:master:instance:info:{insID}` | Hash | master |
| Describe task result | `describetask:{taskID}` | `cube:v1:master:task:describe:{taskID}` | Hash | master |
| Instance metadata | `instance:metadata:{...}` | `cube:v1:master:instance:meta:{...}` | string / list | master |
