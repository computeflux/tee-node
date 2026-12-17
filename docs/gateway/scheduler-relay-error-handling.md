# 调度与转发异常处理指南

> 适用范围:AI Gateway 请求链路(`HandleRelay` → `Scheduler` → `ProviderClient` → SSE 转发)中**可能出现哪些异常、如何分类、如何处理、日志怎么读、故障怎么排查**。
>
> 设计原理见 [`scheduler.md`](scheduler.md) 与 [`ai-gateway-design.md`](ai-gateway-design.md);本文聚焦异常路径,所有行为均以代码为准(2026-12-14 校对)。

---

## 1. 请求路径总览

```mermaid
flowchart TD
    A[客户端请求 /v1/chat/completions] --> B{非验证者节点且携带加密 provider key?}
    B -->|是| P[proxyRelayToValidator: 整请求透明代理到验证者节点]
    B -->|否| C[HandleRelay: 鉴权 / 解析 model / sessionID]
    C --> D[Scheduler.Schedule 或 ScheduleStream]
    D --> E{resolveRoute 模型解析}
    E -->|模型不存在| X1[404 not_found]
    E --> F[tryOneModel: attempt 0 到 MaxRetries]
    F --> G[Select 选端点, 排除 dead/used/fail keys]
    G -->|全部被排除| G2{第二次机会?}
    G2 -->|可救| F
    G2 -->|不可救| X2[retries exhausted: 502 或 503]
    G --> H{breaker.Allow 熔断检查}
    H -->|熔断中| F
    H -->|放行| I{端点带加密 key?}
    I -->|解密失败| I2[resolve endpoint key failed: 下一轮重试同一端点]
    I2 --> F
    I -->|否或成功| J[ProviderClient.Do 或 Stream 调上游]
    J -->|成功| K[记录成功 + 熔断恢复 + session 亲和]
    J -->|失败| L[Classify 错误分类]
    L -->|client 或 cancel| X3[立即返回错误]
    L -->|auth| M[deadKeys 本次永不回访]
    L -->|rate_limit| N[usedKeys + 退避]
    L -->|transient| O[failKeys + 退避 + 清 session 亲和]
    M --> F
    N --> F
    O --> F
    K --> Q{流式?}
    Q -->|是| R[writeRelayStream: 同协议透传或跨协议转换 SSE]
    Q -->|否| S[写 JSON 响应]
    R --> T{出错?}
    T -->|客户端断连 ctx.Canceled| U[stream aborted by client: 按已发出 usage 计费, 不计失败]
    T -->|上游或其他错误| V[stream error: RelayFailure + 链上 FailCount]
```

关键文件:

| 文件 | 职责 |
|------|------|
| `pkg/services/gateway/api/relay_handler.go` | HTTP 入口、流式写出、错误→HTTP 状态映射、失败归因 |
| `pkg/services/gateway/scheduler/scheduler.go` | 调度主循环:选端点、重试、排除集、第二次机会、耗尽 |
| `pkg/services/gateway/scheduler/errors.go` | 错误分类(`Classify`)、`SchedError`、sentinel 错误 |
| `pkg/services/gateway/scheduler/concurrency.go` | 熔断器(`Breaker`)、并发信号量 |
| `pkg/services/gateway/scheduler/selector.go` | 端点筛选与排除原因(`noEndpointReason`) |
| `pkg/services/gateway/adaptor/client.go` | 上游 HTTP/SSE 客户端、`UpstreamError` 包装、流取消归因 |
| `pkg/services/gateway/api/optimizer.go` | `[RelayFailure]` / `[ScheduleFailure]` 记录、链上 FailCount、模型上下线通知 |

---

## 2. 错误分类(ErrorClass)

`Classify(err)`(`scheduler/errors.go`)按以下优先级分类:

