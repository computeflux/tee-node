# nodeproxy — 公网 L4 地域分流转发方案设计

> 状态：定稿待评审（2026-12-07）；**2026-12-09 业务口升级 L7，见 §11**（下文 L4 盲管道描述为初版设计，数据面/协议以 §11 为准）
> 需求来源：本目录 `Readme.md`
> 关联代码：`pkg/services/local_tunnel/`（yamux 隧道模式参照）、`pkg/services/gateway/validatorproxy/`（节点寻址缺口参照）

## 0. TL;DR

在公网 VPS 上部署单一组件 **proxy-server**，做 **L4 盲管道转发**：按客户端源 IP 的 GeoIP 结果把 TCP 连接分流到对应地域的区块链节点（中国 IP → 节点 A，外国 IP → 节点 B）。节点侧部署 **agent sidecar**（主动外拨，NAT 友好），tee-node **零改动**。TLS 保持客户端 ↔ 节点端到端，代理与 agent 均为盲管道、不持有私钥、不解析明文。

真实客户端 IP 无法进入未改造 tee-node 的 `r.RemoteAddr`（物理约束，见 §1.2），通过 **三段审计链**（proxy 日志 ↔ agent 日志 ↔ 节点日志，按 connID/端口对账）实现**请求级**溯源；per-IP 限流/封禁上移到代理边缘。

> ⚠️ **2026-12-09 更新**：业务口已从 L4 盲管道升级为 **L7 HTTP 反代**（TLS 在 VPS 终结、隧道内跑 HTTP、agent 连接池回源），协议升至 v2。动机、架构与取舍见 **§11**；本文其余章节的 L4/盲管道/元数据帧描述保留为初版设计背景。

## 1. 背景与需求

### 1.1 原始需求（Readme.md）

> Rathole 或者 frp / 手写 go-yamux 作为方案做分流。
> 我会做一个公网的转发，会将公网请求按地域转发到相应的区块链节点，可以修改框架的代码，给我一个方案。

### 1.2 定稿约束

| # | 约束 | 来源 |
|---|------|------|
| C1 | 不修改现有 tee-node 代码（既有文件零接触；新增代码只放 `tools/proxy/`） | 用户 |
| C2 | 节点**无公网 IP**，必须用隧道打通（Rathole / frp / 手写 go-yamux 三选一） | 用户 |
| C3 | **L4 分流**：中国 IP → 节点 A，外国 IP → 节点 B | 用户 |
| C4 | 节点侧需要看到真实客户端 IP | 用户 |
| C5 | 不损失节点对外的安全性 | 用户 |
| C6 | 前期流量不高 | 用户 |

### 1.3 关键矛盾：C4 × C1 × C2（必须先摊开）

三者不可能同时满足：

1. **TCP 层事实**：节点无公网 IP ⇒ 客户端连接必须由 agent 代为发起 ⇒ tee-node 内核里该连接的源 IP 只能是 agent 地址。任何隧道工具（Rathole/frp/yamux）都改变不了这一点。
2. **应用层事实**：不改 tee-node ⇒ 它不解析 PROXY protocol、不解析 XFF（已 grep 确认：全仓库无 XFF/PP 处理；`RateLimitMiddleware` 的 key 是 `r.RemoteAddr`）。没有任何通道能把真实 IP"告诉"节点进程。
3. **内核级伪造源 IP（TPROXY + `IP_TRANSPARENT`）不可行**：节点回包源为 127.0.0.1、目的为外部客户端 IP，会被 rp_filter/出口 NAT 打掉；即使打出去，客户端四元组不匹配也会 RST。除非把节点机器改造成完整 NAT 网关——危及 CometBFT P2P 与节点自身出网，不现实。

**结论（三选二的取舍）**：保留 C1（不改节点）与 C2（无公网 IP），则真实 IP 只能落在**边缘（proxy）+ 审计链**上，而非节点的 `RemoteAddr`。§5 给出零改动的请求级溯源方案。

**预留退路**：隧道元数据帧按 **PROXY protocol v2 兼容格式**设计（§4.2）。将来若愿意给 tee-node 加一个很小的 PP 监听 wrapper（约几十行，属未来决策、不在本方案内），agent 打开一个开关把元数据帧原样写入节点连接，`RemoteAddr` 即变真实 IP。现在不做，不违反 C1。

## 2. 选型结论

### 2.1 候选对比（结合 C1–C6）

| 维度 | 手写 go-yamux（✅ 选定） | frp + nginx stream | Rathole |
|---|---|---|---|
| 按客户端 IP 分流（C3） | ✅ server 内建 GeoIP 分流 | nginx geo 模块（frp 只透传端口） | ❌ 需外挂分流器 |
| 真实 IP 审计链（C4） | ✅ connID 元数据帧，三段对账到请求级 | △ 仅 nginx 日志，无 connID，难与节点日志对账 | △ 同左 |
| 公网侧组件数 | 1 个二进制 | nginx + frps 两套 | rathole + 分流器 |
| 节点侧改动（C1） | 新 agent 二进制（sidecar） | frpc 纯配置 | rathole client |
| 节点/代理身份认证 | mTLS（证书 CN=节点 ID）+ 服务端白名单 | token | 预共享密钥 |
| 节点动态注册/健康/故障转移 | ✅ 内建 | △ 静态配置 + 被动健康检查 | ❌ 静态 TOML |
| 技术栈契合 | Go，参照 `localtunnel` 成熟模式 | Go | Rust |
| 性能（C6 低流量） | 足够（盲管道 io.Copy） | 足够 | 最强（非考量因素） |

**结论：手写 go-yamux。** 决定性因素不是性能（C6 低流量下三者都够），而是：
- frp/Rathole 只是隧道，**分流与审计链横竖要自研**，选了它们反而变成"隧道 + 分流器"双组件拼装，且拿不到 connID 级审计；
- 手写方案把 分流 + 隧道 + 注册 + 健康 + 审计 收进单一组件，全 Go 自持；
- 仓库已有生产形态的 yamux 隧道（`localtunnel`：握手/心跳/池/重连/流式转发模式可直接参照），边际成本低。

