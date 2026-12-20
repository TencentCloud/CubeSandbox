<p align="center">
  <strong>@cubesandbox/sdk</strong> — Node.js / TypeScript SDK for CubeSandbox
</p>

<p align="center">
  <a href="https://github.com/TencentCloud/CubeSandbox"><img src="https://img.shields.io/badge/CubeSandbox-GitHub-blue" alt="CubeSandbox" /></a>
  <a href="../../LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-green" alt="Apache 2.0" /></a>
  <img src="https://img.shields.io/badge/Node.js-18%2B-blue" alt="Node.js 18+" />
  <img src="https://img.shields.io/badge/version-0.9.0-orange" alt="v0.9.0" />
  <a href="https://www.npmjs.com/package/@cubesandbox/sdk"><img src="https://img.shields.io/npm/v/%40cubesandbox/sdk" alt="npm version" /></a>
</p>

---

`@cubesandbox/sdk` is the official Node.js / TypeScript SDK for
[CubeSandbox](https://github.com/TencentCloud/CubeSandbox). It provides a
Promise-based interface to create sandboxes, execute code, run shell commands,
manage files, and control the full sandbox lifecycle — including pause/resume
with memory snapshot. It matches the Python SDK's surface with idiomatic
JavaScript naming (camelCase, `async`/`await`).

## Install from npm

Install the published [`@cubesandbox/sdk` package](https://www.npmjs.com/package/@cubesandbox/sdk):

```bash
npm install @cubesandbox/sdk
```

Requires Node.js 18 or newer (uses the built-in fetch/FormData/Blob and the
`undici` HTTP dispatcher). Ships dual ESM + CommonJS builds with TypeScript
type definitions.

## Quick Start

Set the required environment variables:

```bash
export CUBE_API_URL=http://<your-cubeapi-host>:3000
export CUBE_TEMPLATE_ID=<your-template-id>

# Required for remote access (bypasses DNS for *.cube.app)
export CUBE_PROXY_NODE_IP=<your-cubeproxy-node-ip>
```

Run your first sandbox:

```ts
import { Sandbox } from "@cubesandbox/sdk";

const sb = await Sandbox.create();
try {
  const result = await sb.runCode("1 + 1");
  console.log(result.text); // "2"
} finally {
  await sb.kill();
}
```

With TypeScript 5.2+ / Node 20+ you can use explicit resource management so the
sandbox is destroyed automatically:

```ts
await using sb = await Sandbox.create();
const result = await sb.runCode("1 + 1");
console.log(result.text); // "2"
```

## Features

### Execute code

```ts
import { Sandbox } from "@cubesandbox/sdk";

const sb = await Sandbox.create();

// Simple expression
let result = await sb.runCode("x = 42\nx * 2");
console.log(result.text); // "84"

// Capture stdout
result = await sb.runCode('print("hello")');
console.log(result.logs.stdout); // ["hello\n"]

// Stream output in real time
await sb.runCode("for i in range(3): print(i)", {
  onStdout: (msg) => console.log("out:", msg.text),
});

await sb.kill();
```

`runCode` and `commands.run` both accept a `timeoutMs` (with `timeout` as a
millisecond alias for E2B parity; `timeoutMs` wins when both are given). Omit it
for no timeout. **The two APIs interpret it differently:**

- **`runCode`** — a pure **idle / read** timeout: the timer resets on every
  chunk received, so a long-running task that keeps producing output is never
  cut off; only a stream that goes silent for longer than `timeoutMs` aborts.
- **`commands.run`** — the same client-side idle reset **plus** the value is
  sent to envd as `Connect-Timeout-Ms`, which envd enforces as a **hard
  wall-clock deadline** for the whole command. So a command is aborted once it
  either goes silent for longer than `timeoutMs` **or** runs longer than
  `timeoutMs` in total — whichever comes first (this matches the Python SDK).
  Use a larger `timeoutMs` (or none) for genuinely long-running commands.

```ts
// runCode: aborts only if the sandbox produces no output for 30s straight.
await sb.runCode("long_running_job()", { timeoutMs: 30_000 });

// commands.run: aborts after 30s of silence OR 30s total wall-clock.
await sb.commands.run("./build.sh", { timeoutMs: 30_000 });
```

### Run shell commands

```ts
const result = await sb.commands.run("echo hello cube");
console.log(result.stdout); // "hello cube\n"
console.log(result.exitCode); // 0
```

When `user` is omitted the SDK sends requests as `root` for compatibility with
envd versions that reject process/file requests without an explicit user.

### Persistent variables within a sandbox

Variables assigned in one `runCode` call persist for the lifetime of the
sandbox — no separate context object needed:

```ts
await sb.runCode("x = 100");
const result = await sb.runCode("x + 1");
console.log(result.text); // "101"
```

### Pause & resume

```ts
const sb = await Sandbox.create();

// Pause — preserves memory snapshot, polls until state=paused
await sb.pause(); // wait=true, timeoutMs=30000 by default
await sb.pause({ wait: false }); // fire-and-forget
await sb.pause({ timeoutMs: 60000, intervalMs: 500 }); // custom poll params

// Resume by connecting — auto-resumes a paused sandbox
const sb2 = await Sandbox.connect(sb.sandboxId);
```

### MCP gateway (preview)

Pass the E2B-compatible `mcp` option to start an MCP gateway inside the sandbox. It needs a template that ships `mcp-gateway`; when `template` is omitted, the alias `mcp-gateway` is tried first (override with `CUBE_MCP_TEMPLATE_ID` or `mcpTemplateId`), then `CUBE_TEMPLATE_ID` if that template does not exist. `TemplateNotFoundError` is thrown when neither exists. See [MCP Gateway](../../docs/guide/mcp-gateway.md).

```ts
const sb = await Sandbox.create({ mcp: { duckduckgo: {}, time: {} } });
const url = sb.getMcpUrl();            // streamable HTTP endpoint
const token = await sb.getMcpToken();  // send as "Authorization: Bearer <token>"
```

### Network policy

Combine these options inside `network`:

- **IP** — `allowOut` / `denyOut` accept IPv4 addresses and CIDRs.
  `allowOut` also accepts `<ip>:<port>:tcp|udp` and `<ip>:icmp`.
- **Domains** — `allowOut` accepts names and `*.` wildcards on HTTP/80 and
  HTTPS/443, or `<domain>:<port>:http|https` for a single port.
- **L7** — `rules` for host / path / SNI matching, audit, and credential
  injection using the typed `Rule` / `Match` / `Action` / `Inject` shapes.
- **Inbound Host** — `maskRequestHost` customizes the Host CubeProxy forwards
  to user services; `${PORT}` expands to the requested sandbox port.

```ts
const sb = await Sandbox.create({
  network: { maskRequestHost: "localhost:${PORT}" },
});
```

```ts
import { Sandbox, type Rule } from "@cubesandbox/sdk";

const rules: Rule[] = [
  {
    name: "deepseek_api",
    match: {
      scheme: "https",
      host: "api.deepseek.com",
      method: ["POST"],
      path: "/v1/chat",
      sni: "api.deepseek.com",
    },
    action: {
      allow: true,
      audit: "metadata",
      inject: [
        { header: "Authorization", format: "Bearer ${SECRET}", secret: "sk_xxxxxxxx" },
      ],
    },
  },
];

const sb = await Sandbox.create({
  allowInternetAccess: false,
  network: { allowOut: ["*.deepseek.com:443:https"], rules },
});
await sb.runCode("import requests; requests.post('https://api.deepseek.com/v1/chat')");
```

On creation and `updateNetwork`, only domains in `allowOut` (including
port-scoped domains) require `allowInternetAccess: false` or `0.0.0.0/0` in
`denyOut`. Allow and deny `rules` can match Host or SNI without this
restriction and do not add a deny-all entry.

`match.port` requires `scheme`. Without `port`, steering and allow rules use
HTTP/80 or HTTPS/443 (both if `scheme` is omitted). A deny without `port`
also matches other ports already steered for that scheme, or all steered
ports if `scheme` is omitted. To deny only HTTPS/443, set `scheme: "https"`
and `port: 443`. A `match.host` port suffix cannot replace `match.port`: it
requires `scheme` and must equal `match.port` or, if omitted, the scheme default.

`match.host` is optional. An IPv4 address, including `/32` or a port suffix,
requires explicit `scheme: "http"` (case-insensitive). `match.sni` accepts
domains and wildcards with `scheme: "https"` or no scheme, never IP addresses
or CIDRs. Omit `sni` for HTTP. These restrictions do not apply to `allowOut`.

All hosts in a sandbox must use the same scheme on a given
steered port. The single address `0.0.0.0` (including `/32` and scoped forms)
is reserved and cannot be an `allowOut` or rule target.

On each port, domain specificity selects **between** `allowOut` and `rules`:
exact name, then longest matching wildcard suffix, then catch-all. Ties go
to `rules`. Once `rules` wins, the first full match in list order decides;
a deny or no full match rejects the request without fallback. An exact `allowOut` name beats
a broader wildcard deny. When `allowOut` wins, HTTPS passes through by SNI.

`action.inject` can send credentials **in cleartext** on allowed HTTP requests.
On allowed HTTPS requests, injection requires TLS interception (MITM) and
a Host matching the SNI. TLS passthrough never injects headers.

For a valid HTTP Host or HTTPS domain SNI, if neither `rules` nor a domain
grant wins, CubeEgress checks the original destination IP and TCP port
against explicit IP grants in `allowOut`, then sandbox `denyOut` (including
built-in private network denies), and otherwise allows the request.
`allowInternetAccess: false` acts like `0.0.0.0/0` in `denyOut`.

HTTPS without valid domain SNI is denied by default. It can pass through
only if no rule covers that HTTPS port and a separate IP grant in `allowOut`
covers the original destination IP and TCP port. Only CubeVS enforces global denies.

#### E2B per-host request transforms (compat shape)

For drop-in compatibility with E2B's per-host request transforms,
`network.rules` also accepts a host-keyed mapping. Each `transform.headers`
entry becomes a CubeEgress L7 rule with `action.inject` for that host.
The same HTTP and HTTPS injection conditions apply:

```ts
const sb = await Sandbox.create({
  network: {
    denyOut: ["0.0.0.0/0"],
    rules: {
      "api.example.com": [{ transform: { headers: { "X-Header": "Content" } } }],
    },
  },
});
```

Pass either a list of `Rule` (typed) **or** a host-keyed mapping (E2B-shaped)
on a single `create` call — not both.

### Filesystem

```ts
// Read & write
await sb.files.write("/tmp/hello.txt", "Hello, world!");
console.log(await sb.files.read("/tmp/hello.txt")); // "Hello, world!"
const png = await sb.files.read("/tmp/chart.png", { format: "bytes" }); // Uint8Array

// Batch write
await sb.files.writeFiles([
  { path: "/tmp/a.txt", data: "aaa" },
  { path: "/tmp/b.txt", data: new Uint8Array([98, 98, 98]) }, // bytes also accepted
]);

// Directory operations
await sb.files.makeDir("/tmp/mydir");
const entries = await sb.files.list("/tmp");
const info = await sb.files.stat("/tmp/hello.txt");
console.log(await sb.files.exists("/tmp/hello.txt")); // true
await sb.files.rename("/tmp/hello.txt", "/tmp/renamed.txt");
await sb.files.remove("/tmp/renamed.txt");

// Watch for changes
const watcher = await sb.files.watchDir("/tmp");
for await (const event of watcher) {
  console.log(event.name, event.type); // e.g. "a.txt" "EVENT_TYPE_CREATE"
  break;
}
watcher.close();
```

### PTY (interactive terminal)

Start an interactive login shell over a pseudo-terminal, stream its raw output,
and drive it with keystrokes / resizes — mirrors the Python SDK's `sandbox.pty`.

```ts
// Start a PTY (defaults to `/bin/bash -i -l`, TERM=xterm-256color)
const handle = await sb.pty.create({ rows: 24, cols: 80 });
console.log("pty pid:", handle.pid);

// Feed it input (string or bytes)
await handle.sendStdin("echo hello\n");
await handle.resize({ rows: 40, cols: 120 });

// Stream raw output as it arrives (each chunk is a Uint8Array)
const decoder = new TextDecoder();
for await (const chunk of handle) {
  process.stdout.write(decoder.decode(chunk));
  if (/* your exit condition */ false) break;
}

// …or drain to completion with a callback and get the exit code
const exitCode = await handle.wait((chunk) => process.stdout.write(chunk));

// Detach without killing (reattach later with sb.pty.connect(pid))
handle.disconnect();
const reattached = await sb.pty.connect(handle.pid);

// Ad-hoc control by pid without holding a handle
await sb.pty.sendStdin(handle.pid, "exit\n");
await sb.pty.resize(handle.pid, { rows: 50, cols: 132 });
await sb.pty.kill(handle.pid); // → boolean (false if it no longer exists)
```

### Snapshots, clone, rollback

```ts
const snap = await sb.createSnapshot(); // POST /sandboxes/:id/snapshots

const { snapshots, nextToken } = await Sandbox.listSnapshots({
  sandboxId: sb.sandboxId,
  limit: 100,
});

const deleted = await Sandbox.deleteSnapshot(snap.snapshotId); // DELETE /templates/:id?snapshot_only=true
// `deleted` is false when the snapshot no longer exists; a name may be passed
// instead of an ID. Only snapshots are matched, never templates; several
// same-named snapshots throw (HTTP 409), so use the `snap-` ID.

await sb.rollback(snap.snapshotId); // POST /sandboxes/:id/rollback

const clones = await sb.clone(3, { concurrency: 3 });
```

`deleteSnapshot` accepts a snapshot ID or name and resolves to `true`/`false`
depending on whether the snapshot existed. `clone` snapshots the sandbox,
creates `n` sandboxes from it (capped by `concurrency`), then deletes the
ephemeral snapshot. If any create fails, all successful siblings are killed
and the first error is re-thrown.

```ts
// One server-side call: the backend snapshots sb once and derives N copies.
const forks = await sb.fork({ count: 3, timeoutMs: 60_000 });
for (const f of forks) {
  if (f instanceof Sandbox) await f.runCode("print('alive')");
  else console.error(f); // that fork's Error
}
```

`fork` returns exactly `count` entries (`Sandbox | Error`), so partial success
keeps copies without throwing. `count` is 1..100 (default 1); `timeoutMs` is the
per-fork idle TTL in milliseconds. Only whole-request failures throw (e.g. 404
unknown sandbox, 409 source not forkable yet).

### Volumes

Persistent volumes survive sandbox lifecycles and are mounted at creation via
the e2b-style `volumeMounts` mapping (`{ mountPath: volume }`):

```ts
import { Sandbox, Volume, VolumeMount, VolumeInUseError, VolumeNotFoundError } from "@cubesandbox/sdk";

// driver is optional: when omitted the backend uses its first configured
// volume plugin (e2b compatible). name is optional too — when omitted the
// server generates a UUID used as both name and volume ID.
const vol = await Volume.create({ name: "my-data", driver: "cos" }); // POST /volumes
console.log(vol.volumeId, vol.token);

const volumes = await Volume.list(); // GET /volumes (no tokens)
const info = await Volume.getInfo("my-data"); // GET /volumes/:id (includes token)
const reconnected = await Volume.connect("my-data"); // e2b compatible; wraps getInfo

const sb = await Sandbox.create({
  volumeMounts: {
    "/workspace": vol, // Volume instance…
    "/cache": "shared-cache", // …or a volume-ID string
    "/dataset": new VolumeMount(vol, { readOnly: true }), // read-only (Cube extension)
  },
});

await sb.kill();
await Volume.destroy("my-data"); // DELETE /volumes/:id — true, or false when already gone
```

Deleting a volume does not auto-detach it: destroy the sandboxes using it
first, otherwise the server refuses with a `VolumeInUseError` (HTTP 409):

```ts
try {
  await Volume.destroy("my-data");
} catch (err) {
  if (err instanceof VolumeInUseError) {
    // still mounted — destroy the sandboxes using it first
  } else {
    throw err;
  }
}
```

`VolumeInfo`'s `toString`/`console.log` output masks `token` (a data-plane
credential) — read the field directly when the actual value is needed.

To pass opaque plugin input, use the explicit new creation method. The API and
selected plugin must support this feature; existing `Volume.create` calls remain
on `/volumes`.

```ts
const volume = await Volume.createWithPrivateData({
  name: "my-data",
  driver: "my-storage",
  privateData: JSON.stringify({ bucket: "my-bucket", prefix: "work/", cred_ref: "account-7" }),
}); // POST /v2/volumes
```

This method requires CubeAPI, every serving CubeMaster, and Cubelet at
**0.8.0 or newer**, a plugin that supports this protocol, and the Node SDK at
**0.8.0 or newer**. `privateData` must be valid
UTF-8 of at most 1024 bytes, contain no NUL, and contain no characters outside
the BMP. Invalid surrogate pairs and supplementary-plane characters are
rejected before any request. Empty strings are forwarded. API versions without
`/v2/volumes` return an error without a legacy fallback. The returned `Volume`
uses the existing query, delete and sandbox mount APIs.

Upgrade order: check or upgrade the Controller/Node plugins for Create input A
and Attach/Destroy state B, upgrade **all CubeMasters serving volume operations**,
then deploy the new CubeAPI and begin using this method. A new API connected to
an old Master can return 201 while silently dropping A; the old Master also omits
B on Destroy. The SDK does not detect this mixed-version deployment. Keep compatible
Masters serving existing A/B-dependent volumes during any rollback. See the
[plugin upgrade guide](../../docs/guide/volume-plugin.md#private_data-upgrade-order).

### List & health check

```ts
console.log(await Sandbox.health()); // { status: "ok" }
console.log(await Sandbox.list()); // list of running sandboxes
console.log(await Sandbox.listV2()); // v2 E2B view: running and paused only
```

### Templates

```ts
import { Template } from "@cubesandbox/sdk";

const templates = await Template.list();
const build = await Template.build({ image: "python:3.11-slim" });
const detail = await Template.get("tpl-xxxxxxxxxxxxxxxxxxxxxxxx");
await Template.delete("tpl-xxx");
```

## Configuration

| Environment Variable | Required | Default | Description |
|---|:---:|---|---|
| `CUBE_API_URL` | | `http://127.0.0.1:3000` | CubeAPI management plane address (defaults to localhost) |
| `CUBE_API_KEY` | remote | — | Management-plane API key → `Authorization: Bearer` (falls back to `E2B_API_KEY`; omitted when unset) |
| `CUBE_TEMPLATE_ID` | ✅ | — | Template ID for sandbox creation |
| `CUBE_PROXY_NODE_IP` | remote | — | CubeProxy node IP, bypasses DNS for `*.cube.app` |
| `CUBE_PROXY_PORT_HTTP` | | `80` | CubeProxy HTTP port |
| `CUBE_PROXY_SCHEME` | | `http` | Data-plane scheme; normalized to `http` / `https` (unknown values → `https` when port is 443, else `http`) |
| `CUBE_SANDBOX_DOMAIN` | | `cube.app` | Sandbox domain suffix |
| `CUBE_MCP_TEMPLATE_ID` | | `mcp-gateway` | Template tried first when `mcp` is set and no template is given; falls back to `CUBE_TEMPLATE_ID` if it does not exist |

You can also pass a `Config` (or plain options object) directly:

```ts
import { Config, Sandbox } from "@cubesandbox/sdk";

const config = new Config({
  apiUrl: "http://10.0.0.1:3000",
  templateId: "tpl-xxxxxxxxxxxxxxxxxxxxxxxx",
  proxyNodeIp: "10.0.0.1",
});
const sb = await Sandbox.create({ config });
console.log((await sb.runCode("2 ** 10")).text); // "1024"
```

Or, for convenience, pass the connection settings inline on `create` (handy
when talking to different CubeAPIs from the same process):

```ts
const sb = await Sandbox.create({
  apiUrl: process.env.CUBE_API_URL,
  templateId: process.env.CUBE_TEMPLATE_ID, // alias for `template`
  proxyNodeIp: process.env.CUBE_PROXY_NODE_IP,
});
```

Precedence for these settings is: **inline field > `config` > `CUBE_*` env
var**. Inline fields accepted by `create`: `apiUrl`, `proxyNodeIp`,
`proxyPort`, `proxyScheme`, `sandboxDomain`, `requestTimeoutMs`, and
`templateId` (alias for `template`).

## API Reference

### `Sandbox` — static methods

| Method | Description |
|---|---|
| `Sandbox.create(options?)` | `POST /sandboxes` — create a new sandbox (optional `cpuCount` in **millicores** — e.g. `4000` = 4 vCPUs — and `memoryMb` in MiB to scale up within template `[cpu, maxCpu]` / `[memory, maxMemory]`; optional `rootfsSize` Kubernetes quantity in 512 MiB steps up to 1 PiB, e.g. `"20Gi"`, to expand writable rootfs on create) |
| `Sandbox.connect(sandboxId, options?)` | `POST /sandboxes/:id/connect` — connect (auto-resumes if paused) |
| `Sandbox.list(config?)` | `GET /sandboxes` — list running sandboxes (v1) |
| `Sandbox.listV2(config?)` | `GET /v2/sandboxes` — list running and paused sandboxes (v2 E2B view) |
| `Sandbox.health(config?)` | `GET /health` — service health check |
| `Sandbox.listSnapshots(options?)` | `GET /snapshots` — list snapshots (paginated) |
| `Sandbox.deleteSnapshot(idOrName, options?)` | `DELETE /templates/:id?snapshot_only=true` — delete a snapshot by ID or name, returns `boolean` |

### `Volume` — static & instance methods

| Method | Description |
|---|---|
| `Volume.create(options?)` | `POST /volumes` — create a volume (`name`/`driver` optional) |
| `Volume.createWithPrivateData(options)` | `POST /v2/volumes` — create with required `privateData` string |
| `Volume.list(options?)` | `GET /volumes` — list volumes (no tokens) |
| `Volume.getInfo(volumeId, options?)` | `GET /volumes/:id` — get one volume, includes `token` |
| `Volume.connect(volumeId, options?)` | e2b-compatible connect (wraps `getInfo`) |
| `Volume.destroy(volumeId, options?)` | `DELETE /volumes/:id` — `true`, or `false` when already gone |
| `vol.readFile(path, options?)` | Read a file directly from the object store (`format`: `text` / `bytes` / `stream`) |
| `vol.list(path, options?)` | List directory entries (`depth` 1–3, default 1) |
| `vol.getInfo(path, options?)` | Get file or directory metadata (`VolumeEntryStat`, with `defaulted` field set) |
| `vol.exists(path, options?)` | `true` if path exists (`false` on 404) |

Direct volume content reads use `POST /volumes/:id/content-url` and send presigned URLs straight to the object store (read-only; `writeFile`, `makeDir`, `updateMetadata`, and `remove` throw an error):

- **Errors**: missing paths throw `VolumePathNotFoundException`; a missing volume during content calls throws an error matching both `VolumePathNotFoundException` and `VolumeNotFoundError` (`VolumeNotFoundException`); HTTP 401/403 from CubeAPI or the object store throws `AuthenticationException`; unsupported drivers (HTTP 501/500), rate limits (HTTP 429), store/network failures, and invalid listing parameters throw `VolumeException`.
- **`exists(path)`**: returns `false` on any 404 (both a missing path and a missing volume, matching e2b).
- **Metadata (`defaulted`)**: `VolumeEntryStat.defaulted` lists every field filled with a default when the store has no `x-amz-meta-*` metadata (`mode` `0o640` for files / `0o750` for directories, `uid`/`gid` `0`, `atime`/`ctime` copied from `mtime`, and Unix epoch `mtime` for implicit prefix-only directories).
- **Listing limits**: `depth` must be between `1` and `3`, and a single `list()` scans at most `10,000` keys across at most `20` pages.

### `Sandbox` — instance methods

| Method | Description |
|---|---|
| `sb.runCode(code, options?)` | `POST /execute` — execute code, returns `Execution` |
| `sb.getInfo()` | `GET /sandboxes/:id` — get sandbox state and metadata |
| `sb.isRunning(options?)` | Report if the sandbox is running — checks control-plane state first, probes envd `/health` only when running/unknown; returns `boolean` (`false` on unreachable/transport errors) |
| `sb.pause(options?)` | `POST /sandboxes/:id/pause` — pause sandbox |
| `sb.resume(timeout?)` | `POST /sandboxes/:id/resume` — resume (deprecated, use `connect`) |
| `sb.setTimeout(timeout)` | `POST /sandboxes/:id/timeout` — set sandbox idle timeout |
| `sb.updateNetwork(network?)` | `PUT /sandboxes/:id/network` — replace the entire egress policy, including `allowInternetAccess` |
| `sb.kill()` | `DELETE /sandboxes/:id` — destroy sandbox |
| `sb.createSnapshot(name?)` | `POST /sandboxes/:id/snapshots` — create a snapshot |
| `sb.rollback(snapshotId)` | `POST /sandboxes/:id/rollback` — roll back to a snapshot |
| `sb.clone(n?, options?)` | Snapshot + create ×n + cleanup |
| `sb.fork(options?)` | `POST /sandboxes/:id/fork` — server-side fork, per-fork `Sandbox \| Error` |
| `sb.getHost(port)` | Return virtual hostname `{port}-{id}.{domain}` |
| `sb.commands` / `sb.files` / `sb.pty` | Shell / filesystem / PTY namespaces (see below) |

### `sb.files` — Filesystem

| Method | Description |
|---|---|
| `read(path, options?)` | Download file content via `GET /files`; `options.format` is `text` (default) / `bytes` / `blob` / `stream` (e2b-compatible) |
| `write(path, data, options?)` | Upload via `POST /files` (octet-stream, multipart fallback) |
| `writeFiles(files, options?)` | Batch write, stops on first error, returns count |
| `list(path)` | List directory entries |
| `stat(path)` | File/directory metadata |
| `exists(path)` | `true` if path exists (stat; envd `not_found` returns `false`, a killed sandbox throws `SandboxNotFoundError`) |
| `makeDir(path)` | Create directory |
| `rename(old, new)` | Move/rename |
| `remove(path)` | Delete file or directory |
| `watchDir(path)` | Stream filesystem events → async-iterable `Watcher` |

### `sb.commands` — Shell commands

| Method | Description |
|---|---|
| `commands.run(cmd, options?)` | Run a shell command over envd's Connect process API; returns `{ stdout, stderr, exitCode }`. Options: `user`, `cwd`, `envs`, `timeoutMs`/`timeout` (see [timeout semantics](#execute-code)) |

### `sb.pty` — Pseudo-terminals

| Method | Description |
|---|---|
| `pty.create(size, options?)` | Start a PTY (`/bin/bash -i -l`) → `PtyHandle`. Options: `user`, `cwd`, `envs`, `timeoutMs` (envd deadline + client idle abort, default 60000) |
| `pty.connect(pid, options?)` | Reattach to a running PTY → `PtyHandle` |
| `pty.kill(pid, requestTimeoutMs?)` | `SIGKILL` a PTY → `boolean` (`false` if not found) |
| `pty.sendStdin(pid, data, requestTimeoutMs?)` | Write input (string or bytes) to a PTY |
| `pty.resize(pid, size, requestTimeoutMs?)` | Resize a running PTY |

`PtyHandle` is an async-iterable of `Uint8Array` output chunks with: `pid`,
`exitCode`, `error`, `wait(onData?)` → exit code, `disconnect()` (detach without
killing), and per-handle `kill()` / `sendStdin(data)` / `resize(size)`.

### `Template` — static methods

| Method | Description |
|---|---|
| `Template.list(options?)` | `GET /templates` — list all templates |
| `Template.get(templateId, options?)` | `GET /templates/:id` — template detail + build history |
| `Template.build(options)` | `POST /templates` — build a new template from a container image |
| `Template.rebuild(templateId, options?)` | `POST /templates/:id` — rebuild an existing template |
| `Template.getBuildStatus(templateId, buildId, options?)` | `GET /templates/:id/builds/:buildId/status` — poll build status |
| `Template.getBuildLogs(templateId, buildId, options?)` | `GET /templates/:id/builds/:buildId/logs` — fetch build logs |
| `Template.delete(templateId, options?)` | `DELETE /templates/:id` — delete a template permanently |

### `Execution` object

| Property | Type | Description |
|---|---|---|
| `.text` | `string \| undefined` | Final expression value (main result) |
| `.logs.stdout` | `string[]` | All stdout lines |
| `.logs.stderr` | `string[]` | All stderr lines |
| `.error` | `ExecutionError \| null` | Exception info if execution failed |
| `.results` | `Result[]` | All result events |

## DNS bypass (remote access)

When running outside the CubeSandbox node, `*.cube.app` cannot be resolved by
the OS DNS. Set `CUBE_PROXY_NODE_IP` to route all data-plane connections
directly to that IP while preserving the virtual `Host` header for CubeProxy
routing — the Node equivalent of `curl --resolve host:port:ip`, implemented
with a custom `undici` dispatcher.

```
Without CUBE_PROXY_NODE_IP:
  SDK → OS DNS (*.cube.app) → CubeProxy

With CUBE_PROXY_NODE_IP:
  SDK → TCP direct to CUBE_PROXY_NODE_IP:80
        Host: 49999-{sandboxID}.cube.app (preserved for routing)
```

When `CUBE_PROXY_SCHEME=https`, the TLS SNI / certificate name is also pinned
to the virtual `*.cube.app` host (not the proxy IP), so CubeProxy's TLS routing
and certificate validation keep working through the IP override.

## Development

```bash
npm install
npm run build       # tsup → dist (ESM + CJS + .d.ts)
npm run typecheck   # tsc --noEmit
npm test            # vitest (unit tests, no live service required)
```

Live integration tests are gated behind `CUBE_RUN_INTEGRATION=1` and require a
running CubeAPI:

```bash
export CUBE_RUN_INTEGRATION=1
export CUBE_API_URL=http://<your-cubeapi-host>:3000
export CUBE_TEMPLATE_ID=<your-template-id>
export CUBE_PROXY_NODE_IP=<your-cubeproxy-node-ip>
npm test
```

## License

Apache-2.0 © 2026 Tencent Inc.
