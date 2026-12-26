---
title: CloudWeGo Eino Integration Guide
author: lilong555
date: 2026-12-13
tags:
  - integration
  - eino
  - agent
lang: en-US
---

# CloudWeGo Eino Integration Guide

Run the tool step of a [CloudWeGo Eino](https://github.com/cloudwego/eino) agent in a CubeSandbox MicroVM.
Eino dispatches a `summarize` call on the host. Python in the sandbox groups three CSV order lines by item and returns the totals as JSON.
The example supplies a fixed assistant message so you can reproduce the call without a model or model credentials.

## Set up Cube and Go

Follow the [single-node quickstart](../quickstart.md) through template creation. Before creating the template, run `cubeopscli --address 127.0.0.1 --port 3010 node list` on the control node and wait for a healthy worker. Use the `sandbox-code` template or another image with `/bin/bash`, Python 3 and envd exposed on port `49983`. Wait for `READY` and copy the template ID.

Run these commands on the Cube host with CubeAPI on port `3000` and CubeProxy listening on HTTP port `80`.

```bash
export CUBE_API_URL=http://127.0.0.1:3000
export CUBE_TEMPLATE_ID='<your-ready-template-id>'
export CUBE_PROXY_NODE_IP=127.0.0.1
export CUBE_PROXY_PORT_HTTP=80
```

CubeAPI handles creation and deletion. Commands reach envd through CubeProxy.
For a remote deployment, set the API URL and proxy IP separately. The Go SDK preserves the virtual host `49983-<sandboxID>.cube.app` when dialing the proxy IP. Set `CUBE_SANDBOX_DOMAIN` for a custom domain and `CUBE_API_KEY` when [authentication](../authentication.md) is enabled.

Install Go 1.22 or later on the host. The example uses Eino v0.9.24 and the [CubeSandbox Go SDK](https://github.com/TencentCloud/CubeSandbox/tree/master/sdk/go) v0.9.1.

```bash
mkdir eino-cube
cd eino-cube
go mod init example.com/eino-cube
go get github.com/cloudwego/eino/components/tool/utils@v0.9.24 \
  github.com/cloudwego/eino/compose@v0.9.24 \
  github.com/tencentcloud/CubeSandbox/sdk/go@v0.9.1
```

## Register the tool

`utils.InferTool` derives the input schema from the Go struct and returns a `tool.InvokableTool`.
If your agent already sums orders locally, keep the tool name, description and input type and switch the handler.

```diff
- t, err := utils.InferTool("summarize", description, summarizeLocal)
+ t, err := utils.InferTool("summarize", description, summarize)
```

If `cfg` is your existing `adk.ChatModelAgentConfig`, register the tool with `cfg.ToolsConfig.Tools = append(cfg.ToolsConfig.Tools, t)` before constructing the agent. The standalone demo calls `compose.ToolsNode` directly. The CSV travels in the command's `ORDERS` environment variable, keeping tool input out of the shell script.

## Run the example

Save this as `main.go`.

```go
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	cube "github.com/tencentcloud/CubeSandbox/sdk/go"
)

var timeout = flag.Duration("timeout", 10*time.Second, "command deadline")
var fail = flag.Bool("fail", false, "send a malformed quantity")

type Orders struct {
	CSV string `json:"csv" jsonschema:"required"`
}

const aggregate = `python3 - <<'PY'
import collections, csv, io, json, os
totals = collections.Counter()
for item, quantity in csv.reader(io.StringIO(os.environ["ORDERS"])):
    totals[item] += int(quantity)
print(json.dumps(totals, sort_keys=True))
PY`

func summarize(ctx context.Context, in Orders) (output string, err error) {
	client := cube.NewClient(cube.NewConfigFromEnv())
	defer client.Close()
	sb, err := client.Create(ctx, cube.CreateOptions{
		Timeout:             cube.DurationPtr(time.Minute),
		AllowInternetAccess: new(bool),
	})
	if err != nil {
		return "", err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if e := sb.Kill(cleanup); e != nil {
			err = errors.Join(err, fmt.Errorf("kill %s: %w", sb.SandboxID, e))
		}
	}()
	log.Printf("sandbox=%s", sb.SandboxID)

	cmd, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	result, err := sb.Commands().Run(cmd, aggregate, cube.CommandOptions{
		Envs: map[string]string{"ORDERS": in.CSV},
	})
	if err != nil {
		return "", err
	}
	if result.ExitCode != 0 {
		return "", fmt.Errorf("exit %d: %s", result.ExitCode, result.Stderr)
	}
	return strings.TrimSpace(result.Stdout), nil
}

func main() {
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	t, err := utils.InferTool("summarize", "Sum quantities by item from item,quantity CSV rows without a header", summarize)
	if err != nil {
		log.Fatal(err)
	}
	node, err := compose.NewToolNode(ctx, &compose.ToolsNodeConfig{Tools: []tool.BaseTool{t}})
	if err != nil {
		log.Fatal(err)
	}

	args := `{"csv":"tea,2\ncoffee,3\ntea,5"}`
	if *fail {
		args = `{"csv":"tea,invalid"}`
	}
	msg := schema.AssistantMessage("", []schema.ToolCall{{
		ID: "orders-1", Type: "function",
		Function: schema.FunctionCall{Name: "summarize", Arguments: args},
	}})
	replies, err := node.Invoke(ctx, msg)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(replies[0].ToolCallID, replies[0].Content)
}
```

```bash
go build -o eino-cube .
./eino-cube
```

The program logs the sandbox ID to stderr. On stdout, the call ID links the tool message to the assistant's request. The two tea orders add up to seven.

```text
orders-1 {"coffee": 3, "tea": 7}
```

## Check failure and cleanup

Run each command separately. Both should exit with a nonzero status.

```bash
./eino-cube -fail
./eino-cube -timeout=0s
```

- `-fail` sends an invalid quantity. Python raises `ValueError` inside the sandbox. The handler checks the exit code as well as the SDK error.
- `-timeout=0s` expires the command context immediately after sandbox creation. To interrupt a running command, press Ctrl+C after the sandbox ID appears.

Once `Create` returns a sandbox, the handler defers `Kill` with an independent 10-second deadline. This lets cleanup run even when the caller cancels. `errors.Join` preserves both errors if execution and deletion fail. `Client.Close` releases idle HTTP connections.

To verify cleanup, use the logged ID to query `GET /sandboxes/<sandboxID>` on CubeAPI with the same credentials. A deleted sandbox returns `404`.

## Configure Cube for your workload

- **Timeouts.** `-timeout` limits the command to 10 seconds by default. `CreateOptions.Timeout` sets a separate one-minute [idle timeout](../lifecycle.md). With the default kill policy, Cube can reclaim an idle running sandbox if the host process exits abruptly. For longer computations, increase both limits since CPU activity alone does not reset the idle timer.
- **Network.** `AllowInternetAccess: new(bool)` passes an explicit `false` and denies internet egress by default. Review [network policy](../network-policy.md) for template and platform allowances.
- **Larger inputs.** To mount an existing [volume](../volume.md), add `cube.VolumeMount{Name: "orders", Path: "/data", ReadOnly: true}` to `CreateOptions.VolumeMounts` and read `/data/orders.csv` in Python. The volume persists after `Kill`.
