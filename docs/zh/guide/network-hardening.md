# 网络加固

Cube Sandbox 的控制面与管理类服务为了便于本地快速体验，部分服务默认绑定在
`0.0.0.0` 上。当机器可被不可信网络访问时，这会暴露出攻击面：大多数管理端点
既无鉴权也无 TLS。本文先说明沙箱出网的匹配顺序、全局黑名单与白名单、以及域名
学习时的 DNS 服务器校验，再说明默认的监听面，并介绍如何通过**绑定地址配置**与
**防火墙规则**进行收紧。

::: warning
一键部署 / 本地构建部署面向开发与评估场景。在将部署放到可被公网访问的机器上
之前，请通读本文，并至少应用下文中的一种加固方案。
:::

## 沙箱出网策略匹配顺序

对于普通 IPv4 出网，CubeVS 分两层判断：

1. 全局策略开启时，节点 `global_egress` 按最长前缀匹配。`deny_out` 产生 `DENY`，全局白名单 `operator_allow_out` 和节点显式配置的 IPv4 DNS（仅 TCP/UDP 53）产生 `SKIP`。键完全相同时 `DENY` 优先。最终命中 `DENY` 时，即使沙箱放行也会拦截。
2. 命中 `SKIP`、未命中或关闭全局策略时，由沙箱策略决定。沙箱 `allow_out` 优先于沙箱 `deny_out`，L7 规则仍生效。调用方指定的 DNS 和沙箱 `allow_out` 均不产生全局例外。

沙箱级 `allow_out`、`deny_out` 的完整字段说明见[出网网络策略](./network-policy.md)。

## 沙箱出网全局黑名单和白名单

新版本在新节点部署时默认开启全局黑名单。全局黑名单和全局白名单都在各计算节点本地配置，不跨节点同步。一键部署（含混合部署）和 Helm 都不提供单独的黑名单开关参数，需要改节点上的配置文件。匹配顺序见上一节。

按下面两条配置：

- **沙箱需要访问黑名单网段内的服务时**，把该服务的网段、单 IP（写成 `IP/32`），或 `IP+协议+端口` 写入全局白名单 `common.operator_allow_out`。只改沙箱 `allow_out` 无法覆盖全局 `DENY`。
- **需要阻止沙箱访问公网 IP 段时**，例如计算节点、管控服务使用了公网 IP，把这些 IP 或网段加入全局黑名单 `deny_out`。预填的 14 条网段不含普通公网地址，系统也不会自动加入宿主机地址。

### 全局黑名单

在各计算节点 `Cubelet/dynamicconf/conf.yaml` 中配置 `common.global_egress_policy`。仅 `deny_enabled: true` 时才写入 `global_egress` 条目。全局 `deny_out` 只接受 IPv4 网段，最多 512 条，不能写域名或端口。省略 `deny_out`、设为 `null` 或 `[]` 都不拦截任何网段。系统不会自动加入宿主机地址。

新节点部署默认开启，预填 14 条特殊用途 IPv4 网段：

```yaml
common:
  global_egress_policy:
    deny_enabled: true
    deny_out:
      - "0.0.0.0/8"
      - "10.0.0.0/8"
      - "100.64.0.0/10"
      - "127.0.0.0/8"
      - "169.254.0.0/16"
      - "172.16.0.0/12"
      - "192.0.0.0/24"
      - "192.0.2.0/24"
      - "192.168.0.0/16"
      - "198.18.0.0/15"
      - "198.51.100.0/24"
      - "203.0.113.0/24"
      - "224.0.0.0/4"
      - "240.0.0.0/4"
```

若宿主机、管控面不在已有网段内，请自行补充。计算节点或管控服务使用公网 IP 时，把这些公网 IP（写成 `IP/32`）或网段加入黑名单。即使 `0.0.0.0/0` 或主机 `/32` 拒绝也会让位于更具体的端口和协议或 ICMP `/56` 全局白名单条目。优先为单个服务端口配置白名单，不要排除整台主机。