| 分类 | 触发条件 | 语义(注释原文) |
|------|----------|------|
| `ClassCancel` | `errors.Is(err, context.Canceled)` 或 `context.DeadlineExceeded` | 客户端取消 |
| `ClassRateLimit` | 上游 429;或 message/code 含 `rate limit` / `rate_limit` / `ratelimit` / `quota exceeded` / `too many requests` | 限速,换端点 + 退避 |
| `ClassAuth` | 上游 401 / 403 / 402 | 凭证失效,换端点且本次请求永不回访 |
| `ClassTransient` | 上游 5xx(500–599);或错误文本含网络关键词:`connection refused` / `connection reset` / `no such host` / `timeout` / `tls handshake` / `eof` / `broken pipe` / `i/o timeout` / `dial tcp` / `oe_` / `openenclave` / `sgx` | 临时性错误,同端点退避后重试 |
| `ClassClient` | 其他 4xx(400/404/422 等) | 请求本身错,不重试、不换端点 |
| `ClassUnknown` | 以上都不匹配 | 兜底,不重试 |

注意:

- provider client 应把上游 HTTP 错误包装成 `*scheduler.UpstreamError{Status, Code, Message}`,分类才能利用状态码;裸网络错误(如 `Post "...": EOF`)走文本关键词匹配 → `ClassTransient`。
- `SchedError` 是 scheduler 暴露给上层的错误类型,带 `Class` / `Status` / `Message` / `Cause`;`SchedError.Is` **仅按 Class 匹配**,所以 `mapScheduleError` 先处理 `Status != 0` 再匹配 sentinel(否则所有 4xx 会被误判成 404)。
- sentinel 错误:`ErrNoHealthyEndpoint`、`ErrAllEndpointsDead`(auth 全死)、`ErrModelNotFound`、`ErrCanceled`。

---

## 3. 调度器(scheduler)异常处理

### 3.1 重试预算与退避

- 单模型内 `tryOneModel` 循环 `attempt = 0 .. MaxRetries`(默认 `MaxRetries=3`,共 **4 次尝试**)。
- 失败后按分类决定是否退避:`s.backoff(ctx, attempt)` = `BackoffInitial(200ms) << attempt`,上限 `BackoffMax(5s)`,乘 `0.8–1.2` 随机 jitter;退避可被 ctx 取消打断。
- 模型链 fallback:主模型耗尽后依次尝试 `FallbackModels`;`ErrAllEndpointsDead` **不短路**,让 fallback model 接管(日志 `fallback triggered` / `model failed, trying next`)。

### 3.2 三个排除集(deadKeys / usedKeys / failKeys)

每轮 `tryOneModel` 内维护三个 key 排除集,`skipSet()` 合并后传给 `Selector.Select`:

| 集合 | 写入时机 | 含义 | 生命周期 |
|------|----------|------|----------|
| `deadKeys` | `ClassAuth`(401/403/402) | 凭证失效 | **本次请求永不回访**;全部端点 dead → `ErrAllEndpointsDead` → 503 |
| `usedKeys` | `ClassRateLimit`(429) | 本轮已限流 | 本轮排除;池空时有"第二次机会"(见 3.3) |
| `failKeys` | `ClassTransient`(5xx/网络) | 本轮临时失败 | 本轮排除;池空时有"第二次机会"(见 3.3) |

`Classify` 之外的错误(`ClassClient` / `ClassCancel` / `ClassUnknown`)**不进排除集,直接返回错误**,不消耗剩余重试。

### 3.3 第二次机会(second chance)

`Select` 把所有候选都排除时返回 `(nil, reason)`,此时按顺序尝试"清空排除集再来一次":