**替代（过渡期可选）**：若要求"本周跑起来、零代码"，可用 nginx stream（geo）+ frp（TCP 隧道）+ frpc 全现成栈过渡，但审计链弱、组件多，就绪后应迁本方案。

### 2.2 模块归属：独立 go.mod，对 tee-node 零接触

`tools/proxy/` 建**独立 Go module**（自带 `go.mod`），依赖仅 `libp2p/go-yamux/v5`（+ 可选 `gopkg.in/yaml.v3` 配置解析）。

- tee-node 的 `go.mod` / `go.sum` / 任何既有文件**零改动**（严格执行 C1）；
- 根目录 `go vet ./...` / `go test ./...` / ego 构建（`hack/build.sh`）完全不受影响；
- proxy-server / proxy-agent 是**普通 Go 二进制**，不进 TEE、不需要 ego 工具链、不动 `dsecret` 的证明面与升级流程。

## 3. 总体架构

```mermaid
graph TD
    C1["中国客户端（dapp / API）"] --> P["proxy-server（公网 VPS）<br/>业务口 :443 盲 TCP 管道<br/>GeoIP(源IP) → cn→A / other→B<br/>元数据帧 + per-IP 限连 + 访问日志<br/>隧道口 :7000（mTLS，仅 agent 接入）"]
    C2["外国客户端"] --> P
    A1["agent CN（sidecar，节点 A 机器）"] -->|"外拨 :7000，mTLS 注册 + 心跳"| P
    A2["agent 外国（sidecar，节点 B 机器）"] -->|"外拨"| P
    P -->|"cn 地域：yamux stream（元数据帧 + 字节）"| A1
    P -->|"other 地域"| A2
    A1 -->|"127.0.0.1 回环，盲字节管道"| N1["tee-node :61000<br/>零改动 · TLS 证书在节点<br/>RemoteAddr = 127.0.0.1:port"]
    A2 --> N2["tee-node :61000"]
```

### 3.1 数据面（每条客户端连接）

1. 客户端 TCP 连到 proxy-server 业务口（`:443`，如 `https://api.<domain>`，DNS 单 A 记录指向 VPS）；
2. proxy 取客户端源 IP → GeoIP 查询 → 地域（`cn` / `other`，未知 → `default_region` 可配）；
3. 地域 → 健康节点选择（注册表 + 最小连接数；地域无健康节点 → `fallback` 策略：跨地域兜底或直接拒绝）；
4. 在该节点 agent 的 yamux session 上 `OpenStream`，先写**元数据帧**（connID + 真实客户端地址，§4.2），再双向 `io.Copy` 透传字节；
5. agent 读元数据帧 → 落审计日志（connID ↔ 真实 IP ↔ 本地拨出端口）→ dial `127.0.0.1:<LOCAL_TARGET端口>` → 双向 `io.Copy`；
6. TLS 全程端到端：客户端与 tee-node 直接完成 TLS 握手/证书校验（SNI = 公开域名），proxy 与 agent 只见字节。WebSocket / SSE / GQL 全部透明穿透，无需任何 L7 处理。

### 3.2 控制面

- **agent → server**（`:7000`，mTLS）：注册（nodeID、版本）→ 心跳（含本地目标端口健康探测结果）→ 断线指数退避重连（多 server URL 互备）；
- **server 注册表**：nodeID → {session, region, 健康状态, 连接数}；nodeID→region 映射以 **server 配置为准**（不信任 agent 自报）；session 断开 → 立即摘除该节点；
- 预热：session 建立且本地探测 OK 后才纳入选择（避免 agent 重启瞬间把流量打给未就绪节点）。

### 3.3 端口与流量边界

| 端口 | 方向 | 说明 |
|---|---|---|
| proxy `:443`（可配） | 公网入 | 业务盲管道；MVP 只转发 GQL 端口流量 |
| proxy `:7000`（可配） | 公网入（mTLS） | 仅 agent 隧道接入；可用防火墙限源 |
| agent → `127.0.0.1:61000` | 节点机本机回环 | 唯一节点侧目标，白名单写死在 agent 配置 |
| **绝不经过** | — | `SIDE_CHAIN_PORT`(61001) 共识 P2P、`:19000` localtunnel 维持现状直连 |

链 RPC（dapp `VITE_API_CHAIN_URL`）如需分流：第二阶段加第二个业务监听口复用同一套地域逻辑（预留，MVP 不做）。

## 4. 协议设计

### 4.1 隧道会话

- 传输：TCP + TLS（agent 拨出）；**mTLS 双向认证**：server 内置小 CA，签发 server 证书与每节点 agent 客户端证书（CN = nodeID）；
- 多路复用：`yamux.Server/Client`（v5，配置参照 `localtunnel`：KeepAliveInterval 10s、AcceptBacklog 256）；每条客户端连接 = 一条 yamux stream；
- 半关闭注意：需验证 yamux v5 `Stream` 是否支持 `CloseWrite`；HTTP/1.1 / WS / SSE 场景"EOF 即全关"通常够用；若需严格半关闭语义，备选传输为 QUIC stream（原生半关闭 + 内建 TLS，`quic-go` 生态成熟）。MVP 用 yamux（与仓库模式一致），实现时验证并记录结论。

### 4.2 元数据帧（PROXY protocol v2 兼容）

agent 收到 stream 后先读一帧元数据，再透传后续字节。帧格式遵循 PPv2 规范：

