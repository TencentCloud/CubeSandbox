---
title: CloudWeGo Eino 集成指南
author: lilong555
date: 2026-12-13
tags:
  - integration
  - eino
  - agent
lang: zh-CN
---

# CloudWeGo Eino 集成指南

本例将 [CloudWeGo Eino](https://github.com/cloudwego/eino) 智能体的工具执行步骤放进 CubeSandbox 微虚机。
宿主机上的 Eino 调用 `summarize`，沙箱内的 Python 按商品汇总三行 CSV 订单，返回 JSON 格式的数量统计。
示例使用固定的助手消息复现工具调用，无需接入模型或提供模型密钥。

## 准备 Cube 和 Go 环境

按[单机快速入门](../quickstart.md)完成部署和模板创建。创建模板前，在控制节点运行 `cubeopscli --address 127.0.0.1 --port 3010 node list`，确认至少有一个工作节点处于健康状态。选择 `sandbox-code` 模板，或使用包含 `/bin/bash`、Python 3 且通过 `49983` 端口提供 envd 服务的镜像。等待模板状态变为 `READY`，记下模板 ID。

以下命令在 Cube 所在主机上执行，假设 CubeAPI 监听 `3000` 端口，CubeProxy 通过 `80` 端口提供 HTTP 服务。

```bash
export CUBE_API_URL=http://127.0.0.1:3000
export CUBE_TEMPLATE_ID='<your-ready-template-id>'
export CUBE_PROXY_NODE_IP=127.0.0.1
export CUBE_PROXY_PORT_HTTP=80
```

CubeAPI 负责创建和删除沙箱，执行命令的请求通过 CubeProxy 到达 envd。
远程部署时，分别填写 API 地址和代理 IP。Go SDK 直连代理 IP 时会保留虚拟主机名 `49983-<sandboxID>.cube.app`。使用自定义域名时设置 `CUBE_SANDBOX_DOMAIN`，启用[身份认证](../authentication.md)时设置 `CUBE_API_KEY`。

在宿主机上安装 Go 1.22 或更高版本。示例使用 Eino v0.9.24 和 [CubeSandbox Go SDK](https://github.com/TencentCloud/CubeSandbox/tree/master/sdk/go) v0.9.1。

```bash
mkdir eino-cube
cd eino-cube
go mod init example.com/eino-cube
go get github.com/cloudwego/eino/components/tool/utils@v0.9.24 \
  github.com/cloudwego/eino/compose@v0.9.24 \
  github.com/tencentcloud/CubeSandbox/sdk/go@v0.9.1
```

## 注册工具

`utils.InferTool` 从 Go 结构体推导输入参数的结构，返回 `tool.InvokableTool`。
如果已有智能体使用本地函数汇总订单，可以保留工具名称、描述和输入类型，替换执行函数。

```diff
- t, err := utils.InferTool("summarize", description, summarizeLocal)
+ t, err := utils.InferTool("summarize", description, summarize)
```

如果已有 Eino ADK 配置 `cfg`（类型为 `adk.ChatModelAgentConfig`），可在构建智能体前通过 `cfg.ToolsConfig.Tools = append(cfg.ToolsConfig.Tools, t)` 注册工具。下面的独立示例直接调用 `compose.ToolsNode`。CSV 数据通过命令的环境变量 `ORDERS` 传入，Shell 脚本始终使用固定内容。

## 运行示例

将以下代码保存为 `main.go`。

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

程序将沙箱 ID 写入标准错误。标准输出中的调用 ID 将工具返回的消息与助手的请求关联起来。两笔茶叶订单的数量之和为 7。

```text
orders-1 {"coffee": 3, "tea": 7}
```

## 验证失败处理和资源回收

分别执行以下两条命令，预期退出码均为非零。

```bash
./eino-cube -fail
./eino-cube -timeout=0s
```

- `-fail` 传入无效的商品数量，沙箱内的 Python 会抛出 `ValueError`。工具函数同时检查 SDK 错误和命令退出码。
- `-timeout=0s` 让命令在沙箱创建后立即超时。要中断执行中的命令，可在沙箱 ID 出现后按 Ctrl+C。

`Create` 返回沙箱后，工具函数立即通过 `defer` 注册 `Kill`，为清理请求单独预留 10 秒。即使调用方取消请求，清理仍会执行。若命令执行和沙箱删除同时失败，`errors.Join` 会保留两个错误。`Client.Close` 负责释放空闲 HTTP 连接。

使用日志中的 ID 和相同的认证信息向 CubeAPI 发送 `GET /sandboxes/<sandboxID>`，即可检查回收结果。沙箱删除后，接口返回 `404`。

## 按任务配置 Cube

- **命令超时**由 `-timeout` 控制，默认值为 10 秒。`CreateOptions.Timeout` 单独设置了一分钟的[空闲超时](../lifecycle.md)。如果宿主机进程意外退出，Cube 可按默认销毁策略回收仍在运行的空闲沙箱。纯 CPU 计算期间，空闲计时会持续推进，长任务应相应调大这两个超时值。
- **公网访问**由示例中的 `AllowInternetAccess: new(bool)` 设为 `false`，默认拒绝访问公网。模板和平台允许放行的流量见[网络策略](../network-policy.md)。
- **大文件处理**可使用已有的[存储卷](../volume.md)。向 `CreateOptions.VolumeMounts` 添加 `cube.VolumeMount{Name: "orders", Path: "/data", ReadOnly: true}`，再由 Python 读取 `/data/orders.csv`。销毁沙箱后，卷中的数据仍会保留。