1. **usedKeys 第二次机会**:`lastWasRateLimit && len(usedKeys) > 0` → 清空 `usedKeys` 重新 Select。语义:429 是滑动窗口限流,退避后窗口可能已滑过,同一批 key 可再试。日志:`clearing usedKeys for rate-limit retry`(DEBUG)。
2. **failKeys 第二次机会**(2026-12-14 新增):`len(failKeys) > 0 && len(deadKeys) == 0` → 清空 `failKeys` 重新 Select。语义:transient 是连接级瞬断(EOF/reset/5xx),退避后**同一端点**应该再试一次——这正是 `ClassTransient` 注释"同端点退避后重试"的本意。日志:`clearing failKeys for transient retry`(INFO)。
   - **守卫 `len(deadKeys) == 0`**:只要有 auth-dead 的 key,就绝不通过清 failKeys 变相"复活"任何端点。
   - **多端点模型行为不变**:还有健康端点时 Select 直接选中(failover 优先),只有"无可选项"时才清空 failKeys。
   - **修复前的问题**:单端点模型首次 transient 失败后,`failKeys` 排除了唯一端点 → `no available endpoint` → 直接 502,"retrying after backoff" 日志名不副实(详见 §7 案例 1)。
3. 两次机会都用尽仍为 nil → 记 `lastUpstreamErr = no available endpoint for model <m> at attempt <n>: <reason>` 并 break 进入耗尽处理。

`reason` 来自 `Selector.noEndpointReason`,把过滤分项拼成一句:`all N endpoint(s) filtered out (disabled=X[likely insufficient balance/inactive], excluded=Y[dead/rate-limited], model_M=Z, concurrency_full=W, zero_score=V)`——`excluded` 即 dead/used/fail 三个排除集的并集大小。配套 WARN 日志 `selector: no candidate endpoint` 给出同样的分项计数。

### 3.4 熔断器(Breaker)

每端点一个熔断器(key = `Provider + KeyID`),状态 `closed / open / half_open`:

| 参数 | 默认 | 说明 |
|------|------|------|
| `BreakerTickInterval` | 5s | 后台评估周期(`Scheduler.Start` 启动) |
| `MinSampleSize` | 20 | 窗口内总请求数低于此值不评估 |
| `FailureRate` | 0.5 | 错误率阈值 |
| `OpenDuration` | 10s | open 持续时间,到期转 half-open |
| `HalfOpenProbes` | 3 | half-open 探测次数(成功/失败**分开**计数,混合结果不会耗尽探测预算) |

- **错误率口径**:`Tick` 只统计 `ErrorCount429 + ErrorCount5xx`(transient + rate-limit);**auth / client 错误不计入熔断错误率**(auth 走 deadKeys 机制,client 是请求本身的问题)。
- 每次端点调用失败都会 `breaker.RecordFailure`(auth/rate-limit/transient 三类);成功 `RecordSuccess`。
- half-open 期间:3 次探测成功 → `closed`(`breaker closed after half-open success`);3 次失败 → 重新 `open`(`breaker reopened after half-open failure`)。
- 调度循环里 `breaker.Allow(ep.metrics)` 不放行时跳过该端点(`breaker blocked`,DEBUG),继续下一轮尝试。
- 熔断打开期间该端点对所有请求不可用,直到 `openUntil` 过期。

### 3.5 Session 亲和(affinity)

- `attempt == 0` 时,同一 `SessionID` 优先复用上轮端点(命中上游 KV cache);前提:端点仍在路由中、`Enabled`、模型匹配、并发未满、score > 0、熔断放行。
- 缓存端点已被 `deadKeys`/`usedKeys` 排除,或已不在路由中 → 清缓存走正常 Select。
- 调用成功 → `affinity.Set` 记录;**transient 失败 → `affinity.Delete`**,避免下轮又绑回故障端点。

### 3.6 端点密钥门限解密(resolve endpoint key)

端点带加密 provider key(`ep.ProviderKeyID != 0`)时,调上游前必须经 `EndpointKeyResolver` 解密(实现由 gateway 层注入,走 `providerkey.ReencryptProviderKeyViaP2P` 三节点门限重加密):