| 部分 | 内容 |
|---|---|
| 签名（12B） | `\x0D\x0A\x0D\x0A\x00\x0D\x0A\x51\x55\x49\x54\x0A` |
| ver/cmd（1B） | `0x21`（v2 + PROXY 命令） |
| family（2B） | `0x11` = TCP/IPv4，`0x21` = TCP/IPv6 |
| length（2B，大端） | 后续地址 + TLV 字节数 |
| 地址 | src = 真实客户端 IP:port；dst = 公开入口 VIP:port（server 配置） |
| TLV（自定义，私有类型段） | connID（16B 随机）、时间戳（unix nanos） |

- agent **解析并记录后剥离**该帧（绝不能把帧写给 tee-node——会被当作非法 HTTP 请求）；
- 未来若 tee-node 增加 PP wrapper：agent 开关 `NP_FORWARD_PROXY_HEADER=1` 时把帧原样写入节点连接即可启用真实 `RemoteAddr`（协议已兼容，无需改帧格式）；
- TLV 类型选用非标准私有段，实现时按 PPv2 规范的私有/实验用途约定落定，避免与标准类型冲突。

### 4.3 心跳与健康帧

- yamux 层：KeepAlive ping（10s）；
- 应用层：agent 周期（如 15s）TCP dial `LOCAL_TARGET` 探测，结果随心跳上报（ok / fail / 版本）；server 据此标记节点健康；
- 版本协商：注册帧携带协议版本号，不匹配拒绝（参照 `localtunnel.ProtocolVersion` 模式）。

## 5. 「节点侧看到真实 IP」的零改动实现：三段审计链

| 段 | 日志内容（JSON，stdout） | 关键字段 |
|---|---|---|
| proxy-server | 每条连接一行 | `conn`(connID), `client_ip`, `client_port`, `region`, `node`, `bytes_up/down`, `dur_ms`, `close`(eof/timeout/rst/limit) |
| agent | 每条 stream 一行 | `conn`, `client_ip`, `local_port`(拨出到 127.0.0.1 的 ephemeral 端口), `target`, `bytes`, `close` |
| tee-node（**不改**） | 现有 `LoggerMiddleware` 逐请求日志 | `RemoteAddr = 127.0.0.1:<local_port>`, method, path, status, elapsed |

**对账方式（请求级）**：节点日志每行带 `RemoteAddr` 端口 → join agent 日志 `local_port` → 得到 `conn` / `client_ip` → 再 join proxy 日志得地域与节点。端口在同一时刻唯一；连接关闭后的端口复用用 agent 条目的时间窗消歧。

**限流语义核对（不退化，且有一处增强）**：

- 节点 `RateLimitMiddleware(60/min)` key 为 `r.RemoteAddr`（IP:port）＝每 TCP 连接一个桶；L4 下每客户端连接映射为独立 agent→节点连接＝独立桶，**与现状粒度一致**（现状客户端开 N 条连接同样有 N 个桶，属既有特性而非回归）；
- Bearer token 鉴权（`/v1/*`、`/anthropic/*`）端到端透传，仍由节点 `TokenAuthMiddleware` 校验，语义不变；`/gql` 维持现状（无鉴权、CORS `*`）；
- **增强**：proxy 边缘新增现状不存在的 per-IP 并发/新建连接限制——在节点看不到真实 IP 的前提下，把 per-IP 管控补在能看到真实 IP 的位置。

## 6. 安全设计（对应 C5「不损失节点对外安全性」）

| 性质 | 说明 |
|---|---|
| TLS 端到端不变 | 节点证书/私钥**不出节点**（沿用现有 letsencrypt + `hack/copy_ssl.sh` 分发机制）；proxy 不需要证书、不持私钥、不解密；客户端验的仍是节点证书（SNI=公开域名） |
| 盲管道爆炸半径 | VPS 被攻陷 ≠ 节点流量机密性/完整性受损（TLS 端到端）；攻击者可得：元数据（客户端 IP 列表）、拒绝服务、以及对节点 GQL 的与普通公网客户端等同的访问（`/gql` 本就开放、`/v1/*` 需 token）——**无提权** |
| agent 零入站 | 只外拨 server `:7000` + 只连 `127.0.0.1:LOCAL_TARGET`；节点机不开新入站端口，防火墙姿态不变甚至更紧；本地目标写死在 agent 配置（防被诱骗拨其他端口） |
| 身份与信任 | mTLS 证书 CN=nodeID；server 配置 nodeID→region 权威映射 + 节点白名单；无证书/不在白名单 → 拒绝接入；证书轮换 = CA 更新流程 |
| 防开放中继 | server 只向已建立 mTLS session 的 agent 转发；客户端无法指定后端；业务口与隧道口分离（`:443` vs `:7000`） |
| 入口防护 | per-IP 并发连接上限、新建连接速率上限、idle timeout（需 > 节点 HTTP IdleTimeout 120s，建议 10m，避免误杀 WS/SSE 长连接）、全局连接上限 |
| GeoIP 兜底 | 国家级（CN/非CN）判定粗、容错高；未知 IP → `default_region`；VPN 误分流只影响延迟优化，不涉安全边界 |
| 故障转移 | 地域节点全失联 → `fallback: cross`（跨地域兜底，牺牲延迟保可用）或 `reject`（拒连）——按业务容忍度配置 |
| 单点风险（正视） | proxy-server 是公网关键路径；MVP 单实例 + agent 多 URL 自动重连可接受（C6 低流量）；HA（双实例 + VIP/DNS RR）列 Phase 3 |

## 7. 部署

### 7.1 组件与目录

```
tools/proxy/
  Readme.md            # 原始需求（不动）
  design.md            # 本文档
  go.mod               # 独立模块：libp2p/go-yamux/v5 (+ gopkg.in/yaml.v3)
  cmd/
    proxy-server/main.go
    proxy-agent/main.go
  internal/
    protocol/          # 元数据帧（PPv2 兼容）读写、心跳帧、版本协商
    geo/               # GeoIP 查询封装（GeoLite2 mmdb 或 CN CIDR 列表）
    registry/          # 节点 session 注册表、健康状态、选择与 fallback
    pipe/              # 双向 io.Copy + deadline/限额包装
  configs/
    server.yaml.example
    agent.env.example
  deploy/
    ca-init.sh         # 生成内部 CA + server/agent 证书（CN=nodeID）
    proxy-server.service
    proxy-agent.service
```