Cubelet 用同一份校验通过的快照热加载全局策略、`common.operator_allow_out` 和 `common.default_dns_servers`。Map 更新不是原子操作。各项变更生效后，下一个出站包就按新规则判断，包括存量连接。配置写错时，节点继续使用上一份有效配置。

#### 使用步骤

一键 / 混合部署编辑 `/usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml`。Helm 同样改各节点上的该文件。

1. 备份当前配置：

```bash
sudo cp /usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml /tmp/cubelet-conf.yaml.bak
```

2. 核对 `deny_out` 是否覆盖宿主机、云元数据地址 `169.254.169.254` 和管控面。计算节点或管控服务使用公网 IP 时，把这些地址写成 `IP/32` 或网段加入黑名单。若列表缺失，请显式填写所需网段。
3. 检查全局白名单和 DNS 例外是否与保护目标冲突。访问私网 `nodeIP:hostPort` 请参阅[沙箱间互访](./sandbox-to-sandbox.md)。
4. 在金丝雀节点保存 `deny_enabled: true`，允许调度前用 `sudo cubevsmapdump --map global_egress` 核对。
5. 验证受保护目标被拦截，所需 DNS 和共享服务按预期沙箱策略可达。
6. 通过后再推广到其余计算节点。
7. 回滚时还原备份并核对 Map，无需重启。

新节点若要求从第一个业务沙箱起就执行黑名单，在允许调度前完成配置并做一次沙箱访问验收。

### 全局白名单（`operator_allow_out`）

`common.operator_allow_out` 就是全局白名单。新节点默认开启全局黑名单后，沙箱要访问黑名单网段内的服务，就把对应网段、单 IP（写成 `IP/32`）或 `IP+协议+端口` 写进这份名单。Cubelet 在安装或更新策略时将其合入每个沙箱的 `allow_out_v3`，即使禁止公网访问也一样。仅用于节点上所有沙箱都应访问的共享服务。需要严格隔离时请同时核对节点列表和沙箱已安装的放行项。

打包配置为 `operator_allow_out: []`。空列表表示节点不额外放行。最多 512 条，支持：

| 写法 | 含义 |
| --- | --- |
| `10.200.0.0/24` | IPv4 网段，该网段全部端口和协议 |
| `10.0.0.80/32` | 单 IP，该地址全部端口和协议 |
| `10.0.0.80:443:tcp` | 单地址 TCP 端口 |
| `10.0.0.123:123:udp` | 单地址 UDP 端口 |
| `10.0.0.80:icmp` | 单地址 ICMP |

优先按地址和端口放行，避免整段内网全部端口开放。

若沙箱对同一地址和端口配置了 L7 规则，流量仍走安全代理，凭证注入和审计保留。

配置位置：

- 一键 / 混合部署：编辑各计算节点 `Cubelet/dynamicconf/conf.yaml` 的 `common.operator_allow_out`。
- Helm：`runtime-values.yaml` 里的 `cubeNode.operatorAllowOut`。每次升级都要带上；`[]` 表示清空。

热加载会立刻更新全局白名单对应的 `SKIP`，但不会改写存量沙箱的放行项。要同步增删的放行项，请更新沙箱网络策略或重建沙箱。

#### 使用步骤

1. 备份该节点 `conf.yaml`。
2. 按共享服务写出地址和端口，例如：

```yaml
common:
  operator_allow_out:
    - 10.0.0.80:443:tcp
    - 10.0.0.53:53:udp
    - 10.0.0.53:53:tcp
```

3. 保存文件。若全局策略已开启，用 `sudo cubevsmapdump --map global_egress` 核对预期的 `skip` 条目。
4. 新建沙箱，验证列出的端口和一个未列出的端口。
5. 按需更新存量沙箱策略或重建沙箱。回滚时还原列表并重复此步骤。

### 黑名单和白名单一起用

推荐顺序：

