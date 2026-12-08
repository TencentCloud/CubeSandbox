# PR 2090 验收报告

> 分支：`fix/runtime-ca-trust`（提交 `1f45ae317` 之上的未提交改动）
> 日期：2026-12-08
> 范围：去掉 `cube_ca_env_vars`，修正 CA 指纹与 redo 解码，并按真机结果收紧 envd `/init` 的触发条件。代码已暂存，未提交。

## 1. 结论

可以合入前的功能目标已经达到：CA 烘焙成功后，容器入口会拿到 5 个固定的运行时 CA 变量，并指向镜像里真实存在的 PEM bundle。自定义变量清单已删除。真机上从该模板创建沙箱成功，Node 进程能读到这 5 个变量，并用它们访问公网 HTTPS。

envd `/init` 没有做成「每次创建都注入」，也没有做成「快照时注入、之后零调用」。真机表明这两种做法都会在 envd 尚未监听时把构建或创建打失败。现在的规则是：构建快照不调用 `/init`；只有模板已经记录了检测到的 envd 版本，后续创建才调用。

## 2. 相对审查意见做了什么

| 审查项 | 处理 |
| --- | --- |
| P1-1 无上限 `cube_ca_env_vars` 撑破 envd 16 KiB | 删除该字段。默认只有 5 个变量，不再存在任意清单。 |
| P2-1 无 `omitempty` 导致滚动升级 redo 不匹配 | 字段删除后，持久化请求不再写出 `cube_ca_env_vars`。 |
| P2-2 `with_cube_ca_env=false` 复用缺少 bundle 的旧 artifact | `runtime_ca_trust_version` 只要 CA 指纹非空就为 `1`，opt-out 与默认开启共用新 artifact，不再回到 PR 前的旧缓存。 |
| P2-4 三种等价关闭方式 | 只保留 `with_cube_ca` 与 `with_cube_ca_env`。 |
| P2-5 Web 无法 opt-out | 模板创建弹窗增加「设置运行时 CA 环境变量」复选框；关闭 CA 烘焙时该开关禁用。 |
| P3-1 用户可伪造内部 annotation | `rejectUserCubeMasterAnnotation` 拒绝 `cube.master.runtime.ca_env` 和 `cube.master.internal.create_time_env_vars`。 |
| P3-4 `redo.go` 裸解码丢 bundle 路径 | 改为 `decodeImageConfigJSON`。 |
| P3-8 无关 `RestartBackoff` 注释 | 已还原。 |
| P1-2 真实 TLS 不在默认 CI | 本地用 `-tags=integration` 跑通 Node / Python ssl / Python requests / curl。未新增 CI lane。 |

用户如果要给别的运行时加变量，继续用模板 `--env` 或创建沙箱时的 `envs`。

## 3. envd `/init` 的取舍

计划里的热路径是：注入式 envd 在构建快照时调用一次 `/init`，把变量冻进内存，之后创建不再调用。

实验室主机上的结果否定了这一步：

- 构建快照里调用 `/init` 时，envd 由入口 `... &` 拉起，Cubelet 只重试约 450ms（3 次、每次 150ms）。端口返回 RST，模板构建失败：`create_time_env_vars init failed ... connection refused`。
- 跳过快照期 `/init` 后，模板可以 READY。但这台机器的快照没有记录到 envd 版本，恢复出来的沙箱上 49983 仍然拒绝连接。若创建时仍调用 `/init`，创建本身失败（约 432ms 都花在重试上）。
- 因此 `/init` 只在 `cube.master.components.envd.version` 已写入、且不是构建快照时发送。容器入口的环境变量不依赖这次调用。

这不是把失败吞掉。envd 没被快照观察到时，创建不再被一次必然失败的 `/init` 拖垮；容器入口仍然带上 CA 变量。

## 4. 本地验收

| 检查 | 结果 |
| --- | --- |
| `CubeTemplateCenter` `pkg/cube_egress_ca`、`pkg/build` | 通过 |
| `go test -tags=integration ./pkg/cube_egress_ca/ -run TestRuntimeCATLSClients` | 通过。Node、Python ssl、Python requests、curl，在三种已有 bundle 和 seed 布局上，无变量失败、有变量成功、错误主机名失败。 |
| `CubeMaster` `pkg/templatecenter` 运行时 CA 测试 | 通过 |
| `CubeMaster` `pkg/service/sandbox` 运行时 CA 与 annotation 拒绝测试 | 通过 |
| CLI `--with-cube-ca-env` 默认 true、显式 false | 通过 |
| `CubeOps` translator | 通过，且不再转发 `cube_ca_env_vars` |
| `CubeAPI` `runtime_ca_option_preserves_omission_and_explicit_false`、`runtime_ca_option_matches_checked_in_contract`、`create_template_forwards_name_as_cubemaster_alias` | 通过 |
| `cargo fmt --check`（改动过的 CubeAPI 文件） | 通过 |
| `web` `npm run lint`（`tsc -b --noEmit`）与 locale 检查 | 通过 |

## 5. 真机验收

实验室主机上的 CubeMaster、CLI 和 CubeTemplateCenter 原先不包含本 PR。测试时换上本分支构建的三个二进制，测完已恢复原二进制并重启对应服务。测试模板和沙箱已删除。公网镜像仓库不可达，构建使用了一个可访问的 Node 镜像镜像源。CubeEgress 当时未运行，所以公网 HTTPS 走的是 Node 自带信任库，而不是 MITM。

| 场景 | 结果 |
| --- | --- |
| 默认开启 CA 与运行时变量，注入 envd，入口为 `sleep infinity` | 模板 `tpl-8255689a3175413c983e4172` READY。制品已烘焙。容器环境与 `cube.master.runtime.ca_env` 都是 5 个变量，值为 `/etc/ssl/certs/ca-certificates.crt`。 |
| 从该模板创建沙箱 | 成功，102ms。不再触发失败的 `/init`。 |
| 沙箱内 Node 进程环境 | 5 个变量都在，且指向上述路径。该文件 599 字节、1 张证书，符合「镜像没有可用 bundle 时只种下 CubeEgress 根」的 seed 行为。`https://www.qq.com/` 返回 200。 |
| `with_cube_ca_env=false` | 与开启变量的构建共用同一 rootfs artifact（指纹不再因 opt-out 分裂）。模板仍 `cube_egress_ca_baked=true`，但 annotation 和容器环境都没有这 5 个变量。创建成功，63.7ms。 |
| 显式把 `NODE_EXTRA_CA_CERTS` 置空后再访问公网 | Node 22 仍返回 200。这只说明该发行版 Node 会使用自带信任库；不能当作「空值覆盖失败」。空值覆盖本身由单测锁定。 |

未在这台机器上单独测 Web 复选框和 CubeAPI 进程。Web 只做了类型检查；CLI 直接访问 CubeMaster，不经过 CubeAPI。

## 6. 仍未在本次改动里做的事

- 没有把 integration TLS 加进默认 CI。
- 没有改 Cubelet 的 450ms `/init` 重试。在 envd 尚未监听时拉长重试，会把每次创建变慢，也不能修复「快照里根本没有 envd」的情况。
- 没有部署 Web 与 CubeAPI。
- anchor-only 镜像在无法写出 PEM bundle 时构建失败，仍是 PR 原有行为，需要写进 release note。

## 7. 暂存说明

功能改动和本报告已 `git add`，没有 `git commit`。