| 情况 | 行为 |
|------|------|
| 解密成功 | `ep.KeyValue` 填入明文,继续调上游 |
| 解密失败(含 `ErrDKGNotReady`) | 日志 `resolve endpoint key failed`,记入 `lastUpstreamErr`,**`continue` 下一轮重试同一端点**(不进 dead/used/fail 任何排除集) |
| 有加密 key 但未注入 resolver | **fail-closed**:日志 `endpoint key resolver not injected`,绝不带空 key 调上游 |
| 本节点是非验证者(无 resolver) | 入口 `proxyRelayToValidator` 把整请求透明代理到验证者节点,本节点不接触明文 key;代理失败 → 502 |

`ErrDKGNotReady`(`tee-chain/facade.go`,文本 `dkg not ready`)是**临时态**:DKG 未初始化、本节点份额/群公钥未就绪、或 P2P 收集重加密应答超时(`timeout collecting provider key shares: got X need T`,默认门限 3)都会返回它。调度器会按重试预算重试;若三节点 DKG 长期未就绪(刚启动/密钥未分发/P2P 不通),表现为 `resolve endpoint key failed` 反复出现最终 `retries exhausted`(§7 案例 3)。

### 3.7 耗尽与错误回传

循环结束后:

1. 若路由内**所有**端点都在 `deadKeys` → `ErrAllEndpointsDead`(日志 `all endpoints dead`,ERROR)→ 上层映射 **503**。
2. 否则构造耗尽错误:
   - `lastUpstreamErr` 是 `*UpstreamError`(带上游状态码)→ 包成 `SchedError{Class: lastClass, Status: ue.Status, ...}`,**透传上游状态码**(如上游 503 耗尽 → 客户端拿到 503);
   - 否则(纯网络错误如 EOF)→ `retries exhausted for model <m>: <lastUpstreamErr>` → 上层映射 **502**。
3. 日志 `retries exhausted`(ERROR)带 `attempts` / `dead_count` / `last_error`,`last_error` 可能是最近一次真实上游错误,也可能是 `no available endpoint ...: <reason>`。

---

## 4. 转发(relay)层异常处理

### 4.1 调度失败(还没碰到上游)

`Schedule` / `ScheduleStream` 返回错误时:

- `mapScheduleError` 映射 HTTP 状态(见 §5),`writeProtocolError` 按入口协议(openai / anthropic)写错误体;
- 日志 `[relay] schedule error` / `[relay] stream schedule error`;
- `recordScheduleFailure`:日志 `[ScheduleFailure]`,向用量通道推 `failCount=1`(结算时上链),并在模型不可用(无可用端点/凭证全失效)时给用户推 `model_offline` 通知(带冷却);恢复后由 `notifyModelAvailable` 推 `model_restored`。

### 4.2 流式转发(writeRelayStream)

调度成功后开始向客户端写 SSE。异常归因是这一层的核心:

| 异常 | 来源 | 归因 | 处理 |
|------|------|------|------|
| 上游正常结束 | `s.Next` 收到 `io.EOF` | 正常 | 发出末尾残留字节,返回 `IsFinal` chunk,正常计费 |
| **客户端断连** | 请求 ctx 取消;watchdog/transport 先关连接,读侧拿到裸 `use of closed network connection` | `sseStream.ctxErr` 检查 caller ctx 与 stream ctx,**归因为 ctx 错误**(`context.Canceled`) | `HandleRelay` 识别后只打 `stream aborted by client`,**不计 provider 失败**(不发 `[RelayFailure]`、不记链上 FailCount、不污染熔断统计);**计费按已发出的 usage 走** |
| 写客户端失败(broken pipe 等) | `w.Write` 出错且 `ctx.Err() != nil` | 同上,归因 ctx 错误 | 同上 |
| 上游流中途断开(ctx 活着) | `readLine` 非 EOF 错误且 ctx 未取消 | 保留原始错误 `read sse: <err>` | `[relay] stream error` + `EmitProviderMetric(false)` + `recordRelayFailure`(链上 FailCount) |
| 畸形超长 SSE 单行 | 超过 `sseMaxLineBytes` | `sse line exceeds ... bytes limit` | 按上游错误处理,防止内存无限增长 |
| 上游成功响应超限 | 超过 `upstreamErrorBodyLimit` | 显式报 `upstream success response exceeds ... bytes limit` | 不返回截断的损坏 JSON |
| 跨协议转换失败 | `streamConvert` | 转换错误 | 按失败处理 |