1. 先配全局白名单，只放行节点上沙箱必须访问的共享服务，优先写地址和端口。黑名单网段内需要访问的服务写网段、单 IP（写成 `IP/32`）或 `IP+协议+端口`。
2. 使用 `deny_out` 覆盖宿主机、云元数据和管控面。计算节点或管控服务使用公网 IP 时，把这些公网 IP（写成 `IP/32`）或网段加入黑名单。核对重叠目标的最长匹配前缀。
3. 新节点默认已开启 `deny_enabled: true`。升级节点在金丝雀上再打开。
4. 验证预期例外能生效，且相邻的受保护端口或地址仍被拦截。
5. 通过后再推广到其余节点。

```yaml
common:
  operator_allow_out:
    - 10.200.0.0/24
    - 10.0.0.123:123:udp
    - 10.0.0.80:443:tcp
    - 10.0.0.80:icmp
  global_egress_policy:
    deny_enabled: true
    deny_out:
      - 10.0.0.0/8
      - 169.254.0.0/16
      - 172.16.0.0/12
      - 192.168.0.0/16
```

本例中，`10.200.0.0/24` 比 `10.0.0.0/8` 更具体，因此交给沙箱策略判断。若再向全局 `deny_out` 添加 `10.200.0.0/24`，则因键完全相同而拒绝该网段。

### 升级注意

