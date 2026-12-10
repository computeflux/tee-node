# 存储键清单：共识状态 vs 节点本地（同步 vs 不同步）

> 状态：与 `_contract_` 命名空间方案（见 `state-trie-persistence-plan.md`）同步维护。
> 新增/改动的存储键必须登记到本文档，并保证「写入方与状态根取范一致」。

## 0. 判定标准（如何决定一个值是否进状态根）

一个值**必须进共识状态根（= 需要多节点完全一致）**，当且仅当它同时满足：

1. **由确定性输入推导**：区块交易、区块时间（blockTime）、创世配置、DKG 群密钥等；**绝不能用 `time.Now()`、`rand`、本机状态**在共识执行路径里生成。
2. **影响后续共识判定**：余额/nonce/权限/防重放/密钥材料等，任何节点的值不同都会导致对同一笔交易的执行结果产生分歧。
3. **写入走区块事务（block txn）**：在 FinalizeTx/FinalizeBlock 的 txn 内提交，与 AppState 原子落盘。

不满足以上任何一条的（会话、缓存、限流计数、节点自己的消息队列、部分签名收集、跨链扫描进度、本机密封密钥等）都是**节点本地**：各节点独立读写，绝不参与状态根。节点本地数据允许重启后重建、允许各节点不同。

**命名规则（当前实现）**：

- 共识键统一在 **`_contract_`** 前缀下（状态根取范 = 单前缀测试，见 `tee-chain/state_root.go`）。合约键由 contractgen 生成为 `_contract_<pkg>_<keyPfx>`；手写共识锚点用 `_contract___<域>_<key>`。
- 节点本地键保持各自命名空间（`WEB3AUTH`、`GATEWAY`、`G`、`secret`…），前缀测试自然排除。
- 底层规则：`comboKey("", k)` = `k`（空命名空间 = key 已全限定）。

## 1. 共识状态（同步，参与状态根）

### 1.1 合约存储 `_contract_<pkg>_*`（contractgen 生成）

所有合约状态键统一为 `_contract_<pkg>_<keyPfx><suffix>`（由 contractgen 从 `store:"keyPfx:…"` tag 生成），整族参与状态根；具体键以各合约 `*_gen.go` 构造函数为准，不在本文档逐键展开。

| 合约命名空间 | 内容范围 |
|---|---|
| `_contract_gov_*` | 治理：成员余额/授权、轨道、提案与投票、支出、sudo、全局开关与计数器、运行时版本升级记录（runtime_version/meta/at_height） |
| `_contract_auth_*` | 鉴权：业务配置（SMTP/OAuth）、**门限密封 seed 密文**（明文永不落链）、用户认证数据/私钥的门限加密密文 |
| `_contract_gateway_*` | 市场：积分余额/用量、模型/供应商/路由目录、API key、用量上报与审计、充值/结算/提现历史与防重放 nonce |
| `_contract_batch_*` | 聚合调用（hub call）记录与状态（跨链出向请求，全链一致） |
| `_contract_c2c_*` | C2C：汇率策略、平台余额、授权码、节点授权、商户托管、释放防重放、买家日限额 |

### 1.2 手写共识锚点 `_contract___<域>_*`

| 键 | 内容 | 写入方 |
|---|---|---|
| `_contract___inited_<contract>` | 合约是否已 Init（防重复初始化） | `runtime.go`（block txn） |
| `_contract___g_epoch` / `_contract___g_epoch_status` | 纪元号与纪元状态（epoch status 由 FinalizeBlock 用区块时间写） | `epoch.go`（block txn） |
| `_contract___g_dkg_pub_key` / `_contract___g_dkg_pub_commits` | **当前纪元** DKG 群公钥/承诺（经 EpochEnd 系统交易提交，共识确定） | `epoch.go`（block txn） |
| `_contract___g_dkg_genesis_pub_key` / `_contract___g_dkg_genesis_pub_commits` | **创世代**群公钥/承诺锚点（首次 SetEpoch 冻结，seed 加解密永远用它） | `epoch.go`（block txn） |
| `_contract___g_validator<i>` | 当前纪元侧链验证人列表 | `epoch.go`（block txn） |
| `_contract___g_tx_sync_transaction_<chainID>` | hub 同步批次标记（HubSyncStep2/End；写 **blockTime**，注释明确为防分歧设计）→ 归入共识 | `tx_to_realy.go`（block txn） |
| `_contract___relay_nonce_<chainID>` | 主链 → 子网 relay 事件 nonce（防重放，CheckTx/FinalizeTx 共识判定用） | `relay/engine.go`（block txn） |
| `_contract___nonce:<type>:<callerHex>` | 合约调用者 nonce（交易防重放，每节点必须一致） | `tx_nonce.go`（FinalizeTx） |