### 7.2 配置示例

`server.yaml`（proxy-server）：

```yaml
listen: ":443"            # 公网业务口（盲管道，不终结 TLS）
tunnel_listen: ":7000"    # agent 隧道口（mTLS）
public_addr: "api.example.com:443"   # 元数据帧 dst 地址
geoip:
  db: "/etc/nodeproxy/GeoLite2-Country.mmdb"   # 或 cidr_list 模式（零依赖）
  cn_region: "cn"
  default_region: "other"  # 外国 + 未知 IP 的地域
policy:
  fallback: "cross"        # cross=跨地域兜底 / reject=拒绝
  affinity_ttl: 0          # >0：同客户端 IP 粘同一节点（秒）；MVP 建议 0
limits:
  max_conns_per_ip: 64
  new_conns_per_ip_per_sec: 10
  max_conns_total: 10000
  idle_timeout: "10m"
nodes:                     # 权威映射，agent 不可自报覆盖
  - { id: "node-cn-01", region: "cn" }
  - { id: "node-us-01", region: "other" }
tls:
  ca:   "/etc/nodeproxy/ca.pem"
  cert: "/etc/nodeproxy/server.pem"
  key:  "/etc/nodeproxy/server.key"
```

agent 环境变量（与 tee-node 的 env 风格一致）：

```
NP_SERVER_URLS=tls://<vps>:7000          # 逗号分隔，多地址互备
NP_NODE_ID=node-cn-01
NP_LOCAL_TARGET=127.0.0.1:61000
NP_CERT=/etc/nodeproxy/agent.pem         # 0600
NP_KEY=/etc/nodeproxy/agent.key
NP_CA=/etc/nodeproxy/ca.pem
NP_FORWARD_PROXY_HEADER=0                # 预留：tee-node 未来支持 PP 时置 1
```

### 7.3 前置条件

- 公网 VPS 一台（用户自建，“我会做一个公网的转发”）；
- DNS：公开域名（如 `api.computeflux.ai`）A 记录 → VPS IP；
- **两个地域的节点都持有该域名证书**（现有 letsencrypt + `hack/copy_ssl.sh` 机制分发；TLS 端到端要求客户端落到哪个节点，哪个节点就有合法证书）；
- GeoIP 数据源：**GeoLite2-Country（已拍板）**——需 MaxMind 免费账号，下载 `GeoLite2-Country.mmdb` 放到 server 的 `geoip.db` 路径并定期更新；`cidr` 模式保留为开发/测试兜底；
- 节点清单：确认哪台机器是 CN（A）、哪台是外国（B），定 nodeID 命名（待定，纯配置项）。

### 7.4 构建与验证（已落地）

```bash
cd tools/proxy

# 构建（普通 Go，不进 TEE、不需要 ego）
go build -o proxy-server ./cmd/proxy-server
go build -o proxy-agent  ./cmd/proxy-agent

# 单测 + 竞态检测（含端到端集成测试：地域分流/兜底/拒绝/限连）
go test -race ./...

# 真实二进制冒烟：ca-init.sh 生成 CA/证书 → server.yaml（cidr 模式）+
# agent.env → 假后端（python3 -m http.server）→ curl 经公网入口取回内容，
# 并核对 server/agent 日志中 connID 一致（审计链验证）。
bash deploy/ca-init.sh --dir /etc/nodeproxy \
  --server-san "DNS:api.example.com,IP:<VPS_IP>" --node-ids "<nodeID>"
```

本地验证用 `configs/cn.cidrs.example`（含 `127.0.0.0/8` → cn）；生产用 GeoLite2。

## 8. 实施计划

### Phase 1 — MVP（✅ 骨架已完成，2026-12-07）

- ✅ 独立 module 骨架；元数据帧（PPv2 兼容）+ yamux session + mTLS；
- ✅ proxy-server：双监听、GeoIP 分流（geoip2/cidr）、静态地域表、最少连接选择 + 跨地域兜底、JSON 日志（connID 贯穿）；
- ✅ proxy-agent：外拨注册、心跳 + 本地健康探测（注册帧携带首次探测结果）、stream→回环盲管道、退避重连、审计日志；
- ✅ `ca-init.sh` + systemd 模板 + 配置样例；
- ✅ 单测 + `-race` 全部通过；集成测试覆盖：CN→A / 外国→B / 跨地域兜底 / 无健康节点拒绝 / per-IP 限连；
- ✅ 真实二进制冒烟：curl 经公网入口取回假后端内容，server/agent 日志 connID 一致（审计链验证）。
- ⏳ 待补（部署前置）：GeoLite2 mmdb 下载与更新机制、真实 VPS/域名/节点清单落地、压测（Phase 2）。

**验收对照（待真实环境复验）**：① 中国测试机 → 落到节点 A（本地冒烟已验路由逻辑）；② 外国测试机 → 节点 B；③ GQL WebSocket 订阅 + `/v1/*` SSE 流式正常（L4 盲管道天然支持，待真实 dapp 流量复验）；④ kill agent → 摘除 + 兜底/拒绝；⑤ agent 重启自恢复（退避重连已实现）；⑥ 无证书/错 nodeID 拒接（mTLS + CN 白名单已实现）。

### Phase 2 — 加固（约 +1 周）

- 指标导出（Prometheus 或 /metrics 文本：连接数/字节/错误 按地域）；per-IP 限额调参；GeoIP 热加载（SIGHUP）；idle timeout 对 WS/SSE 长连接实测；
- 部署完善：systemd/docker 双形态、日志轮转、接入 tee-node-monitor 体系（可选）；
- 压测验证低流量假设（如 100 并发连接、单流 10MB/s 持续 1h 无泄漏/无截断）。