**客户端断连 vs provider 故障的区分(2026-12-14 修复)**:修复前,客户端断连时读侧拿到裸 `use of closed network connection`,被记成 provider 故障(`[RelayFailure]` + 链上 FailCount + 熔断统计污染)。修复点:

- `adaptor/client.go` `sseStream.Next`:`readLine` 出错后先 `ctxErr(ctx)` 检查,ctx 已结束则返回 ctx 错误而不是裸网络错误;
- `api/relay_handler.go` `writeRelayStream`:`w.Write` 出错时若 `ctx.Err() != nil` 返回 ctx 错误。

**长流式响应与 WriteTimeout**:流式响应可能跑数分钟,`http.Server.WriteTimeout` 全局生效会强关连接。`HandleRelay` 在写首字节前用 `http.ResponseController.SetWriteDeadline(time.Time{})` 把 per-request 写超时清零(生命周期交给 ctx);不支持时静默退化到服务级 WriteTimeout(600s 兜底),`http.ErrNotSupported` 不刷日志。

### 4.3 非流式转发

- 跨协议转换失败(`convertResponse`)→ **500** + `[relay] convert error` + `recordRelayFailure`;
- 写响应体失败 → 仅日志 `[relay] write response body error`(响应已无法挽回,不计失败);
- 成功 → `recordRelayUsage` 按 usage 计费(同时触发 `model_restored` 通知,若该用户+模型曾被标记不可用)。

---

## 5. 错误 → HTTP 状态映射(mapScheduleError)

按顺序匹配:

| 条件 | HTTP 状态 | 错误类型(typ) |
|------|-----------|----------------|
| `SchedError.Status != 0`(上游带状态码,优先于 sentinel 匹配) | 透传上游状态码 | 429 → `rate_limit`;其他 4xx → `invalid_request`;5xx → `upstream_error` |
| `ErrModelNotFound` | 404 | `not_found` |
| `ErrNoHealthyEndpoint` / `ErrAllEndpointsDead` | 503 | `server_error`(`no available endpoint`) |
| `ErrCanceled` | 400 | `invalid_request`(`request cancelled`) |
| 其他(含纯网络错误的 `retries exhausted`) | **502** | `server_error` |

> **QA-R3 起**:`SchedError.Status != 0` 分支的 message 不再泛化为 `client error`,
> 而是透传上游真实错误体(scheduler `clientErrorMessage`);上游错误体为结构化 JSON 时
> 提取其 message/code。上游 400/422 且请求含 tool workflow、上游未自带 code 时,附加专用
> 错误码 `tool_call_id_rejected`(OpenAI 入口写 `error.code`,Anthropic 入口以
> `[code]` 前缀拼入 message)。详见 [`tool-call-id-contract.md`](tool-call-id-contract.md)。

---

## 6. 日志速查表

### 调度器(scheduler)

