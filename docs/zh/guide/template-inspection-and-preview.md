# 模板检查与请求预览

当你已经有一个 `template_id`，并想确认下面这些问题时，使用本文：

- 模板是否已经就绪，哪些节点上已有副本？
- 模板保存了哪些创建配置，公开视图里隐藏了哪些凭据字段？
- 如果现在用这个模板创建沙箱，实际会生效哪份请求？

本文命令由 `cubemastercli tpl info` 和 `cubemastercli tpl render` 提供。

## 选择命令

| 如果你想知道... | 使用... |
|----------------|--------|
| 模板状态、副本、版本、最近错误 | `tpl info` |
| 去掉凭据后的模板创建配置 | `tpl info --include-request` |
| 模板合并后的有效沙箱请求 | `tpl render` |
| CubeMaster 最终转换给 Cubelet 的请求 | `tpl render` |

实际使用时：

- 想检查模板本身时，先用 `tpl info`。
- 想预览此刻创建沙箱会使用的请求时，再用 `tpl render`。

## 检查模板本身

基本信息：

```bash
cubemastercli tpl info <template-id>
```

模板 ID 可以作为位置参数传入，也可以使用 `--template-id`。

原始 JSON 输出：

```bash
cubemastercli tpl info <template-id> --json
```

同时返回模板创建配置：

```bash
cubemastercli tpl info <template-id> --json --include-request
```

如何阅读 `create_request`：

- 它展示模板保存的创建配置，例如镜像、启动命令、环境变量和网络规则。
- 它是公开视图，不是存储请求的逐字节副本。CubeMaster 会在返回前去掉凭据。
- 下面这些字段会被省略或置空：
  - `cube.master.rootfs.artifact.token`、`cube.master.rootfs.artifact.url`、`cube.master.rootfs.artifact.direct_url`
  - `cube.master.image.token` 和 `containers[].image.token`
  - `cube_network_config.rules[].action.inject[].secret`（规则还在，secret 变成空字符串）
- `cube.master.rootfs.artifact.id` 会保留，因此仍能看出模板使用哪个 rootfs 制品。
- 内部注解 `cube.master.net` 和 `cube.master.blk.qos` 不会返回。请读取模板的 `configuredQos`。
- 后续创建沙箱仍使用存储中的请求，包括这份公开视图隐藏的凭据。
- 快照详情加上 `--include-request` 时，使用同样的脱敏规则。
- 不要把这份公开的 `create_request` 直接交给 `tpl commit --file`。见[将运行中的沙箱提交为模板](./tutorials/template-from-sandbox.md)。

## 预览生效的沙箱请求

只使用模板进行预览：

```bash
cubemastercli tpl render --template-id <template-id> --json
```

同时带上自己的请求覆盖：

```bash
cubemastercli tpl render -f req.json --template-id <template-id> --json
```

`tpl render` 返回三层请求：

- `api_request`：模板解析和合并之前，CubeMaster 收到的请求。
- `merged_request`：模板解析并与请求合并之后的结果。通常最适合用户查看。
- `cubelet_request`：由合并结果生成、准备发给 Cubelet 的请求。

`merged_request` 和 `cubelet_request` 使用与模板 `create_request` 相同的公开脱敏：下载凭据、镜像 token 和 inject secret 会被去掉。CubeMaster 真正发给 Cubelet 的请求不受影响。不要把预览结果当作 commit 的 `--file`。

## 这份预览不能说明什么

- 它不能告诉你最终会选中哪个节点。调度仍是运行时决定。
- 它不能保证某个节点在运行时一定接受该请求。
- 它展示的是请求内容，不是沙箱真正启动后的运行结果。