### Phase 3 — 可选深化

- PPv2 转发开关落地（**前提：未来决策给 tee-node 加 PP wrapper**，与 C1 冲突需重新拍板）；
- 多 server HA（agent 双 session + VIP/DNS RR）；
- 地域上链：nodeID→region 改读主链 Subnet 合约 `RegionId`（治理定义，替代静态配置）；
- agent 上报 TEE measurement，server 只收证明通过的节点；
- 链 RPC 第二业务口分流。

## 9. 待确认项（评审时拍板）

| # | 事项 | 默认假设 |
|---|------|---------|
| 1 | 「真实 IP」验收标准 = 边缘日志 + 三段审计链（请求级对账），**接受节点进程内 `RemoteAddr` 不是真实 IP** | 是（§1.3 已论证：要改节点才能满足，与 C1 冲突） |
| 2 | 工具选型 = 手写 go-yamux（frp+nginx 仅作过渡备选） | 是（§2.1） |
| 3 | GeoLite2（需注册）vs CN CIDR 列表（零依赖） | **已拍板：GeoLite2**（2026-12-07）；CIDR 模式保留为开发/测试兜底 |
| 4 | 节点清单与 nodeID 命名（哪台 CN、哪台外国） | 待定（用户确认暂不确定；纯配置项，不阻塞开发） |
| 5 | `fallback: cross` vs `reject`（地域全灭时的行为） | cross（可用性优先） |
| 6 | 公开域名与 VPS 落实（DNS A 记录、节点证书覆盖核对） | 待定（同 #4） |

## 10. 决策记录

- **2026-12-07**：约束定稿 C1–C6（§1.2）；GeoIP 数据源拍板 **GeoLite2**（§9-3）；节点清单/域名/VPS 待定（§9-4/6，不阻塞开发）；Phase 1 MVP 骨架开工，代码在本目录（独立 go.mod 模块 `github.com/computeflux/nodeproxy`）。

## 11. L7 改造（2026-12-09）

### 11.1 动机

L4 盲管道下，客户端 TLS 握手要穿越 **客户端→VPS→隧道→节点** 全路径再原路返回（国际链路 RTT ≈ 370ms 时额外 +1.5~3s），且每条新 TCP 连接都要重走一遍。用户诉求：「做成 L7，连接做成 UDP 转发或 TCP 多路复用」；同时 tee-node 30152 已改为**明文 HTTP**。

**选型：TCP 多路复用（已有 yamux），不做 UDP/QUIC。** 理由：

1. 隧道本就是**单条 mTLS 长连接承载所有 stream**（yamux）——这就是 TCP 多路复用，开 stream 无需额外 RTT（SYN 与数据同批发送）。
2. 延迟痛点是「重复 TLS 握手走全路径」，QUIC 的 0-RTT/连接迁移/无队头阻塞并不对症；真正的收益来自 **TLS 在 VPS 终结**。
3. QUIC 引入新依赖（quic-go）、新协议面、UDP 防火墙风险，收益不成比例。将来若隧道队头阻塞成为实测瓶颈再评估。

### 11.2 新架构

```
Zed/客户端 ──HTTPS(TLS 在 VPS 终结)──▶ VPS:8443 [proxy-server L7]
                                        │  HTTP/1.1 over yamux stream（每请求一条，
                                        │  全部复用同一条 mTLS 长连接 = TCP 多路复用）
                                        ▼
                                   [proxy-agent] ──HTTP(连接池, 回环 keep-alive)──▶ 127.0.0.1:30152（明文 HTTP）
```

| 段 | 协议 | 说明 |
|----|------|------|
| 客户端→VPS:8443 | HTTPS（可选）/ HTTP | `business_tls` 配置 cert/key 即终结 TLS；握手只在客户端↔VPS（快段 1 RTT） |
| VPS→agent:7000 | mTLS + yamux（不变） | 数据流 = 元数据帧（PPv2 兼容，审计）+ HTTP/1.1 |
| agent→127.0.0.1:30152 | 明文 HTTP | `http.Transport` 连接池（MaxIdleConnsPerHost=64），回环零成本复用 |

### 11.3 关键设计点

1. **server 侧每请求一条 yamux stream**（`DisableKeepAlives`）：地域路由/跨节点重试的正确性优先于 stream 复用；开 stream 无额外 RTT，复用收益 negligible。选节点/写元数据帧在 `DialContext` 完成（Transport 拨号 ctx 保留请求 values，可拿到真实客户端 IP/地域/请求 ID）。
2. **agent 侧每 session 一个 `http.Server`**：yamux stream 适配成 `net.Listener`（`streamListener`，ch 只写不关、done 信号关闭，避免 send-on-closed panic），handler 为 `ReverseProxy` → 连接池回源。
3. **两侧 `FlushInterval: -1` + `DisableCompression: true`**：SSE/流式响应逐写 flush 不被缓冲；不做透明解压（否则流式被整体缓冲且改变 Content-Encoding 语义）。
4. **审计链保留**：元数据帧（connID/真实客户端 IP）照写照读；另加 `X-Request-Id` / `X-Forwarded-For/Proto/Host` 头。XFF 由 ReverseProxy Director 模式自动追加（Go ≥ 1.22），server 侧先 Del 客户端伪造值；agent 侧自动追加隧道对端 IP（标准链式语义，首值=真实客户端）。
5. **协议版本 v2**：数据面语义变更（盲管道 → 元数据帧+HTTP），注册时版本不匹配直接拒绝，防止 server/agent 混部。
6. **限流语义变更**：per-IP 限制从「TCP 连接」改为「在途请求」（keep-alive 下一条连接可承载多请求）；部署脚本默认 `new_conns_per_ip_per_sec` 10→50。
7. **业务口 TLS 终结默认可用**：部署脚本默认复用内部 CA 的 server.pem（SAN 含公开域名）；客户端不信任该 CA 时可用 `NP_PUBLIC_TLS_CERT/KEY` 提供公网证书，或 `NP_PUBLIC_TLS_DISABLED=1` 走明文 HTTP。脚本仍不签发公网证书。