## 2. 节点本地（不同步，不参与状态根）

### 2.1 Web3Auth / auth 服务会话（namespace `WEB3AUTH`）

| 键 | 内容 |
|---|---|
| `WEB3AUTH_u:<email>` / `c:*` / `r:*` / `ro:*` / `k:*` | 用户会话、challenge、恢复流程、邮件加密 key 缓存 |
| `WEB3AUTH_sig:<token>` | 签名登录会话（一次性） |
| `WEB3AUTH_o:<email>` | OTP 验证码 |
| `WEB3AUTH_otp_daily:<day>:<email>` | OTP 每日限流计数 |
| `WEB3AUTH_wn:<addr>:<nonce>` / `fl:*` | 钱包 nonce 会话、限流 |

全部是会话/TTL/限流数据：由各节点服务进程直接读写（`CacheKey`/`SetKey`），允许各节点不同，重启可丢。

### 2.2 API 网关缓存与计数器（namespace `GATEWAY`）

| 键 | 内容 |
|---|---|
| `GATEWAY_token_by_key:<key>` / `refresh_token:<token>` | 网关注入 token / refresh token（带过期索引 `expire:<ts>:*`） |
| `GATEWAY_next:<key>` | **本地自增 id 分配器**（缓存/记录 id；不是链上 id——链上 id 用合约的 `*_next_id`，在共识内） |
| gateway cache expire index（`cache_expire_index.go`） | 缓存过期索引，纯本地 GC 辅助 |

### 2.3 共识运行时的节点本地簿记（namespace `G`，raw）

| 键 | 内容 |
|---|---|
| `G_partial_sig_<txIndex>_<chainId>_<user>` | 收集到的区块部分签名（DKG 门限签名聚合的中间材料，逐节点交换，不进状态） |
| `G_tx_index_<txIndex>_<chainId>_hubcalls` / `_call` | 出站 hub call 的本地索引与已构造 ChainCall 缓存（回退路径） |
| `G_tx_err_pool_*` | 跨链调用失败重试池（含失败次数/退避时间，用本机时间） |
| PersistChan 队列：`back_tx`、`dkg:<pubkey>` | 本节点待发送的 DKG/共识消息持久队列（重启恢复用，节点私有） |

⚠️ 历史坑：这些键曾经与 epoch/DKG 共识键共用 `GLOABL_STATE = "G"`；现在 `GLOABL_STATE = "_contract___g"`，节点本地簿记固定用 raw `"G"`。**新增节点本地簿记时不要复用 `GLOABL_STATE`。**

### 2.4 秘密与密封数据（namespace `secret` / `disk`）

| 键 | 内容 |
|---|---|
| `secret_<userHex>_<index>` | 用户的**门限重加密秘密份额**（proxy-re-encryption reply；用户↔节点集之间的秘密分发，逐节点交换） |
| `disk_<userHex>_<index>` | 磁盘持久化的秘密条目 |

密文份额本身是节点间 P2P 产物，各节点持有的份额不同 → 不能进状态根。

### 2.5 引擎内部键