- 升级时完整保留已有配置中的全局策略。整个块缺失或为 `null` 时保持关闭且无网段，缺失字段不会用打包值补齐。新节点部署开启 14 条网段，全局白名单为空。
- 若原本已开启，升级前请核对重叠规则：更具体的全局白名单和 DNS 例外可能恢复访问。回退到旧版仅含拒绝规则的实现会再次阻断这些目标。
- 更多配置说明见[平台全局出网策略](./network-policy.md#平台全局出网策略)与[从 v0.9.0 升级](./network-policy.md#upgrade-from-v0-9-0)。

## 沙箱域名学习 DNS 服务器校验

沙箱配置了域名允许规则或 L7 域名规则时，系统会根据 DNS 解析结果，临时允许沙箱访问解析出的 IP。

打开 `common.dns_learn_server_ip_check_enabled` 后，只有沙箱向已授权的 DNS 服务器查询，解析结果才会被用来放行后续访问。这样可以避免沙箱改用其他 DNS 服务器，把本不该访问的地址变成可访问。

### 默认值

| 场景 | `dns_learn_server_ip_check_enabled` |
| --- | --- |
| 全新安装 | `true` |
| 从 0.9.0 升级，旧配置没有该选项 | 保持关闭，行为与升级前相同 |
| 配置中没有该选项 | 视为关闭 |

修改后保存配置文件即可生效，无需重启服务。已经在运行的沙箱和新创建的沙箱，都会在下一次域名解析时按新设置处理。

### 哪些 DNS 服务器可以用于学习

- 配置了域名规则的沙箱：可以使用该沙箱实际生效的 DNS 服务器。来源是平台默认 DNS，或模板 / 创建请求里指定的 DNS。系统会自动允许这些服务器的 53 端口。
- 在沙箱允许列表或节点白名单中写明 `<ip>:53:udp`：也可以向该地址学习。
- 只放行某个 DNS 地址的全部端口（例如 `1.1.1.1/32`）：沙箱可以向它查询，但解析结果不会被用来放行后续访问。
- 未配置域名规则的沙箱：不会自动开放 DNS 端口。
- 仅 `common.default_dns_servers` 显式列出的 IPv4 解析器自动获得全局 53 端口 `SKIP`。自定义解析器若被全局拒绝，需要写入全局白名单。

未通过校验时，DNS 查询仍可能得到应答，但解析出的 IP 不会被加入允许列表。在禁止公网出网的沙箱里，随后访问该 IP 会失败。

### 使用步骤

1. 确认各节点默认 DNS（或 Helm 中的沙箱 DNS）是沙箱应使用的服务器。
2. 若业务使用自定义 DNS，确认模板或创建请求里填写的就是要授权的地址。
3. 若必须向某个额外 DNS 服务器学习，写明 `<ip>:53:udp`，不要只放行该地址的全部端口。
4. 从 0.9.0 升级的节点先保持关闭。业务验证通过后，在金丝雀节点改为打开并保存：

```yaml
common:
  dns_learn_server_ip_check_enabled: true
```

5. 验收：使用平台或模板指定 DNS 的域名规则沙箱仍可解析并访问；把查询发到未授权 DNS 服务器时，禁止公网出网的沙箱随后访问解析结果应失败。
6. 通过后再推广到其余计算节点。
7. 回滚：改回 `false` 并保存。已经放行的解析结果会保留到过期。打开开关不会立刻撤销已经放行的地址。

更换平台 DNS 会撤销旧解析器的自动例外。更新策略仍会沿用沙箱保存的解析器，因此在替换相关模板和沙箱前需保持旧解析器可达。详见[更换平台 DNS](./network-policy.md#更换平台-dns)。

## 默认监听面

| 进程 | 默认绑定 | 端口 | 配置方式 | 说明 |
|------|---------|------|----------|------|
| CubeMaster | `0.0.0.0` | 8089 | `.env` 中的 `CUBEMASTER_HTTP_BIND` | 集群管理 HTTP API，**无鉴权** |
| CubeAPI | `0.0.0.0` | 3000 | `.env` 中的 `CUBE_API_BIND` | 沙箱生命周期 API |
| Cubelet gRPC | `0.0.0.0` | 9999 | `Cubelet/config/config.toml` 的 `tcp_address` | 节点管理 RPC，**无 TLS** |
| Cubelet HTTP | `0.0.0.0` | 9998 | `Cubelet/config/config.toml` 的 `[http] address` | 调试 / metrics |
| cube-proxy | `0.0.0.0` | 80 / 443 / 9090 | `CUBE_PROXY_HTTP_PORT` / `CUBE_PROXY_HTTPS_PORT` / `CUBE_PROXY_GRPC_PORT` | 设计上即面向公网 |
| cube-egress admin | `127.0.0.1` | 9091 | `.env` 中的 `CUBE_EGRESS_ADMIN_PORT`（需与 Cubelet `cube_egress_admin_url` 保持一致） | 仅本机策略 API |
| WebUI | `0.0.0.0` | 12088 | `.env` 中的 `WEB_UI_HOST_PORT`（仅端口） | 控制台 |
| MySQL | `127.0.0.1` | 3306 | compose 模板中硬编码 | 已仅绑回环 |
| Redis | `127.0.0.1` | 6379 | compose 模板中硬编码 | 已仅绑回环 |
| MinIO API | 节点 IP | 9000 | `CUBE_SANDBOX_MINIO_API_BIND`（默认 `CUBE_SANDBOX_NODE_IP`） | 计算节点 Cubelet 需经 s3fs 挂 Volume，也要拉仓库 blob，不能只绑回环 |
| MinIO 控制台 | `127.0.0.1` | 9001 | compose 模板中硬编码 | 已仅绑回环 |

MySQL、Redis 以及 MinIO 控制台已由内置 compose 模板绑定到回环地址。MinIO S3 API
发布在节点 IP 上，供计算节点访问——请用防火墙将 TCP 9000 限制在内网。需要重点
关注的是表中默认为 `0.0.0.0` 的其余服务。

## 各服务绑定地址配置

### CubeMaster

在运行 `install.sh` 之前，于 `.env` 中设置：

```bash
# 绑定到内网网卡（多机部署安全）：
CUBEMASTER_HTTP_BIND=10.0.0.11

# 或仅绑回环（单机一体化、无 compute 节点）：
CUBEMASTER_HTTP_BIND=127.0.0.1
```

::: warning
如果你有 compute 节点或使用 host 网络模式的 cube-proxy，**请勿**将
`CUBEMASTER_HTTP_BIND` 设为 `127.0.0.1`——它们需要通过节点的外网/内网 IP 访问
CubeMaster，绑回环会导致它们断联。
:::

### CubeAPI

在 `.env` 中设置，取值为 `<地址>:<端口>`：

```bash
# 绑定到内网网卡：
CUBE_API_BIND=10.0.0.11:3000
```

修改 `CUBE_API_BIND` 时，需同步更新 `CUBE_API_HEALTH_ADDR`：

```bash
CUBE_API_HEALTH_ADDR=10.0.0.11:3000
```

::: warning
WebUI 容器通过 `host.docker.internal` 访问 CubeAPI。将 CubeAPI 绑定到
`127.0.0.1` 会导致桥接模式 Docker 下的 WebUI 不可用。请改用内网 IP 绑定或
防火墙规则。
:::

`CUBE_API_ALLOW_GET_HOST_PORT`（默认 `false`）控制
`GET /sandboxes/{id}/exposed-ports/{port}`（SDK `get_exposed_port_endpoint`）
是否返回沙箱的 `nodeIP:hostPort`。关闭时该查询返回 403。除非使用基于母机端口
映射的[沙箱间互访](./sandbox-to-sandbox.md)，否则保持关闭。Helm 通过
`controlPlane.api.allowGetHostPort` 设置。one-click 通过
`CUBE_API_ALLOW_GET_HOST_PORT` 设置。

::: warning
该开关只隐藏地址，不是安全边界。CubeVS 接受任何能访问节点 IP 的来源发往
hostPort 的流量，而 hostPort 从 20000 起按顺序分配，可以被枚举。这类流量会绕过
CubeProxy 的路由和 traffic token 校验。请用下文的防火墙规则或 `deny_out` 限制
谁能访问节点 IP。
:::

### Cubelet（gRPC + HTTP）

Cubelet 从 `config/config.toml` 读取监听地址。安装完成后该文件位于
`<PKG_ROOT>/Cubelet/config/config.toml`。编辑：

```toml
[http]
  # 默认 ":9998" 即 0.0.0.0:9998
  address = "10.0.0.11:9998"

[grpc]
  # 默认 ":9999" 即 0.0.0.0:9999
  tcp_address = "10.0.0.11:9999"
```

::: warning
多机部署中，控制节点通过 `tcp_address` 连接每个 compute 节点的 Cubelet。如果
绑定到内网 IP，请确保控制节点能够路由到该地址。绑定到 `127.0.0.1`
**会破坏**多机通信。
:::

### WebUI

WebUI 的 docker-compose 模板以 `<WEB_UI_HOST_PORT>:80` 形式发布端口，该变量目前
只接受端口号。如需限制访问，请使用防火墙规则：

```bash
sudo iptables -A INPUT -p tcp --dport 12088 -s 10.0.0.0/24 -j ACCEPT
sudo iptables -A INPUT -p tcp --dport 12088 -j DROP
```

### cube-proxy（HTTP/HTTPS）

cube-proxy 使用 host 网络模式，通常是沙箱流量的公网入口。除非你在其前面再放一层
专用反向代理，否则保持 `0.0.0.0`：

```bash
CUBE_PROXY_HTTP_PORT=80
CUBE_PROXY_HTTPS_PORT=443
```

若需限制来源 IP，请使用防火墙规则。

### MySQL / Redis

内置容器已通过 compose 模板绑定到 `127.0.0.1`，无需额外配置。若使用外部
MySQL/Redis（`CUBE_EXTERNAL_MYSQL_HOST`），请在网络层做好访问控制。

### MinIO

MinIO 控制台绑定 `127.0.0.1:9001`，仅本机可访问。S3 API 发布在
`CUBE_SANDBOX_MINIO_API_BIND`（默认 `CUBE_SANDBOX_NODE_IP`，端口 9000）——计算节点
的 Cubelet 需要经 s3fs 挂 Volume，**也要用预签名 GET 拉组件仓库 blob**。绑到
`127.0.0.1` 会让 S3 卷和组件下载一起挂掉，沙箱创建失败。请用防火墙将 TCP 9000
限制在内网。若使用外部 S3 后端，设置 `CUBE_SANDBOX_MINIO_ENABLED=0` 即可不启动
本地 MinIO。

## 加固方案

根据你的环境，选择以下一种或两种方案。

### 方案 A：绑定到内网网卡

若机器同时拥有公网与内网网卡，将管理类服务绑定到**内网 IP**，使其仅内网可达，
公网接口不暴露：

```bash
# .env
CUBEMASTER_HTTP_BIND=10.0.0.11
CUBE_API_BIND=10.0.0.11:3000
CUBE_API_HEALTH_ADDR=10.0.0.11:3000
```

```toml
# Cubelet/config/config.toml
[http]
  address = "10.0.0.11:9998"
[grpc]
  tcp_address = "10.0.0.11:9999"
```

这样既保持多机通信正常（compute 节点经内网连接），又避免公网访问。

对于**单机一体化、无 compute 节点**的场景，可以绑定到 `127.0.0.1` 实现最大限度
收紧（注意上文各服务的相关限制）。

### 方案 B：防火墙源 IP 白名单

保持默认的 `0.0.0.0` 绑定，但通过防火墙规则只放通**可信来源 IP**（你的 compute
节点和管理机）。

使用 `iptables`：

```bash
# CubeMaster 只放通 compute 节点 + 管理机
sudo iptables -A INPUT -p tcp --dport 8089 -s 10.0.0.12 -j ACCEPT       # compute-1
sudo iptables -A INPUT -p tcp --dport 8089 -s 10.0.0.13 -j ACCEPT       # compute-2
sudo iptables -A INPUT -p tcp --dport 8089 -s 192.168.1.100 -j ACCEPT   # 管理机
sudo iptables -A INPUT -p tcp --dport 8089 -j DROP                      # 拒绝其余

# 对 9999、3000、12088 按需重复同样的规则
```

使用 `ufw`：

```bash
sudo ufw default deny incoming
sudo ufw allow from 10.0.0.0/24 to any port 8089 proto tcp   # CubeMaster
sudo ufw allow from 10.0.0.0/24 to any port 9999 proto tcp   # Cubelet
sudo ufw allow from 10.0.0.0/24 to any port 3000 proto tcp   # CubeAPI
sudo ufw allow from 10.0.0.0/24 to any port 12088 proto tcp  # WebUI
sudo ufw allow 22/tcp     # SSH
sudo ufw allow 80/tcp     # cube-proxy（如需公网）
sudo ufw allow 443/tcp    # cube-proxy TLS
sudo ufw allow 9090/tcp   # cube-proxy 明文 gRPC
sudo ufw enable
```

### 两者结合（推荐）

为实现纵深防御，**同时绑定内网 IP 并设置防火墙规则**。即使某一层配置失误，另一层
仍能提供保护。

## 多机端口可达性要求

部署 compute 节点时，以下连通性必须保持开放。请确保你的绑定地址与防火墙规则
**不会**阻断这些路径：

| 方向 | 端口 | 服务 | 用途 |
|------|------|------|------|
| Compute → 控制节点 | 8089/tcp | CubeMaster | 沙箱元数据、节点注册 |
| 控制节点 → Compute | 9999/tcp | Cubelet gRPC | 沙箱生命周期操作 |

## 默认凭据

`env.example` 中的以下取值均为**示例值**——任何超出本地评估范围的部署都必须修改：

| 变量 | 风险 |
|------|------|
| `CUBE_SANDBOX_MYSQL_ROOT_PASSWORD` | 数据库完全访问权限 |
| `CUBE_SANDBOX_MYSQL_PASSWORD` | 应用数据库访问权限 |
| `CUBE_SANDBOX_REDIS_PASSWORD` | 缓存 / 会话访问权限 |
| `E2B_API_KEY`（默认 `e2b_000000`） | API 鉴权 |
| `DATABASE_URL` | 内含 MySQL 用户 / 密码 |

## 自定义鉴权（Auth Callback）

CubeAPI 默认**对所有请求放行、不做任何凭证校验**。对于任何超出本地评估范围的部署，
都应通过 **Auth Callback** 机制将鉴权决策委托给你自己的鉴权服务。启用后，除
`GET /health` 外的所有 API 请求都必须携带凭证，CubeAPI 将其转发到你的回调服务
进行放行/拒绝判定。

### 启用方式

在 `.env` 中设置回调地址，或通过 CLI 参数传入（CLI 参数优先级高于环境变量）：

```bash
# .env
AUTH_CALLBACK_URL=https://your-auth-service/verify

# 或 CLI 参数
./cube-api --auth-callback-url https://your-auth-service/verify
```

未设置 `AUTH_CALLBACK_URL` 时（默认），所有请求无需凭证即可通过。

### 工作原理

```
客户端 ──→ CubeAPI
               │
               ├─ 提取凭证（Authorization: Bearer / X-API-Key）
               ├─ 记录请求路径 + HTTP 方法
               │
               └─ POST → AUTH_CALLBACK_URL
                              │
                     200 ─────┤──→ 放行请求
                  非 200 ─────┘──→ 401 Unauthorized
```

CubeAPI 向回调地址转发的 header：

| Header | 说明 |
|--------|------|
| `Authorization` | `Bearer <token>` —— 客户端使用 Bearer 鉴权时透传 |
| `X-API-Key` | `<key>` —— 客户端使用 API Key 鉴权时透传 |
| `X-Request-Path` | 原始请求路径，如 `/templates/my-tmpl` |
| `X-Request-Method` | HTTP 方法，如 `GET`、`DELETE`、`PATCH` |

`Authorization` 与 `X-API-Key` 互斥——回调会收到客户端实际发送的那一个（Bearer
优先）。若两者都未携带，CubeAPI 直接返回 `401`，不会调用你的服务。

::: warning 必须同时校验路径和方法
同一路径上挂载了多个 HTTP 方法——如 `/templates/:id` 同时处理 GET（读取）、
POST（重建）、DELETE（删除）和 PATCH（更新）。仅按路径白名单授权无法阻止只读
凭证发起删除操作。

请在回调中**同时校验** `X-Request-Path` 和 `X-Request-Method`。
:::

::: warning 回调服务可用性
回调地址不可达时，CubeAPI 采取"失败即拒绝"策略（请求被拒绝）。请保证鉴权服务
具备足够的可用性并保持低延迟，因为每个 API 请求都会等待它返回。
:::

### SDK 侧配置

E2B SDK 会自动将 `E2B_API_KEY` 以 `Authorization: Bearer <key>` 的形式附加到请求中：

```bash
export E2B_API_KEY=your-actual-api-key
```

非 SDK 客户端直接发送 `X-API-Key: <key>` 即可。

::: tip 完整指南
如需回调服务的完整实现示例（Python/FastAPI）和错误响应参考，请查阅
[鉴权配置](/zh/guide/authentication)。
:::

## TLS

- CubeMaster 与 CubeAPI 不做 TLS 终止。如需对外 TLS，请将其置于 cube-proxy 或
  独立反向代理之后。
- Cubelet gRPC 为明文传输；请依靠网络层隔离（绑定地址或防火墙）加以保护。
- cube-proxy 默认通过 `mkcert` 生成的证书做 TLS 终止；面向公网部署时请替换为
  生产环境证书。

## 相关文档

- [网络策略](/zh/guide/network-policy) —— 沙箱出站允许/拒绝的完整字段说明。
- [平台全局出网策略](/zh/guide/network-policy#平台全局出网策略) —— 黑名单、白名单与 DNS 学习校验的完整说明。
- [出网安全代理（过滤与凭证注入）](/zh/guide/security-proxy) —— 对沙箱出站 HTTP/HTTPS 的 L7 规则。
- [限制公开访问](/zh/guide/restrict-public-access) —— 单沙箱入站令牌。
- [多机集群部署](/zh/guide/multi-node-deploy) —— 添加 compute 节点。