### 11.4 延迟账本

| 项 | L4（改造前） | L7（改造后） |
|----|-------------|-------------|
| TLS 握手 | 全路径 2×RTT（≈740ms+） | 客户端↔VPS 1×RTT（快段） |
| 每请求建连 | 新 TCP + 隧道 stream + （当时）节点 TLS | 隧道 stream（无 RTT 开销）+ 回环池化连接（0 握手） |
| 剩余不可省 | — | VPS↔agent 链路物理 RTT（国际链路 ≈370ms，请求/响应字节必经） |

### 11.5 限制与已知边界

- 业务口只服务 **HTTP(S)**；非 HTTP 的裸 TCP 不通过业务口转发（L4 能力移除，git 历史可查）。特定端口通过独立 `port_forwards` 显式转发（如 19000/tcp），见 §12。
- **WebSocket 未验证**：ReverseProxy 的 Upgrade 路径理论上可穿透（两侧 hop-by-hop 处理由 stdlib 保证），未写测试；需要时补。
- agent 回源目标必须是**明文 HTTP**（30152 现状）；若将来目标改 HTTPS 需给 agent 加 scheme/证书配置。
- 测试假 backend 不能用 `io.Copy(w, r.Body)` 回显：dst 为 ResponseWriter 时走 net/http `ReadFrom` 嗅探路径（先写 512 字节 SniffLen），与流式请求体叠加会静默截断——测试已改用 ReadAll+Write 并注释说明。

### 11.6 测试覆盖

`internal/proxyserver/integration_test.go`：地域路由（cn/other）、跨地域兜底、全灭 503、审计头透传（XFF 首值/请求 ID）、per-IP 并发限流 429、POST 大 body 透传、SSE 流式即时性（首事件 <500ms，后端 600ms/事件）、业务口 TLS 终结（信任内部 CA 的 https 通、明文打 TLS 口回 400）。`-count=3/5` 无 flaky。

## 12. 端口转发（port_forwards：19000/tcp、19001/udp）

在 §11 的 L7 业务口之外，为 token-client 的 local_tunnel 与 P2P 打洞新增有边界的端口转发：

| 配置 | 用途 | 数据路径 |
|------|------|----------|
| `protocol: tcp` + `node` + `local` | 公网 TCP → 节点本机地址（如 `:19000` → `127.0.0.1:19000`，token-client local_tunnel 信令/兜底） | 公网 accept → 选指定节点 yamux stream → 元数据帧 `Target` TLV（`0xE2`）→ agent 拨节点本机目标 → `pipe.Bidir` 盲转发 |
| `protocol: udp` + `mode: stun` | STUN-lite 地址反射（`:19001/udp`，P2P 打洞） | proxy-server 直接应答 RFC 5389 Binding Request（返回 XOR-MAPPED-ADDRESS 观察到的源地址） |

要点：

- `19000/tcp 走 agent 隧道`：节点无公网 IP，必须由 agent 代为拨节点本机 `127.0.0.1:19000`；元数据帧新增私有 TLV `0xE2` 携带目标 `host:port`，缺省时仍走原 L7 HTTP 路径（与旧 agent 兼容；raw 转发需要新 agent）。agent 侧只允许回环目标，其他目标需用 `NP_FORWARD_TARGETS` 白名单（默认 `127.0.0.1:19000`；若 tee-node 在 Docker 容器中且 19000 未发布，需设为容器 IP:19000，如 `172.17.0.2:19000`）。
- **19001/udp 必须由 VPS 直接应答，不能隧道转发到节点**：若经隧道转发，节点只能看到 VPS/agent 的源地址，无法用于 NAT 穿透。
- 部署：`hack/nodeproxy-deploy.sh`（NP_ENV 默认 main）生成的 `server.yaml` 已包含 `local-tunnel`(19000/tcp) 与 `stun`(19001/udp)；VPS 防火墙/安全组需放行 TCP 19000 与 UDP 19001。
- 测试：`internal/stunlite` 单测（IPv4/IPv6 反射与解析）、`integration_test.go` 的 `TestPortForwardTCP` / `TestPortForwardSTUN`、协议 `Target` TLV 往返。

## 13. 按域名拆分流量（vhosts）与业务口多证书池（2026-12-30）

动机：test-api / api 两套环境合并到同一台 proxy-server，按请求域名把流量拆分到不同节点池（一台 VPS 服务多个域名）。

配置（均可选；不配置时行为与之前完全一致）：

```yaml
nodes:
  - { id: node-cn-01,   region: cn }   # 主 agent（api 域名）
  - { id: test-node-01, region: cn }   # 第二 agent（test-api 域名；deploy-test-agent 安装）
vhosts:
  - domain: api.example.com        # Host 精确匹配（Resolve 归一化小写/去首尾空白）
    nodes: [node-cn-01]            # 该域名可选节点白名单（必须出现在 nodes[] 中）
  - domain: test-api.example.com   # 一域名一 agent：各域流量走各自隧道
    nodes: [test-node-01]
business_tls:
  certs:                           # 多证书池：一域名一对证书，Go TLS 栈按 SNI 自动选择（与单 cert/key 互斥）
    - { cert: /etc/nodeproxy/api.pem,      key: /etc/nodeproxy/api.key }
    - { cert: /etc/nodeproxy/test-api.pem, key: /etc/nodeproxy/test-api.key }
```

路由语义：