| 日志 | 级别 | 含义 |
|------|------|------|
| `schedule begin` / `schedule success` / `schedule failed` | DEBUG/INFO/ERROR | 一次调度的开始/成功/最终失败 |
| `fallback triggered` / `model failed, trying next` | INFO/WARN | 主模型耗尽,切 fallback 模型 |
| `endpoint selected` / `endpoint call success` / `endpoint call failed` | DEBUG/INFO/WARN | 端点选中/调用成功/调用失败(带 `error_class`) |
| `selector: no candidate endpoint` | WARN | Select 无候选,带 disabled/excluded/model/concurrency/score 分项 |
| `no available endpoint` | WARN | 排除集(含第二次机会后)仍无可选项,即将耗尽 |
| `retries exhausted` | ERROR | 重试预算用尽,`last_error` 带根因 |
| `all endpoints dead` | ERROR | 所有端点 401/403/402 → `ErrAllEndpointsDead` |
| `auth error, marking key dead` | INFO | 401/403/402,key 进 deadKeys |
| `rate limit, backing off` | INFO | 429,key 进 usedKeys + 退避 |
| `transient error, retrying after backoff` | INFO | transient 失败,key 进 failKeys + 退避 |
| `clearing usedKeys for rate-limit retry` | DEBUG | 429 周期耗尽,清 usedKeys 给第二次机会 |
| `clearing failKeys for transient retry` | INFO | transient 池空,清 failKeys 给同端点第二次机会 |
| `breaker opened due to high failure rate` / `breaker reopened after half-open failure` / `breaker closed after half-open success` | WARN/WARN/INFO | 熔断开/重开/恢复 |
| `breaker blocked` | DEBUG | 熔断拒绝放行该端点 |
| `resolve endpoint key failed` | ERROR | 门限解密失败(常带 `dkg not ready: timeout collecting shares: got X need T`) |
| `endpoint key resolver not injected` | ERROR | 有加密 key 但无 resolver,fail-closed |
| `session affinity hit/stale/recorded` | DEBUG | 会话亲和命中/失效/记录 |
| `skipping dead/used/failed key` | DEBUG | Select 结果命中排除集(防御性跳过) |

### 转发层(relay / adaptor)

| 日志 | 含义与处理 |
|------|------|
| `[relay] httpStream transport error ... err=Post "...": EOF` | 上游连接层错误(发请求阶段),会被 Classify 为 transient |
| `[relay] schedule error` / `[relay] stream schedule error` | 调度失败,已映射 HTTP 状态写给客户端 |
| `[relay] stream aborted by client` | **客户端断连,良性**:不计失败,按已发出 usage 计费 |
| `[relay] stream error` | 流式转发中途出错(ctx 活着),计 provider 失败 |
| `[RelayFailure] <providerID> <model>` | 一次 relay 失败已记入用量通道(结算上链 FailCount) |
| `[ScheduleFailure] <providerID> <model> <err>` | 一次调度失败已记录;可能伴随 `model_offline` 通知 |
| `[relay] convert error` | 跨协议转换失败 → 500 |
| `[GATEWAY] contract lookup returned nil for hexHash=<h>` | blake2b-256(apiKey) 在 gateway 合约上查不到 → **客户端 API key 未注册**(客户端问题,非服务端);同一 hash 反复出现 = 客户端拿未注册 key 重试 |

### 侧链/网络(易误读,附判定)

| 日志 | 判定 |
|------|------|
| `TX-POOL last commit > 3s, notify apply immediately` | **正常**:交易池发现距上次提交 >3s,按需触发出块(`tee-chain/tx_pool.go` `SubmitContractWithDedup`)。后面跟着 `add tx of gateway` → `Finalize Block` 即链路健康;侧链区块本就按需产生,空闲期没有 `Finalize Block` 不代表卡住 |
| `P2P PubkeyFromPeerID Receive from unknown node <id> fallback to peer ID` | **黄色警告**:收到 P2P 消息但对端 peer 不在本节点 `nodekeys` 列表,`msg.From` 退化为 peer ID(`pkg/network/bft-bridge/receive.go`)。偶发良性;若大量重复出现且伴随门限解密超时,检查各节点 node 列表/genesis boot nodes 是否一致、P2P 连通性 |
| `ReencryptProviderKeyViaP2P timeout collecting provider key shares: X / 3` | 门限重加密应答收集超时(收到 X 份,门限 3)。`ErrDKGNotReady` 属临时态,调度器会重试;持续出现 → 查三节点 DKG 状态与 P2P 互通 |

