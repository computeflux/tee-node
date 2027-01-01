Rathole或者frp / 手写 go-yamux 作为方案做分流

# nodeproxy（tools/proxy）

公网 L7 转发：proxy-server（VPS 侧，TLS 终结 + GeoIP/vhost 路由 + 隧道终结）↔ proxy-agent（节点侧 sidecar，外拨 mTLS 隧道回源本机 tee-node）。完整设计见 [design.md](./design.md)。

## agent 镜像与构建

```bash
./build-agent-image.sh          # wetee/proxy-agent:<日期 tag> + latest；--push 推送 registry
TAG=my-tag ./build-agent-image.sh --push
```

`Dockerfile` 多阶段构建（golang:1.26-alpine 编译 CGO_ENABLED=0 静态二进制 → alpine:3.20 + ca-certificates，非 root `agent` 用户），成品约 17MB。tee-node-loader 的 `.env` 设 `AGENT_IMAGE=wetee/proxy-agent:<tag>` 后，面板「接入 Agent」页可一键启停。

## agent 统计端点（/stats）

`NP_STATS_ADDR` 非空时（如 `:9601`；**空 = 关闭，零暴露默认**）提供：
- `GET /stats` — JSON 快照：隧道状态（connected/server/transport/会话时长/累计注册/最近错误）、连接数（活跃 HTTP·端口转发、累计流、请求数）、流量字节（to_node/to_client 总量 + HTTP·端口转发分项）
- `GET /healthz` — 存活探针

计数为应用层载荷（HTTP body + 盲管道字节），不含隧道帧/加密开销；SSE 等长连接的字节在连接结束时记账（active 计数实时）。tee-node-loader 栈的 compose 已注入 `NP_STATS_ADDR=:9601` 并把宿主侧仅以回环发布（`AGENT_STATS_PORT`，默认 9601），面板 Agent 页轮询展示；裸机部署建议绑回环 `127.0.0.1:9601`。

## 配置

agent 配置全部走 NP_* 环境变量，见 [configs/agent.env.example](./configs/agent.env.example)（server 地址偏好列表 / node ID / 回源目标 / 转发白名单 / mTLS 材料 / 统计端点 / 调优）。