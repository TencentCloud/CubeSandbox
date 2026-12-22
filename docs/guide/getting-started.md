# Sandbox Basics

CubeSandbox provides a range of features for running AI agents in sandboxes.

## Run commands and work with files

### Run a shell command

You can run shell commands inside a sandbox.

```python
with Sandbox.create() as sb:
    cmd = "python3 --version && pwd"
    result = sb.commands.run(cmd)
    print(result.stdout)
    print(result.exit_code)
```

### Upload and download files

You can also read and write files directly in the sandbox to pass in data and retrieve results.

```python
with Sandbox.create() as sb:
    sb.files.write("/tmp/input.txt", "Hello, World!")
    sb.commands.run(
        "tr '[:lower:]' '[:upper:]' "
        "< /tmp/input.txt > /tmp/result.txt"
    )
    result = sb.files.read("/tmp/result.txt")

print(result)  # HELLO, WORLD!
```

> See [File operations, directory management, and change notifications](https://github.com/TencentCloud/CubeSandbox/blob/master/sdk/python/README.md#filesystem).

### Pass environment variables

Applications sometimes behave differently depending on their environment variables. Cube lets you set variables when creating a sandbox or running a command.

```python
from cubesandbox import Sandbox

with Sandbox.create(envs={"MODE": "preview"}) as sb:
    cmd = "printenv MODE"
    print(sb.commands.run(cmd).stdout)  # preview

    result = sb.commands.run(
        cmd, envs={"MODE": "release"}
    )
    print(result.stdout)  # release
```

> See [Environment variable scope](./environment-variables.md).
>
> For sensitive values such as API keys, use [credential injection](#use-api-keys-safely).

## Save and share data

Destroying a sandbox deletes its internal data. Use a **[volume](./volume.md)** to keep data for longer.

### Save results to a volume

Create a volume and mount it in a sandbox. The volume retains the data after the sandbox is destroyed.

```python
from cubesandbox import Volume, VolumeMount

vol = Volume.create()
# Save the ID for Volume.connect(volume_id).
print(vol.volume_id)

with Sandbox.create(volume_mounts={"/data": vol}) as sb:
    sb.files.write("/data/result.txt", "Hello, World!")

mount = VolumeMount(vol, read_only=True)
with Sandbox.create(
    volume_mounts={"/data": mount},
) as sb:
    result = sb.files.read("/data/result.txt")
    print(result)  # Hello, World!
```

> Volumes persist independently of sandboxes. Once all sandboxes using a volume have been destroyed and you no longer need its data, you can delete it with `Volume.destroy`.

### Attach a volume at runtime and read it directly

You can mount a volume when the sandbox starts or attach it at any time while the sandbox is running.

You can also read data directly from the volume after the sandbox is destroyed.

```python
with Sandbox.create() as sb:
    sb.attach_volume(vol, "/output")
    sb.files.write("/output/status.txt", "done")

print(vol.read_file("status.txt"))  # done
```

### Connect existing storage

If you already have persistent storage, you can connect it to Cube through **[volume plugins](./volume-plugin.md)**. Cube provides plugins for S3, COS, JuiceFS, and NFS.

> To integrate your own storage system, implement an executable plugin (`binary`) or a gRPC service (`rpc`).

#### Create and manage volumes on an existing storage service

For example, if you already run MinIO, you can configure Cube to use your MinIO deployment as its default storage backend.

```python
vol = Volume.create(driver="s3")

with Sandbox.create(volume_mounts={"/data": vol}) as sb:
    sb.files.write("/data/result.txt", "Hello")
```

#### Mount an existing dataset

Suppose your NFS export contains the following directory.

```
/exports/volumes/
└── dataset-01/
    └── data/  # Application data
        ├── input.csv
        └── model.bin  # Model file
```

Once you have configured the NFS plugin, you can register the volume and mount it directly in the sandbox.

```python
vol = Volume.create("dataset-01", driver="nfs")

with Sandbox.create(volume_mounts={"/data": vol}) as sb:
    print(sb.commands.run("ls /data").stdout)
```

> See [Deploying volumes](./volume.md#_3-deploying-volumes) and [Developing volume plugins](./volume-plugin.md).

## Customize the runtime

Install the runtime dependencies you need, configure your services, and create your own sandbox template.

### Create a template

Cube can create a template from an OCI image. Package your application's dependencies and runtime in a Docker image, then use the resulting template to start services quickly in new sandboxes.

```bash
cubemastercli tpl create-from-image \
  --image "<your-image-url>" \
  --writable-layer-size 1G \
  --expose-port 49983 --expose-port 49999 \
  --expose-port 8080 --probe 49999
```

> See [Create a template from an OCI image](./tutorials/template-from-image.md) and [Add envd to your own image](./tutorials/bring-your-own-image.md).

### Prewarm an application

For complex applications, loading dependencies and models and initializing the workspace each time you create a sandbox can take a long time.

Cube can perform these steps when building the template. A probe waits for the application to become ready, then Cube saves the initialized processes and their memory in the template. New sandboxes can skip initialization and start processing tasks immediately.

```bash{5}
cubemastercli tpl create-from-image \
  --image registry.example.com/my-service:latest \
  --writable-layer-size 1G \
  --expose-port 49983 --expose-port 8080 \
  --probe 8080 --probe-path /readyz
```

> See [Prewarm an application service](./tutorials/prewarm-template-service.md).

### Adjust CPU, memory, and disk capacity

Tasks submitted by different users may require different amounts of CPU, memory, and disk space.

| Task | CPU | Memory | Disk |
|---|---:|---:|---:|
| Run a simple Python script | 1 core | 1 GB | 5 GB |
| Compile a large codebase | 4 cores | 8 GB | 20 GB |
| Process a large dataset | 8 cores | 16 GB | 100 GB |

These tasks use **exactly the same software environment and differ only in their resource requirements**.

Fixing resource sizes at template creation would mean maintaining a separate template for each configuration or wasting resources by using a large template for every task.

Cube lets you scale up resources as needed when creating sandboxes from the same template. Specify the CPU, memory, and disk capacity, and Cube allocates the requested resources automatically.

```python
with Sandbox.create(
    cpu_count=4000,
    memory_mb=4096,
    rootfs_size="20Gi",
) as sb:
    print(sb.commands.run("df -h /").stdout)
```

> See [Increase sandbox resources at creation time](./dynamic-cpu-memory-resize.md).


## Interact with the outside world

Sandboxes often need to communicate with external systems. Cube supports several ways to do this.

### Expose a web service

If your application generates an HTML page or chart, or provides an HTTP service, you may want users to preview it directly in a browser.

Cube lets you expose a service running inside the sandbox by declaring its port in the template.

```python
# Build the template with --expose-port 8080.
with Sandbox.create() as sb:
    sb.commands.run("mkdir -p /tmp/preview")
    sb.files.write(
        "/tmp/preview/index.html",
        "<h1>Hello, World!</h1>",
    )
    sb.run_code("""
from subprocess import DEVNULL, Popen
server = Popen(
    ["python3", "-m", "http.server", "8080",
     "--directory", "/tmp/preview"],
    stdin=DEVNULL, stdout=DEVNULL, stderr=DEVNULL,
)
""")

    # Print both the domain and IP URLs.
    proxy = "http://<CubeProxy server IP>"
    print(f"Domain: http://{sb.get_host(8080)}/")
    print(f"IP: {proxy}/sandbox/{sb.sandbox_id}/8080/")
    input("Press Enter to close the sandbox when done.")
```

> See [Declare a service port](./sandbox-to-sandbox.md#template-build-declare-the-service-port), [Access a sandbox by path](./https-and-domain.md#path-based-quick-access-no-dns-cert), and [Require an access token](./restrict-public-access.md).

### Control outbound network access

If a task only needs to fetch data from one site, disable default internet access and add the site's domain to the allowlist.

```python
with Sandbox.create(
    allow_internet_access=False,
    network={"allow_out": ["example.com"]},
) as sb:
    result = sb.commands.run("curl -fsS https://example.com/")
    print(result.stdout)
```

> See [Allow domains, IP addresses, ports, and protocols](./network-policy.md#allow-out).

### Restrict access while a task is running

Suppose an AI agent needs to run Python code submitted by a user.

- During setup, the agent needs internet access to install dependencies with `pip install`.
- Once the dependencies are ready, **disable internet access to reduce the risk of user code sending data to external services**.

Use `update_network` to change network permissions while the sandbox is running.

```python{6-8}
with Sandbox.create() as sb:
    # Step 1. Install dependencies with internet access.
    sb.commands.run("pip install pandas")

    # Step 2. Disable default internet access.
    sb.update_network({
        "allow_internet_access": False
    })

    # Step 3. Run the user's code.
    sb.run_code("import pandas as pd")
```

> Cube supports complex network policies. See [Network policies](./network-policy.md).

### Use API keys safely

Suppose you are building an AI agent platform and need agents to call a large language model API from inside a sandbox.

The simplest approach is to pass the API key as an environment variable.

```python
with Sandbox.create(envs={"API_KEY": "sk-xxxxxxxx"}) as sb:
    ...
```

User-submitted or AI-generated code running in the sandbox could then expose the key by calling `print(os.environ["API_KEY"])`.

For sensitive information, Cube recommends [credential injection](./security-proxy.md) to **automatically add the API key after the request leaves the sandbox**.

```python{16-21}
import os
from cubesandbox import Action, Inject, Match, Rule

host = "api.example.com"
key = os.environ["SERVICE_API_KEY"]
auth = Inject("Authorization", f"Bearer {key}")
rule = Rule(
    name="read_status",
    match=Match(
        host=host, sni=host, scheme="https", port=443,
        method=["GET"], path="/status",
    ),
    action=Action(allow=True, inject=[auth]),
)

with Sandbox.create(
    allow_internet_access=False,
    network={"rules": [rule]},
) as sb:
    cmd = f"curl -fsS https://{host}/status"
    print(sb.commands.run(cmd).stdout)
```

The `curl` command runs without the key. The proxy adds the `Authorization` header only to requests that match the rule.

> See [Credential injection](./security-proxy.md#credential-injection) and [Application runtime trust](./security-proxy.md#application-runtime-trust).

### Connect two sandboxes

Sandboxes may need to communicate to share work.

- Run a web service in sandbox A and automated tests in sandbox B.
- Serve a model in sandbox A and call it from an agent in sandbox B.
- Run the backend in sandbox A and the frontend in sandbox B.

In addition to sharing data through storage, Cube supports direct communication between sandboxes.

> See [HTTP requests and direct TCP connections between sandboxes](./sandbox-to-sandbox.md).

## Manage the sandbox lifecycle

### Snapshots, rollback, pause, and resume

Before changing code or installing dependencies, take a **snapshot** to save the sandbox's current memory and filesystem state.

The sandbox continues running. If a change or the resulting state is unexpected, **roll back** to the state captured in the snapshot.

While waiting for user confirmation, **pause** the sandbox to release CPU and memory. Once the user confirms, **resume** the sandbox to continue where you left off.

```python
# Save the current state.
snap = sb.create_snapshot()

# Roll back without changing the sandbox ID.
sb.rollback(snap.snapshot_id)

# Pause to free up CPU and memory.
sb.pause()

# Resume and reconnect using the same ID.
sb = Sandbox.connect(sb.sandbox_id)
```

> See [Snapshots, rollback, and cloning](./snapshot-rollback-clone.md) and [Manual pause and resume](./lifecycle.md#_2-explicit-pause-and-resume).

### Idle timeout and automatic resume

By default, a sandbox created by Cube keeps running until you destroy it.

In a multi-turn conversation with an AI agent, you cannot predict when the next user request will arrive. Keeping the sandbox running while you wait consumes CPU and memory.

You can set an idle timeout so Cube automatically pauses the sandbox to release resources and resumes it when the next request arrives.

```python
sandbox = Sandbox.create(
    timeout=300,  # Trigger on_timeout after 5 idle minutes
    lifecycle={
        "on_timeout": "pause",  # Default is "kill"
        "auto_resume": True,     # Resume on the next request
    },
)
```

> See [Timeouts, auto-pause, and auto-resume](./lifecycle.md#_4-timeouts-auto-pause-and-auto-resume).

### Restart a sandbox after a failure

A sandbox may exit unexpectedly, for example when it runs out of memory. A service inside the sandbox can also crash.

Cube lets you configure automatic restarts to help keep your services running.

- **Sandbox failure.** Cube attempts to restart the sandbox if it crashes, its main process exits with a nonzero status, or it exits because it ran out of memory.
- **Application failure.** If only the web service crashes or stops responding while the main process keeps running, the restart policy alone cannot detect the failure. Use a probe to check the service periodically and trigger a sandbox restart after a specified number of consecutive failures.

```python
with Sandbox.create(
    restartPolicy="OnFailure",
    restartBackoff={"maxRestarts": 3},
    livenessProbe={
        "httpGet": {"port": 8080, "path": "/health"},
        "periodSecond": 10,
        "failureThreshold": 3,
    },
) as sb:
    ...
```

> See [Restart policies, backoff, and liveness probes](./lifecycle.md#_4-restart-after-exit).

## More features

- [Interactive PTY terminals](./e2b-compatibility.md) support live input, resizing, and reconnecting.
- Let agents call tools running in a sandbox through [MCP Gateway](./mcp-gateway.md).
- Receive [webhook notifications](./webhooks.md) when sandboxes, templates, snapshots, or volumes change state.
- Use [postStart and preStop hooks](./tutorials/template-from-image.md#configure-container-lifecycle-hooks) to initialize a workspace at startup and save progress before shutdown.
- Use [template aliases](./template-aliases.md) to switch template versions without changing the name your application uses.
- Limit bandwidth, packet rates, and disk I/O with [sandbox QoS](./qos.md).
- Inspect, pause, resume, or destroy sandboxes in bulk with the [Web UI](./webui.md) or [CLI](./cli-tools.md).
- Diagnose process exits, failed requests, and slow starts with [sandbox logs](./sandbox-logs.md) and [distributed tracing](./tracing.md).
- Track CPU, memory, and network usage with [resource metrics](./resource-metrics.md) and [network metrics](./network-metrics.md). Follow the [monitoring guide](./observability.md) to set up alerts.
- Integrate Cube with [LangChain](./integrations/langchain.md), [LangGraph](./integrations/langgraph.md), [OpenAI Agents SDK](./integrations/openai-agents-sdk.md), or [Google ADK](./integrations/google-adk.md).