---

## 7. 典型案例(2026-12-14)

### 案例 1:单端点 + 上游瞬断 EOF → 502(已修复)

**现象**:

```
[ERROR] [relay] httpStream transport error ... err=Post "https://api.commandcode.ai/provider/v1/chat/completions": EOF
[WARN]  endpoint call failed ... error_class=transient status=0 ... latency=28.2s attempt=0
[INFO]  transient error, retrying after backoff
[WARN]  selector: no candidate endpoint ... skipped_excluded=1 ...
[WARN]  no available endpoint ... all 1 endpoint(s) filtered out (... excluded=1[dead/rate-limited] ...)
[ERROR] retries exhausted ... last_error=no available endpoint for model deepseek-v4.1-flash at attempt 1: ...
[relay] stream schedule error ... → HTTP 502
```

**根因**:模型只有 1 个端点;上游(Cloudflare 侧)在 ~28–47s 后关连接属瞬断(transient)。但 `ClassTransient` 分支把唯一端点记入 `failKeys` 后,下一轮 `Select` 把它排除 → "no available endpoint" → 直接 502。"retrying after backoff" 对单端点模型是空话。后续请求自行恢复,印证是上游瞬断。

**修复**:`tryOneModel` 增加 failKeys 第二次机会(§3.3):池空且失败全是 transient(`len(failKeys) > 0 && len(deadKeys) == 0`)时清空 `failKeys` 重新 Select,给同一端点退避后的重试机会。回归测试 `TestIntegration_SingleEndpointTransientSecondChance`(单端点 + 首次 EOF + 第二次成功)。

**排查要点**:看到 `excluded=1` 且 `endpoints=1`,先确认排除集来源(auth?rate-limit?transient?);`error_class=transient status=0` + `Post ...: EOF` 即上游连接层瞬断。

### 案例 2:客户端断连被误记为 provider 故障(已修复)

**现象**:`[relay] stream error ... read sse: read tcp 172.17.0.5:xxxxx->...:443: use of closed network connection` + `[RelayFailure]`。

**根因**:客户端提前断开 → 请求 ctx 取消 → watchdog/transport 先关连接 → 读侧拿到裸 `use of closed network connection` 而非 ctx 错误 → 被当成上游故障记链上 FailCount、污染熔断统计。

**修复**:`sseStream.Next` 与 `writeRelayStream` 在返回错误前检查 ctx(§4.2),归因为 `context.Canceled`;`HandleRelay` 按 `stream aborted by client` 处理。

**排查要点**:`use of closed network connection` / `broken pipe` 类错误,先确认请求 ctx 是否已取消(客户端是否主动断开);修复后此类断连只会打 `stream aborted by client`。

### 案例 3:DKG 未就绪 → resolve endpoint key failed → retries exhausted

**现象**:

```
ReencryptProviderKeyViaP2P  timeout collecting provider key shares: 1 / 3
[ERROR] resolve endpoint key failed model=... err=threshold decrypt: dkg not ready: timeout collecting shares: got 1 need 3
[ERROR] retries exhausted ... last_error=resolve endpoint key: threshold decrypt: dkg not ready: ...
```

**性质**:`ErrDKGNotReady` 是临时态。调度器对解密失败的端点按重试预算重试(不进排除集);若三节点 DKG 长期未就绪(刚启动、密钥未分发、P2P 不通、节点列表不一致),4 次尝试全部失败 → `retries exhausted` → 502。

**排查**:① 三节点 DKG 状态(群公钥/份额是否生成,`validator_dkg_key.sealed` 是否加载);② P2P 互通(是否伴随大量 `PubkeyFromPeerID Receive from unknown node`——对端不在 nodekeys,检查 genesis boot nodes / persistent peers 是否三节点一致);③ 门限配置(收集到 X 份,门限 T,需 ≥ T 份有效应答)。

