# 实施计划：链上加密存储（对应 docs/encryption-design.md §9）

> 状态快照（2026-12-04 已核对代码）：encryption-design.md 中标 ✅ 的原语与合约部分均已实施，
> 本计划只覆盖**待接线（⬜）与未实施**的部分，按 Phase 1 → 2 → 3 顺序推进。

## 已完成（无需重做）

| 组件 | 位置 | 说明 |
|------|------|------|
| 门限重加密原语 | `pkg/proxy-reenc/mod.go` | EncryptSecret / Reencrypt / Verify / Recover / DecryptSecret 齐备 |
| auth 合约 seed 密封 | `tee-chain/runtime/module/auth/{types,auth}.go` | `AuthSeedStore` + `SetSeed`/`GetSeed`（仅系统调用） |
| 创世锚点冻结 | `tee-chain/epoch.go`、`tee-chain/util.go` | `DKG_GENESIS_PUB_KEY` / `DKG_GENESIS_PUB_COMMITS` 只写一次 |
| seed 密封/解密原语 | `pkg/services/crypto/authseed/auth_seed.go` | `SealAuthSeed` / `BuildReencryptAuthSeedReq` / `HandleReencryptAuthSeedReq` / `VerifyReencryptAuthSeedReply` / `DecryptAuthSeed` / `SubmitAuthSeedTx` |
| P2P 消息 proto | `pkg/model/tx.proto` | `SecretBox.ReencryptAuthSeedReqMsg` / `ReencryptAuthSeedRespMsg` 已定义并生成 |
| seed 派生标签 | `pkg/services/auth/seed_derive.go` | seedCheck / SeedSecret / KeyWrapSecret 三域标签 |

## Phase 1 — auth seed P2P 份额收集接线（P1，✅ 已完成 2026-12-05）

**目标**：DKG 就绪后，各节点经 P2P 广播重加密请求、汇聚 ≥ t 份回复、重建 seed、
校验 seedCheck；区分三种失败（临时态 / 份额不足 / 有害）；有害节点退出。

1. **`pkg/services/crypto/authseed/auth_seed_p2p.go`（新增 ✅）**
   - `revSecret` 增加 `auth_seed_req` / `auth_seed_resp` 分支（`secret_api.go`）：
     - req → `HandleReencryptAuthSeedReq` 处理并经 P2P 回 `auth_seed_resp`（`handleAuthSeedReqMsg`）；
     - resp → 投递到 `authSeedResps` 等待 channel（`handleAuthSeedRespMsg`，含超时、`cleanupAuthSeedRespChannel` 清理，防 goroutine 泄漏）。
   - `ReencryptAuthSeedViaP2P(sealed *auth.AuthSeedStore) (seed []byte, seedCorrupt bool, err error)`：
     `BuildReencryptAuthSeedReq` → 广播给全体验证者（`dkg.Nodes` 的 `P2pId`）→ 逐份 `VerifyReencryptAuthSeedReply`
     （用**创世 commits**）→ 收集 ≥ t 份 → `DecryptAuthSeed`（内含 seedCheck 校验）。
   - 失败语义（方案 D4/R4）：DKG 未就绪 / 超时 / 份额不足 = 临时态返回可重试错误（`ErrDKGNotReady` / `ErrSeedNotSealed`）；
     seedCheck 不匹配 = 有害态（`ErrSeedCorrupt` + `seedCorrupt=true`），调用方触发退出钩子。
2. **`pkg/services/auth/config.go` ✅**
   - `deriveAuthSecrets` 改调 `ReencryptAuthSeedViaP2P` 汇聚路径；
     有害态（seedCheck 失败）调用 `OnAuthSeedCorrupt` 退出钩子；临时态不缓存、下次重试。
3. **有害节点退出钩子 ✅**：`OnAuthSeedCorrupt func(err error)`（默认 nil）；`main.go` 在 `SetDKG` 后注入
   fail-fast 实现（记录致命日志 + `log.Fatalf` + `os.Exit(1)`），避免带病运行。