- **Host 精确命中优先于 GeoIP**：命中后该请求可选节点被限制在 vhost 白名单内（`registry.PickIn` 的 allow 集合）；跨地域兜底同样受白名单约束——**域名之间互不兜底**（某域名节点全灭 → 503，不会泄漏流量到其他域名的节点）。
- **未命中 → 原有全局 GeoIP 路由**（vhostNodes=nil），完全向后兼容；限流 / 审计头 / SSE 透传逻辑不变。
- Host 归一化：小写 + 去端口（`net.SplitHostPort`）；HTTP/2 `:authority` 同路径处理。
- 多证书：`tls.Config.Certificates` 池 + 显式 `NextProtos: ["h2", "http/1.1"]`（ServeTLS 隐式做的 h2 启用，手动构造 listener 时必须保留，否则只剩 HTTP/1.1）；无 SNI / 未命中用第一对。
- **agent 侧零改动**：agent 仍只认 node ID + CA；域名 → 节点映射完全是 server.yaml 的权威配置（与 regionOf 同理念：不信任客户端自报）。
- 日志：业务访问日志与 `no healthy node` 告警新增 `domain` 字段，便于定位哪个域名无可用节点。

测试：`registry_test.go` 的 `TestPickInAllowSet`、`config_test.go` 的 `TestVHostConfigValidation`、`integration_test.go` 的 `TestVHostDomainRouting`（专属节点/归一化/未命中回退/域名隔离 503）与 `TestBusinessTLSPoolServes`。

合并迁移方案（test VPS 下线，2026-12-30 定）：**一个 server、两个 agent 各自建立独立隧道**——api.computeflux.ai→node-01（主 agent）、test-api.computeflux.ai→test-node-01（第二 agent：`deploy-test-agent` 安装 nodeproxy-agent-test.service，配置目录 /etc/nodeproxy-test，二进制 /usr/local/bin/proxy-agent-test——与主 agent 的 /usr/local/bin/proxy-agent 独立、部署互不影响；证书由主 CA 重签 CN=test-node-01，故无需 CA 合并；回源默认仍是同一台 tee-node（sgx:30152），`NP_TEST_LOCAL_TARGET` 可改指不同节点）；server 端 nodes[] 两条目 + `vhosts` 各域指向专属节点 + `business_tls.certs` 池（api LE + test-api LE）+ `listen_extra: [":443"]`（test-api 客户端走无端口 443，dapp/监控零改动）；部署脚本（main 环境）已把这些**内置为默认**、零环境变量（仍可用 `NP_VHOSTS` / `NP_LISTEN_EXTRA` / `NP_PUBLIC_TLS_TEST_CERT/KEY` 覆盖，`NP_TEST_DOMAIN=""` 关闭合并；第二域名证书默认取 `hack/ssl/test/<域名>-{fullchain,privkey}.pem`），server.yaml 先本地渲染并过 YAML 自检再写 VPS；**各组件部署相互独立**：`deploy-server` 只部署 server（不连带安装任何 agent），agent 分别用 `deploy-main-agent` / `deploy-test-agent` 安装，无链式 full-deploy 命令（原 `deploy` 已移除，误用会报错提示）；原 test profile（computefluxtest / deploy-to-test.sh）已移除。**test VPS 关机前还需处置**：certbot（test-api.computeflux.ai 证书续期 timer 在该机，需迁移续期链路）、actives.service(:9100)、minishop-ssr(:3001)。

## 14. 可插拔隧道信道：TCP+yamux / QUIC(UDP)（2026-12-30）

动机：agent↔server 隧道原为 TCP+mTLS+yamux，国际链路弱网/高 RTT（≈370ms）下单包丢失会触发整连接队头阻塞（ConnectionWriteTimeout 曾因此放宽到 30s）。QUIC 跑在 UDP 上，每流独立重传/流控、无跨流队头阻塞，适合作为可 A/B 测试延迟的替代信道。信道**可配置且可混跑**：server 同时监听两种，各 agent 按配置自选，旧 agent 不受影响。

### 架构（internal/tunnelx）

- `tunnelx.Session` 接口抽象复用会话（`OpenStream(ctx)` / `AcceptStream()` / `IsClosed()` / `Close()` / `Closed()` / `Transport()`），上层（registry、业务口 dialTunnel、forward 盲转发、proxyagent 数据面）不再感知底层传输。
- 两个适配器：`WrapYamux(sess, baseConn)`（TCP，默认信道）与 `WrapQUIC(conn)`（quic-go，UDP）。细节：`*quic.Stream` 缺 LocalAddr/RemoteAddr，由适配器用连接地址补齐；quic-go 无普通 Close()，`Close()` 异步 `CloseWithError(0,…)`；`IsClosed/Closed` 基于 `conn.Context()`。
- 注册窗口防挂死（「握手完成但始终不开控制流」）两信道各自实现：TCP 路径沿用底层 conn 读 deadline（`RegisterWindowSetter` 接口，server 在接受控制流前设置、拿到后清零）；QUIC 路径给 AcceptStream 挂临时期限 ctx + `MaxIdleTimeout` 兜底。
- **帧协议完全不变**：控制流（register/ack/heartbeat length-prefixed JSON）+ 数据流（PPv2 兼容元数据帧 + HTTP/1.1 / Target TLV 盲管道），`ProtoVersion` 维持 2——旧 TCP agent 与新 QUIC agent 混跑同一 server 安全。

### 配置

| 位置 | 旋钮 | 说明 |
|------|------|------|
| server.yaml | `tunnel_udp_listen: ":7000"` | 可选；配置后额外监听 UDP 上的 QUIC 隧道（可与 TCP 同端口号，独立 socket）；缺省空 = 仅 TCP |
| agent.env | `NP_SERVER_URLS` 条目 scheme | 裸 `host:port`=TCP（旧行为）/ `quic://host:port`（别名 `udp://`）/ `tcp://`；多地址按**偏好顺序**使用：排前面的优先建会话、失败自动落下一个，会话结束后回到头部重试（主信道恢复后自动接管，无需人工干预） |
| 部署脚本 | `NP_TUNNEL_UDP`（默认 1）、`NP_TUNNEL_TRANSPORT`（默认 quic） | server 渲染 tunnel_udp_listen；agent 写 agent.env 的 URL 列表：quic=`quic://url,url`（UDP 为主 TCP 兜底）/ tcp=裸 url（纯 TCP 旧行为）/ quic-only=单 `quic://url`（无兜底，实验用） |