### 案例 4:`contract lookup returned nil` → API key 未注册(客户端问题)

`[GATEWAY] contract lookup returned nil for hexHash=<h>` 反复出现且 hash 不变 = 客户端用**未在 gateway 合约注册**的 API key 重试。服务端行为正确(拒绝),需客户端注册 key 或换用已注册 key。

### 案例 5:"服务端卡住了?" → 实际是按需出块 + 正常结算触发

怀疑依据:`TX-POOL last commit > 3s, notify apply immediately`。**实际链路健康**:侧链区块按需产生(空闲期无 `Finalize Block` 属正常);该行是交易池在距上次提交 >3s 时主动触发出块;随后 `[SETTLE] SUBMIT` → `TX-POOL add tx of gateway` → `Finalize Block => <h>/<h+1>` 完整跑通即结算正常。判定方法见 §6 侧链表。

---

## 8. 排查清单(502 / 调度失败 / 流中断)

1. **看 `retries exhausted` 的 `last_error`**:
   - `resolve endpoint key: ... dkg not ready` → 走案例 3(DKG/P2P);
   - `no available endpoint ... excluded=N` → 看 `selector: no candidate endpoint` 分项:`disabled`(余额不足/未启用)、`excluded`(dead/used/fail)、`model_mismatch`、`concurrency_full`、`zero_score`;
   - `Post "...": EOF` / `connection reset` 等 → 上游瞬断,确认是否单端点模型(修复后应自动退避重试);
   - 带上游状态码(如 `status=503`)→ 上游真故障,看是否该熔断/换 key。
2. **看 `error_class`**:`transient`(退避重试)/ `rate_limit`(换 key + 退避)/ `auth`(永不回访)/ `client`(请求本身错,检查请求体)。
3. **看熔断**:`breaker opened` 日志确认是否端点被熔断;half-open 探测成功会自动恢复。
4. **流式错误看归因**:`stream aborted by client`(良性,客户端断连)vs `stream error`(计失败)。
5. **`[ScheduleFailure]` / `[RelayFailure]`** 会进结算 FailCount;确认是真实失败还是归因错误(案例 2 修复前会误记)。
6. **别误判侧链**:`TX-POOL last commit > 3s` 是正常按需触发;用后续 `Finalize Block` 序列确认链健康。

---

## 9. 相关测试

| 测试 | 覆盖 |
|------|------|
| `scheduler.TestIntegration_SingleEndpointTransientSecondChance` | 单端点 transient(EOF)第二次机会重试成功(案例 1 回归) |
| `scheduler.TestIntegration_RateLimit429` | 429 退避 + usedKeys 第二次机会 |
| `scheduler.TestIntegration_RetryAndFallback` | transient 重试耗尽后 fallback 模型接管 |
| `scheduler.TestIntegration_AuthDeadKey` | 401 全死 → `ErrAllEndpointsDead` |
| `scheduler.TestIntegration_CircuitBreaker` / `TestBreaker_*` | 熔断开/恢复/half-open 探测 |
| `adaptor.TestSseStream_ContextCanceledDuringRead` | 断连时流读错误归因为 ctx 错误(案例 2 回归) |
| `adaptor.TestSseStream_UpstreamReadErrorNotMaskedByLiveCtx` | ctx 活着时上游读错误不被误归因为 ctx 错误 |
| `providerkey.TestReencryptProviderKeyViaP2P_DKGNotReadyIsTemporary` | DKG 未就绪属临时态(`ErrDKGNotReady`) |

---

## 10. 部署说明

本文描述的 failKeys 第二次机会(§3.3)与流式断连归因修复(§4.2)于 **2026-12-14** 落地。生产/测试容器若仍运行旧二进制,需重新构建部署(`./hack/build.sh` 或 v2 的 `cache/node-v2-deploy-docker.sh`)后生效。