4. **单测 ✅**
   - `pkg/services/crypto/authseed/auth_seed_p2p_test.go`：proto 转换、channel 清理（幂等/排空/防泄漏）、
     nil-sealed 临时态、`ErrSeedCorrupt` 与临时态错误互不混同；
   - `pkg/services/auth/config_test.go`：`deriveAuthSecrets` 临时态不触发钩子、退出钩子可调用、三把派生密钥域分离；
   - 锚定不变式（seed 验证锚定创世 commits）由 `VerifyReencryptAuthSeedReply` → `GetGenesisDkgCommits` 钉死，
     密码学原语（篡改/份额不足/损坏）由 `pkg/proxy-reenc/mod_test.go` 覆盖。

> 实现备注：汇聚入口命名为 `ReencryptAuthSeedViaP2P`（而非计划草案的 `BroadcastReencryptAuthSeedReq`，
> 后者与 proto 消息名冲突）；验证者 P2P 公钥取自 `dkg.Nodes`（与 DKG 共识同源）。

## Phase 2 — provider key 门限加密存储（P2，独立一轮）

**目标**：`ModelInfoV2.APIKeys` 明文落链改为**直接门限加密**（epoch 锚点），验证节点 t-of-n 协同解密。

> **进度（2026-12-05）**：
> - ✅ 合约层：`EncryptedProviderKey{ModelID, ProviderID, KeyID, EncCmt, EncScrt}` + 独立 `providerKeys` store（`gateway.go`/`model.go`/`types.go`），codec/ABI 已重生成；`ModelInfoV2` 明文字段已移除。
> - ✅ 通用库 `pkg/services/crypto/secrets/`：Sealer 接口 + DEK 管理（随机+seal 落盘）+ AEAD + AAD + 密文 LRU（10000/6h/zeroize）+ Resolver；生产 Sealer 在 `pkg/types/crypto/ecrypto_sealer.go`。单测全过。
> - ✅ 业务封装 `pkg/services/crypto/providerkey/`：`EncryptProviderKey`（客户端门限加密）+ `Resolver`（验证者解密入口）+ `BuildAAD`。单测全过。
> - ✅ 门限解密 P2P 接线（`pkg/services/crypto/providerkey/provider_key.go`）：`ReencryptProviderKeyViaP2P`（广播→汇聚≥t份→Recover→DecryptSecret，用当前 epoch commits）+ `tee-chain/secret_dispatch.go` 注册制分发 + proto 消息（`ReencryptProviderKeyReqMsg`/`RespMsg`，SecretBox oneof 9/10）。单测过。
> - ✅ 接入 `providerkey.Resolver` 的 `ThresholdDecryptFunc`：`providerkey.Service`（读链密文 + 门限解密）+ `scheduler.SetEndpointKeyResolver` 钩子（`tryOneModel` 调 client 前解密填 `ep.KeyValue`，fail-closed）+ `gateway.InitScheduler` 注入（验证者加载 DEK + 注入；非验证者不注入）。`secrets.ThresholdDecryptFunc` 签名加 `keyID` 参数。单测/编译过。
> - ✅ 冷启动预热：`providerkey.ActiveKeyTracker`（最近活跃 1000 key_id，seal 落盘 `provider_key_active.sealed`，30s 节流同步刷盘）+ `Service.PreWarm`（8 worker 限速批量还原、单条失败跳过不中断、明文即用即毁）；`gateway.injectEndpointKeyResolver` 启动后台预热。单测过。
> - ✅ 非验证节点 relay 路由：`pkg/services/gateway/validatorproxy`（透明代理客户端，`VALIDATOR_PROXY_URLS` 环境覆盖 / 主链验证者列表回退）+ `adaptor.ForwardEndpointToValidator`（透传 method/header/body）+ `gateway.proxyRelayToValidator`（HandleRelay 入口判定：无解析钩子 + 有代理客户端 → 代理）+ `pkg/api/graphql/mod.go` 挂 `/internal/validator-proxy` 路由（TokenAuth 后）。单测过。
>   ⚠️ 部署注意：验证者地址解析当前用「验证者公钥 hex + :443」占位约定，上线前需用 `VALIDATOR_PROXY_URLS` 显式配置或接入服务发现；代理入口需只接受可信网络来源（节点间传输依赖底层加密/TLS）。
> - ✅ 存储迁移：**无需迁移**——项目未上线、链上无存量 `ModelInfoV2` 数据，直接删除 `APIKeys` 明文字段即可（`NativeVersion` 保持 1，不升版本、不写迁移函数）。设计文档 §5 顶部「当前未上线，无历史迁移/上游轮换包袱」与此一致。