### 安全与参数

- QUIC 复用 TCP 隧道同一套 mTLS 材料（同 CA/server/agent 证书）：强制 TLS 1.3 + `RequireAndVerifyClientCert` + ALPN `nodeproxy-tunnel/1`；CN 白名单校验、注册协议、心跳全部不变。
- `tunnelx.DefaultQUICConfig()` 两端共用（改一处同改）：KeepAlivePeriod 10s / MaxIdleTimeout 30s（对齐 yamux keepalive + 写停滞容忍）；单流接收窗口 initial 512KB、max 1MB（对齐 yamux MaxStreamWindowSize=1MB 的防 bufferbloat 策略）。
- ⚠️ 运维注意：VPS 安全组/防火墙需放行 UDP 隧道口（默认 7000）QUIC agent 才能接入；部分国际链路对 UDP 有 QoS/限速，生产切换前先在实际链路 A/B。

### 观测与 A/B 测试

- server 日志 `agent registered … transport=tcp|quic`；`Server.NodeTransport(id)`（测试/运维观测）；agent「registered」日志带 transport。
- A/B runbook：① `deploy-server`（默认双信道监听，安全组放行 UDP 7000）→ ② 默认即 QUIC 优先（`NP_TUNNEL_TRANSPORT=quic` 写入 `quic://url,url`），直接 `bash hack/nodeproxy-deploy.sh deploy-main-agent` / `deploy-test-agent` 即可 → ③ 对比 TTFB：`curl -sk -o /dev/null -w 'ttfb=%{time_starttransfer}s\n' https://api.computeflux.ai:8443/v1/models`（多次取 p50/p95）；回退只需 `NP_TUNNEL_TRANSPORT=tcp` 重新部署 agent（纯 TCP），两信道可长期共存。

测试：`tunnelx_test.go`（yamux/QUIC 适配器 512KB 回声、deadline、Close 语义、注册窗口超时）；`integration_test.go` 的 `TestEndToEndOverQUIC`（node-a 经 quic:// 注册并承载业务口请求 + raw 端口转发，node-b 保持 TCP，双信道混跑路由验证）；`config_test.go` 的 `TestTunnelUDPListenValidation`；`agent_test.go` 的 `TestSplitServerURL`。

### 2026-12-31 test-api 502 事故：QUIC 流额度耗尽（根因 + 修复）

**现象**：test-api.computeflux.ai 切 DNS 后正常运行 ~5.4h，12-31 04:30 起所有请求 502（`open stream to test-node-01: context deadline exceeded`，逐小时恶化 11→29→38 次）；api 域名（TCP）正常；心跳正常、节点始终显示健康（所以是 502 而非 503），QUIC 会话自注册后从未断开。

**根因**：quic-go 的 `Stream.Close()` **只关写方向**（发 FIN）不关读方向，与 net.Conn/TCP/yamux 的「Close=双向全关」语义不同，而代码库统一按全双工关闭假设编写。客户端流式中途断开（dapp SSE/长响应期间关页面、失败后重试风暴）时：server 端 `nodeConn.Close()` 只发 FIN → server 侧无人再读 → agent 侧响应写被流控窗口（initial 512KB / max 1MB）永久卡住 → 该流两端永不「完成」→ MAX_STREAMS 额度永不回补。每次断开永久泄漏一个流额度，5 小时真实流量后触顶 quic-go 默认并发流上限 `DefaultMaxIncomingStreams=100`，此后所有 OpenStreamSync 阻塞到超时。失败越多→重试/断开越多→恶化越快（与观测到的加速曲线吻合）。TCP/yamux 无并发流硬上限，故只有 QUIC 信道中招。

**修复**（回归测试全绿）：
1. **完全关闭语义**（`tunnelx.quicConn.Close`）：`Stream.Close()`（FIN）后补 `CancelRead(code)` 发 RESET_STREAM——双向彻底终止、立即解锁对端在途写、两端归还流控/并发流额度；幂等。回归测试：`TestQUICCloseUnblocksPeerWrite`（开流方关闭后对端 3MB 大写入必须立即报错解锁，旧语义下会永久卡死）+ `TestQUICStreamBudgetReclaimed`（串行 150 条 > 上限 100，开/回声/关全不阻塞且数据完整）。
2. **自愈回收**（`proxyserver.noteOpenStreamResult`，dialTunnel / handleForwardConn 接入）：同一节点连续开流失败达 `recycleAfterOpenFails=2` → 主动关闭该 session（异步、幂等）→ agent 秒级退避重连重注册，新会话额度清零——把「小时级中断」压成「秒级抖动」，对任何未来同类问题兜底。单测：`selfheal_test.go`。
3. **不要调大 `stream_dial_timeout`**：它是「在已建立会话上开出第一条流」的超时（健康时毫秒级），不是请求时长上限；LLM 长请求不受它约束——两端 http.Server 读写超时均为 0，长流程由 `limits.idle_timeout: 10m` 兜底（双向 10 分钟零字节才回收，token 流一直在发送、永不触发）。若改成 10m：每个卡住的请求会挂 10 分钟 × 3 次重试 = 单请求最坏 30 分钟，严格更差。

**运维观测**：server 日志出现 `recycling tunnel session: consecutive open-stream failures` ERROR 即自愈触发；修复后若仍频繁出现（小时级多次）说明另有累积路径，需进一步插桩。