| 键 | 内容 |
|---|---|
| `_appstate`（`AppStateKey`） | AppState（含 StateRoot）序列化，与区块批次原子写；它是根的**载体**，不参与根计算 |
| `_trie_v1_node_*` / `_trie_v1_val_*` / `_trie_v1_meta_*` | Trie 持久化节点/外置值/元数据（`SetInternal`，不入 Writes()，永不参与根） |

### 2.6 CometBFT 共识引擎数据库（独立 DB，非 SECRET_DB）

`cometbft_db.go` 是包装层：block store / state store / index DB（块哈希、提交签名、Merkle proof、区块索引等）。由 CometBFT 自身维护并保证节点间一致（区块级），与应用状态根是两个层次；值用产品密钥密封存储。不参与应用状态根。

## 3. 汇总

| 类别 | 前缀/命名空间 | 同步? | 进状态根? |
|---|---|---|---|
| 合约状态 | `_contract_<pkg>_*` | ✅ 全节点一致 | ✅ |
| 合约 init 旗标 | `_contract___inited_*` | ✅ | ✅ |
| 纪元/DKG/验证人 | `_contract___g_*` | ✅ | ✅ |
| hub 同步批次标记 | `_contract___g_tx_sync_transaction_*` | ✅（blockTime） | ✅ |
| relay 事件 nonce | `_contract___relay_*` | ✅ | ✅ |
| 调用者 nonce | `_contract___nonce:*` | ✅ | ✅ |
| Web3Auth 会话/OTP/限流 | `WEB3AUTH*` | ❌ 每节点独立 | ❌ |
| 网关 token/refresh/本地 id/过期索引 | `GATEWAY*` | ❌ | ❌ |
| 部分签名/tx 索引/错误池/发送队列 | raw `G*`（partial_sig_/tx_index_/tx_err_pool_/back_tx/dkg:*） | ❌（P2P/本机产物） | ❌ |
| 秘密份额/磁盘秘密 | `secret*` / `disk*` | ❌（份额逐节点不同） | ❌ |
| AppState / trie 内部 | `_appstate` / `_trie_v1_*` | 载体/内部 | ❌ |
| CometBFT 引擎数据 | 独立 DB（密封） | 区块层一致（引擎自管） | ❌（应用根不含） |

## 4. 边界情况与注意事项

1. **`_contract_auth_seed`、`encrypted_auth_*`、`encrypted_key_*` 进根的是密文**：确定性字节，三节点写入完全相同；明文只有门限协同才能重建。auth/wallet 的**运行时派生密钥**（JWTSecret 等）只驻内存，不落任何存储。
2. **时间语义**：共识键里出现的时间戳必须来自区块（blockTime/区块高度）；节点本地键才可用 `time.Now()`。HubSyncStep2/End、epoch_status 已按此约定改过。
3. **id 分配器有两套**：合约内 `*_next_id`（共识）与网关 `GATEWAY_next:*`（本地）。新增自增 id 时先想清楚归属。
4. **DKG 群密钥**：当前纪元值走 EpochEnd 系统交易 → 共识；份额（shares）、私钥部分只在内存/P2P，从不落共识存储。
5. **迁移（migrations）**：只重写 `_contract_` 下的存量编码；节点本地键不需要也不应该迁移。
6. **新增存储的自检**：写新键前问三个问题——共识执行路径写吗？用确定性输入吗？影响后续执行结果吗？三者皆是 ⇒ `_contract_` 前缀 + block txn；否则 ⇒ 独立命名空间，且**不得**以 `_contract_` 开头。
7. **共识键禁止在 block txn 之外直写 DB**：状态根只捕获区块事务的写集（`Txn.Writes()`），共识键绕过 block txn 直写会造成内存 trie 与 DB 漂移（周期性审计会报，但应杜绝）。例：`epoch_status` 的写入必须走 `TxnSetEpochStatus`；`SetEpochStatus`（直写版）已删除。**运行时保护**：`pkg/types` 的 `DB.SetKey/DeleteKey/DeleteByteKey/CacheByteKey` 会拒绝 `_contract_*`（`ConsensusStatePrefix`），共识键只能经 block txn 写入。