1. gateway 合约：新增 `EncryptedProviderKey{ModelID, ProviderID, KeyID, EncCmt, EncScrt}` struct + 独立 `keyPfx` store（不动 `ModelInfoV2` 大结构）；
   **链上只存门限密文，无 DEK/Nonce/Ciphertext/ThresholdCipher 字段**；移除/弃用明文字段；
   按仓库约定走 schema 迁移（`NativeVersion` +1、幂等 `V<N>`、codec/ABI 重生成、同步 `apps/dapp/public/contract/`）。
2. 客户端/运营加密：明文 key → `EncryptSecret(dkgPk, 明文)` → `(EncCmt, EncScrt)` → 系统交易上链（无 DEK/AEAD 中间层）。
3. 验证者解密端：DKG 还原明文（瞬时）→ 用 `ProviderKeyDEK`（节点随机生成 + product-key seal 落盘，重启 unseal 还原，节点本地不上链）做 AEAD 再加密 → 密文入 LRU
   （10000 条 / 6h TTL / 淘汰即 zeroize / **LRU 只存密文不存明文**）；冷启动预热（最近活跃 1000 个 key_id 落盘 seal，重启批量还原、限速分批）。
4. 非验证节点：模型请求代理到验证者 relay 端点。
5. 验收：非验证节点无法解密；t-1 份份额失败、t 份成功；日志无明文；LRU 被整体 dump 拿不到明文。

## Phase 3 — auth 业务配置敏感字段加密（P3，✅ 已完成 2026-12-05）

SMTP 密码、OAuth client secret 等按 epoch 锚点模式加密（复用 Phase 2 的密文原语），
解密结果随 `LoadConfig` 缓存，配置版本号变更即失效重取。量小，不做 DEK LRU。

> **实施内容**（含 AuthConfig 重构，设计见 encryption-design.md §6.1）：
> - ✅ 合约层：`AuthConfig` 删除 4 个敏感字段（16→12 参数，未上线无存量、不迁移）；
>   新增 `EncryptedAuthSecrets{Version, EncCmt, EncScrt}` + 独立 `secrets` store + `SetSecrets`/`GetSecrets`（Version 合约自增）；codec/ABI 重生成并同步 dapp。
> - ✅ `pkg/services/crypto/authconfig/`：`Plaintext` blob（四敏感字段 JSON 合并）+ `SealSecrets`（服务层门限加密）+ `OpenSecrets`（P2P 门限解密，复用 provider key 通道）。
> - ✅ 写入链路：GraphQL `SetAuthConfig` resolver 先 `set_config`（非敏感）再 `set_secrets`（敏感合并 blob 门限加密）；写完失效本地配置缓存。
> - ✅ 读取链路：`LoadConfig` → `fillSecrets` 解密填充敏感字段；DKG 未就绪/份额不足 = 临时态不缓存；Version 变更失效重取。
> - ✅ 对外查询：敏感字段固定返回空（schema 保留兼容）；新增 SetSecrets 权限/Version/空拒绝/非系统读拒单测。
> - 验证：`go test`（auth 合约/auth/authconfig/tee-chain/graph）全过；`go vet` 无错误。

## Phase 4 — 周边加固（P4，见 encryption-design.md §7）

A5 版本门禁、B SealWithUniqueKey 绑定优先；C/D/E 按规划推进。

> **进度（2026-12-05）**：
> - ✅ A5 启动版本门禁：`pkg/services/gate/`（`EnforceStartupGate`：读自身 measurement + 主链 `GetCodeVersions` 允许列表校验，fail-closed；非 EGO SGX 环境跳过；`GATE_SKIP=1` 仅开发可跳）+ `main.go` 接入（ConnectMainChain 后、LoadChains 前，失败 os.Exit）。单测过。
> - ✅ B Seal 绑定：**评估后暂缓**——保留 product-key seal（保升级连续性，升级不需治理性重新解密），measurement 绑定由 A5 门禁在准入层把关；切换 SealWithUniqueKey 只需改 `EcryptoSealer` 实现（seal 策略密封时决定，见该文件注释）。决策记录在 encryption-design.md §7 表。
> - ⛔ C 最小 Key Enclave / D 门限签名 / E 轮换+envelope：**明确不做**（超出本轮加密存储改造范围，不启动）。

## 代码布局（2026-12-06 重构）

`tee-chain/` 只保留**区块链流程与共识核心**。非共识代码已迁到 `pkg/`：

| 原位置 | 新位置 | 内容 |
|---|---|---|
| `tee-chain/contract_auth.go` | `pkg/contract/` | auth 合约查询/提交桥接（AuthGetConfig/AuthSetConfig/AuthSetSecrets/AuthGetSeedForSystem 等） |
| `tee-chain/auth_seed*.go` | `pkg/services/crypto/authseed/` | seed 门限密封/解密原语、P2P 份额收集、GQL initAuthSeed 初始化 |
| `tee-chain/provider_key.go` | `pkg/services/crypto/providerkey/` | provider key P2P 门限解密 |
| `tee-chain/secret_{api,store,reply}.go` | `pkg/services/crypto/podsecret/` | 旧版 Pod 秘密上传/重加密（暂未使用，保留；改名与通用 `secrets` 区分） |

跨包访问方式：pkg 层服务用自由函数接收 `*teechain.TeeChain`；tee-chain 提供最小门面
（`DKGShare`/`DKGNodeCount`/`DKGInitialized`/`P2PSend`/`ValidatorP2PKeys`/`NextDKGSignerNonce`/
`SignAndSubmitSystemTx`，见 `tee-chain/facade.go`），P2P "secret" 主题分发改为注册制
（`tee-chain/secret_dispatch.go`，main.go 注册各服务的 `HandleSecretBox`），避免循环依赖。
P2P 收发行为不变。

### `pkg/services/` 领域分组

名字相近但职责不同的包已按领域收拢（避免 `secret`/`secrets` 之类同名混淆）：

```
pkg/services/
├── auth/                      # 认证服务（OTP/Email/OAuth）
├── wallet/  notify/  local_tunnel/  gate/
├── crypto/                    # 加密存储域
│   ├── secrets/               #   通用机制：DEK / AEAD / 密文 LRU / Resolver
│   ├── providerkey/           #   provider key 门限加密业务封装
│   ├── authseed/              #   auth seed 密封 / 初始化
│   ├── authconfig/            #   auth 敏感配置密文
│   └── podsecret/             #   旧版 Pod 秘密（保留，未启用）
└── gateway/                   # 网关域
    ├── relay/                 #   协议 adaptor / 上游调用（原 gateway_relay）
    ├── scheduler/             #   LLM 路由调度器
    └── validatorproxy/        #   非验证节点代理
```

## 验证方式

- 每阶段：`go vet ./...` + `go test ./...`（依赖 ego/eclient 的包在缺 OE 头文件环境编译失败属环境问题）。
- 共识路径零 `crypto/rand`；三节点同一密文 tx 状态根一致；AAD 搬用被拒（验收标准 §8）。
