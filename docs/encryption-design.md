# 链上加密存储设计（DKG 门限加密统一方案）

> 本文档是 tee-node **链上加密存储的单一事实源**：描述整个系统的加密思路、统一门限加密原语、锚点模型，以及各业务场景（auth 密钥体系、provider key、auth 业务配置）如何套用这套机制。

> **当前未上线**：链上没有真实存量密钥，无历史迁移/上游轮换包袱，直接以加密形态实现。

---

## 1. 威胁模型与红线

### 1.1 要解决的问题

| 问题 | 说明 |
|------|------|
| 明文密钥落链 | JWT/seed/provider key 等敏感材料若明文写入链上状态，任何能读状态的人都拿得到；且进入区块数据、state root、日志、indexer/cache |
| 共识非确定性（致命） | 共识执行路径内 `crypto/rand.Read` 生成密钥 → 各节点产出不同字节 → 状态根 / AppHash 分叉。启用状态根后必须消除 |
| 密封物信任边界过宽 | `SECRET_DB.Seal(product key)` 的密封物对**所有同产品同签名者 enclave** 可读——含旧漏洞版本。已回退，不作为密钥上链方案 |

### 1.2 红线（所有场景通用，违反即分叉或泄露）

| # | 红线 | 原因 |
|---|------|------|
| R1 | **密文必须在客户端/服务层生成后提交，合约只搬运确定性字节**；绝不能在合约 / `FinalizeTx` 内做随机加密 | AEAD 随机 nonce / 随机密钥 → 各节点 AppHash 分叉 |
| R2 | **共识签名 key（Ed25519）不得用作加密 key**；加密统一走 DKG 门限方案 | 同 key 兼作签名与 DH 是密码学反模式 |
| R3 | **AAD 必须绑定上下文**（`chain_id ‖ 业务标识 ‖ version ‖ key_id`） | 防止密文被搬用到别的模型/链上重放 |
| R4 | **解密校验失败与份额不足必须区分**：校验失败 = 有害节点（退出）；份额不足/超时 = 临时态（重试） | 防止网络抖动误杀健康节点 |

---

## 2. 统一门限加密服务

所有上链加密共用同一套原语（`pkg/proxy-reenc/mod.go`）与同一套份额收集机制（P2P 广播重加密请求/回复）：

```
EncryptSecret(suite, dkgPk, secret) -> (encCmt, encScrt)      // mod.go:342，加密方
DecryptSecret(suite, encScrt, dkgPk, xncCmt, rdrSk) -> secret // mod.go:379，解密方
Recover(suite, shares, t, n) -> xncCmt                        // 门限重加密份额聚合
t = n - (n-1)/3                                                // pkg/dkg/consensus.go:164
```

各场景的差异只在**两个参数**：用哪一代群公钥加密、用哪个世代的份额解密。这就是「双锚点模型」。

### 2.1 锚点模型（核心设计）

代码事实（已核对 `tee-chain/epoch.go`、`pkg/dkg/consensus.go`、`pkg/dkg/dkg_deal.go`）：

| 状态 key | 写入时机 | 值是否变化 |
|----------|----------|-----------|
| `DKG_GENESIS_PUB_KEY`（创世锚点） | 首次 `SetEpoch` 写一次（`epoch.go:195` 的 `if len==0` 守卫） | **永不变** |
| `DKG_PUB_KEY`（当前 epoch 公钥） | 每次 `SetEpoch` 重写（`epoch.go:188`），值取自 `SystemPubKey()`，在 `ToNewEpoch()` **之前**捕获并随交易上链 | 群公钥锚定验证者长期公钥（`validatorPubForSuite`），**验证者集合固定时值恒定**——代码每次执行写入，但写入的是相同的值 |
| `DkgKeyShares`（份额） | `ToNewEpoch()` 以 `epochToNonce(epoch)` 为新 nonce 重跑 DKG 后覆盖 | **每个 epoch 轮换**（proactive secret sharing），唯一真正变化的东西 |

由此得出双锚点：

| 锚点 | 公钥 | 份额 | 适用数据 | 理由 |
|------|------|------|----------|------|
| **根密钥锚点** | `DKG_GENESIS_PUB_KEY`（创世，冻结） | 密封 = 创世群公钥；回复校验 = 当前 epoch commits（`GetDkgCommits()`，2026-12-15 修正） | **auth seed**（一切派生密钥的根） | seed 生命周期 == 全链生命周期：地址派生根不能变。**严禁用当前纪元群公钥加密 seed**；回复校验锚点必须与应答方签名份额同代（见下方注） |
| **业务密钥锚点** | `DKG_PUB_KEY`（当前 epoch） | 当前 epoch 份额 | **provider key、auth 业务配置**等可轮换业务数据 | 业务数据应跟随份额轮换获得前向安全；当前部署下公钥值恒定，旧密文仍可解，解密必须用**最新份额**（份额落后的节点凑份额会失败，属可用性细节） |

> 锚定不变式（实现必须钉死，单测覆盖）：
> - 加密用的 `dkgPk` == 解密用的 `dkgPk` == 对应锚点公钥；
> - 重加密份额承诺与加密时 `dkgPk` 同源（同一批 DKG commits）；
> - 纪元轮换会写新的份额，但 seed 密文不随之更新、不解密重加密。
>
> **2026-12-15 修正（auth seed 回复校验锚点）**：上条「同源」对 auth seed 应在「群秘密」层面成立，而非「世代」层面。epoch 轮换是 proactive secret sharing——个体份额刷新、群秘密/群公钥不变（当前轮换体系的基础），应答方用**当前份额**签名，因此 `VerifyReencryptAuthSeedReply` 必须用**当前 epoch commits** 校验（与 provider key 的 `verifyProviderKeyReply` 对齐）；用创世 commits（`GetGenesisDkgCommits()`）会在首次轮换后必然 "failed verification"（v2 线上事故：200+ 次 reply verify failed，seed 永远解不开）。创世 commits 仍是**密封侧**锚点（`SealAuthSeed` / 注入就绪门控 `authSeedGenesisReady`）。回归测试：`TestVerifyReencryptAuthSeedReply_AfterShareRotation`（钉住「轮换后仍可校验 + 当前份额能解创世密封的 seed + 旧锚点必拒新世代回复」）。边界：若将来验证者集合变化（群秘密轮换），seed 将解不开且 seedCheck 必不匹配 → 有害态（ErrSeedCorrupt），届时需另立设计（本方案假设集合固定，同 §5.1）。

### 2.2 通用流程

```
加密（客户端/运营服务/系统交易发起方）:
  场景一（auth seed）：链下生成 seed → 门限加密 seed（EncryptSecret）→ 上链（系统分支）
  场景二（provider key）：明文 key → 直接门限加密（EncryptSecret(dkgPk, key)）→ 上链
    （无 DEK/AEAD 中间层——链上只存一份门限密文，见 §5.2）
  合约只搬运确定性字节，绝不在共识路径内做随机加密（R1）

解密（TEE 节点 enclave 内）:
  DKG 就绪事件触发（一次性场景）或按需触发（高频场景）
  → 广播重加密请求 → 收集 ≥ t 份回复 → Recover → DecryptSecret → 明文（瞬时）
  → 校验承诺（seedCheck）
  → 场景一：派生三把密钥常驻内存；场景二：明文经 DEK/AEAD 再加密后入 LRU（§5.3/§5.4），明文即用即毁
```

---

## 3. 数据分类表

| 数据 | 上链形态 | 锚点 | 解密方 | 缓存策略 |
|------|----------|------|--------|----------|
| auth seed（32B 根） | 门限密文 + `seedCheck` 承诺 | **创世锚点** | 验证节点（t-of-n 协同，一次性） | DKG 就绪后一次性解密，派生密钥常驻内存 |
| `SeedSecret` / `KeyWrapSecret` | **不上链**，由 seed 派生 | — | — | 内存（enclave） |
| provider key（模型上游 API key） | 直接门限密文 `EncryptedProviderKey{EncCmt, EncScrt}`（§5.2，无 DEK/AEAD 中间层） | **epoch 锚点** | 验证节点（按需，t-of-n） | DEK/AEAD 密文 LRU（§5.4，明文即用即毁） |
| auth 业务配置敏感字段（SMTP 密码、OAuth client secret 等） | 密文（同 provider key 模式） | **epoch 锚点** | 验证节点 | 随 `LoadConfig` 缓存，配置变更即失效 |
| 用户侧 `tee_` API key | **仅 hash**（`APIKeyInfoV2.KeyHash`，blake2b），不加密 | — | — | — |
| 用户派生钱包私钥 | 服务层 AES-256-GCM 加密（`KeyWrapSecret` 包裹） | 派生自 seed（间接创世锚点） | 持有 `KeyWrapSecret` 的验证节点 | 按需解密 |
| 用户邮箱→账户映射 | 服务层加密（`KeyWrapSecret`） | 同上 | 同上 | 按需解密 |

---

## 4. 场景一：auth 密钥体系（创世锚点）

### 4.1 seed 门限密封

原 `SetConfig` 在共识路径内 `crypto/rand.Read` 生成 `JWTSecret`/`SeedSecret` 明文写链——同时踩中 R1（非确定性分叉）与明文落链。改为：

```
创世 + 首个 DKG 就绪
   ├─(运维手动) 任意节点调 GQL mutation `initAuthSeed`（无参数，仅 root/管理员可触发）
   ├─(enclave 内) 随机生成 32B seed；seedCheck = blake2b-256("tee-auth-seed-check-v1" ‖ seed)
   ├─(enclave 内) EncryptSecret(创世群公钥, seed) → (encCmt, encScrt)
   ├─ 系统交易(caller=dkgPub, sudo=dkgPub) → auth.set_seed(encCmt, encScrt, seedCheck)
   │     └─ 合约系统分支 + 一次写入：已有 seed 拒绝覆盖（「无法被再次初始化」）；不生成任何随机
   ├─(明文 seed) 只在发起节点内存中存在，提交后 zeroize；永不落日志/上链/返回
   └─(每节点) DKG 就绪后按需解密（LoadConfig 触发）：
         收集 ≥ t 份重加密份额 → Recover → DecryptSecret → seed
         seedCheck 校验：通过 → 派生并缓存密钥；失败 → 有害节点退出（R4）
```

已实施部分（✅）：auth 合约 `SetSeed`/`AuthSeedStore`（system-only + 一次写入）、`pkg/services/auth/seed_derive.go`、`LoadConfig` 懒加载门控、`pkg/services/crypto/authseed` 门限解密原语、`epoch.go`/`util.go` 创世锚点冻结（`DKG_GENESIS_PUB_KEY`/`DKG_GENESIS_PUB_COMMITS`）、P2P 份额收集（`ReencryptAuthSeedViaP2P`）、有害节点退出（`OnAuthSeedCorrupt`）。
初始化触发（✅ 重构）：GQL mutation `initAuthSeed`（`tee-chain.InitAuthSeed`：enclave 内随机生成 + 密封 + 系统交易；重复调用返回「无法被再次初始化」）。原 `AUTH_INJECTOR`/`AUTH_SEED_HEX` 环境变量轮询注入机制已废弃删除。
待接线（⬜）：创世后，管理员（创世区块中有）可以调用一个函数随机seed，然后调用合约 seed 一次性注入驱动（`SealAuthSeed` + `SubmitAuthSeedTx` 的发起节点编排）。

时序门控：DKG 未就绪时 `LoadConfig` 只返回非密钥字段且**不缓存**（fail-closed，绝不空密钥派生）；不阻塞节点启动或共识主链路。

### 4.2 派生标签规范（改动 = 密钥变更 = 存量密文失效，必须同步本表）

| 密钥 | 派生 | 用途 |
|------|------|------|
| seedCheck | hex `blake2b-256("tee-auth-seed-check-v1" ‖ seed)` | 链上承诺，解密后校验 |
| SeedSecret | hex `blake2b-256("tee-auth-seed-v1" ‖ seed)` | email → 地址/私钥派生根 |
| KeyWrapSecret | hex `blake2b-256("tee-auth-kw-v1" ‖ seed)` | 钱包私钥/邮箱数据 AES-256-GCM key-wrap |
| ProviderKeyDEK | 节点启动随机生成 32B，`ecrypto.SealWithProductKey` 密封落盘（`./token_chain_data/config/provider_key_dek.sealed`），重启 unseal 还原 | 验证节点 provider key 明文再加密的 DEK（§5.4，**节点本地、绝不上链**；非 seed 派生，列于此仅为密钥清单完整） |

```go
// pkg/services/auth/config.go
type AuthConfig struct {
    KeyWrapSecret string // 钱包私钥/邮箱数据 key-wrap
    SeedSecret    string // 地址/私钥派生根
    ...
}
// pkg/services/wallet/derive.go
func (s *WalletService) serverKey(email string) []byte {
    h := sha256.Sum256([]byte(s.cfg().KeyWrapSecret + ":keywrap:" + email))
    return h[:]
}
```

职责拆分原则：
- **不用 `SeedSecret` 直接做 key-wrap**——地址派生根泄露 = 所有用户私钥可推，两个职责绑死。
- **不用每节点本地随机密钥**——密文要上链共享，跨节点无法解密。
- **不用 product-key seal**——信任边界过宽（§1.1），已回退。
- 登录/恢复用不透明 token（`auth_tee_*`/`refresh_tee_*`），**不启用 JWT**；`JWTSecret`/`JWTService` 已删除，将来启用 JWT 时新增独立域标签。

fail-closed：seed 未就绪时钱包加密/解密入口必须明确报错，不得用空密钥继续（空 `KeyWrapSecret` 会让 key-wrap 可被任何人复算）。

---

## 5. 场景二：provider key 门限加密存储（epoch 锚点）

### 5.1 问题与选型

`ModelInfoV2.APIKeys []string` 明文进共识状态——真正的泄露点（`HandleListModels` 未向用户回吐 key，但明文已在链状态/日志/cache）。改为门限加密：**只有验证节点（t-of-n）能协同解密，非验证 TEE 节点拿不到明文。**

选型：**直接门限加密到 DKG 群公钥（epoch 锚点）**——明文 key 本体直接喂给 `EncryptSecret`，链上每条密文只存一份门限密文（`EncCmt`+`EncScrt`），**与验证者数量 n 无关（O(1)）**。否决「每验证者一份 wrap」的多接收者方案——O(n) 上链，100 万 key × n 个验证者状态线性膨胀，加验证者要重写全部密文。

公钥/份额语义见 §2.1：当前部署验证者集合固定 → `DKG_PUB_KEY` 值恒定 → 旧密文永远可解、无需 re-encrypt、密文**不绑 epoch**；解密必须用**当前 epoch 份额**。「epoch 锚点」指解密时锚定当前份额，**不是密文绑 epoch**——公钥不随 epoch 变化。若将来验证者集合真变化（公钥轮换），需另立 re-encrypt 设计——本方案假设集合固定。

### 5.2 链上密文结构（只存门限密文，无中间层）

链上**只存一份门限密文**，不存 DEK、不存 AEAD nonce/ciphertext、不存任何额外字段（链上数据最小化）：

```
EncryptedProviderKey {
    ModelID, ProviderID, KeyID,   // 索引与上下文
    EncCmt     []byte,            // EncryptSecret 的 Schnorr 承诺 (rG)
    EncScrt    [][]byte,          // EncryptSecret 的加密密钥切片 (rsG + K)，每段一个点
}
```

- `EncCmt`/`EncScrt` 是 ElGamal 门限加密（`pkg/proxy-reenc/mod.go`）的固有结构，**两个字段缺一不可**：`EncCmt` 用于重加密时的 NIZK 验证，`EncScrt` 是被加密的密文本体。`EncScrt` 是数组（`[][]byte`）因为 32B 明文要切成多段、每段嵌入一个椭圆曲线点（`Embed` 有长度限制），**不是多个独立密文**。
- 加密：`EncryptSecret(suite, dkgPk, providerKey明文) → (EncCmt, EncScrt)`。**无 DEK、无 AEAD 中间层**——明文 key 直接作为 secret 门限加密。
- `KeyID` 由客户端从明文派生：`blake2b-256(明文)` 前 8 字节小端 → u64（确定性：同一 key 重复注册 = 同 KeyID 覆盖写 = 幂等轮换；验证节点不从明文重算，哈希算法无需与链上逻辑对齐）。
- 新增独立 store（新 struct + 新 `keyPfx`），不动 `ModelInfoV2` 大结构；`ModelInfoV2` 的 `APIKeys` 明文字段已移除（未上线、无存量数据，无需迁移，`NativeVersion` 不升）。旧 `add/update/delete_model_api_key_ref` 方法删除，由 `put_provider_key` / `delete_provider_key` / `delete_provider_keys_of_model` 取代。
- **前端只能拿到 keyID，不能拿到明文/密文**：`ModelInfoV2` 无 `APIKeys` 字段、链上只有门限密文（KeyID 为单向哈希）。dapp 通过 owner 级只读查询 `provider_model_key_refs`（`@AuthCheck`，只返回调用者自己 provider 名下模型的 keyID）在 dashboard 展示「已配置了哪些 key」并按 keyID 删除；明文/密文均不可回读。注册与编辑模型时由用户自行输入明文 key（编辑不填 = 不动存量 key）。
- 存储结构改动遵循仓库「合约存储迁移」约定（版本号 +1 + 幂等迁移 + codec/ABI 重生成；本场景因未上线免迁移）。

### 5.3 加密 / 解密流程（两层）

```
加密（客户端，dapp / 运营服务）:
  1. GQL `query { dkg_pubkey }` 拉取 DKG 群公钥（32B edwards25519 压缩点 hex；
     tee-node resolver 读 DKG_PUB_KEY，验证者集合固定时恒定）
  2. KeyID = blake2b-256(明文) 前 8 字节小端 → u64（明文派生、确定性）
  3. EncryptSecret(dkgPk, 明文) → (EncCmt, EncScrt)   ← 无 DEK/AEAD 中间层
  4. put_provider_key{ModelID, ProviderID, KeyID, EncCmt, EncScrt} 普通用户交易上链
     （仅模型 Owner 可写；合约只搬运确定性字节，R1）
  dapp 实现：src/shared/lib/providerKey.ts（门限加密）+ src/shared/api/providerKey.ts（编排）；
  模型注册/编辑（useModelForm）与 dashboard 加 key（useModelsSection）均走此流程。

解密（验证者 enclave 内，收到模型请求时）:
  1. 查 DEK LRU 缓存（§5.4）
     ├─ 命中：AEAD(DEK, nonce, AAD, 密文) → 明文（瞬时）→ 调上游 → zeroize
     └─ 未命中：↓
  2. 用本节点当前 epoch 份额对 EncCmt 部分解密 → π_self（~1-5ms）
  3. P2P 向同伴验证者请求 partial（每条 <1KB；传 π，不传 DEK/份额）
  4. 凑够 t 个 → Lagrange 插值聚合 → xncCmt → DecryptSecret → 明文（瞬时）
  5. 明文 → 用 ProviderKeyDEK 做 AEAD 再加密（AAD 绑上下文）→ 密文入 LRU；明文即用即毁
  6. LRU 只存密文，绝不缓存明文（§5.4）
```

**两层职责划分**：
- **第一层（链上）**：直接门限加密，t-of-n 协同解密——决定「谁能拿到明文」。
- **第二层（缓存）**：DEK/AEAD 再加密——决定「内存泄露时攻击者能拿到什么」。LRU 被整体 dump 只能拿到密文，没有 ProviderKeyDEK 解不开，把「全量明文沦陷」压成「全量密文」。

### 5.4 DEK/AEAD 密文 LRU 缓存（性能 + 冷启动 + 内存可控）

**缓存内容：只存 DEK 加密后的密文，绝不缓存 provider key 明文。**

| 项 | 设计 |
|---|---|
| 结构 | LRU map：`key_id → {Ciphertext, Nonce, 元数据, 最后访问时间}` |
| 加密 | `AEAD(ProviderKeyDEK, nonce, AAD = chain_id ‖ model_id ‖ provider_id ‖ key_id, 明文)` |
| DEK 来源 | `ProviderKeyDEK`：节点启动随机生成 32B，product-key seal 落盘，重启 unseal 还原（**节点本地、绝不上链**） |
| 容量 | **上限 10000 条**；超出淘汰最久未访问条目 |
| TTL | **6 小时**（命中刷新）；过期即销毁 |
| 淘汰/过期 | **必须 zeroize 被销毁的 DEK 与明文**（不能只从 map 删除） |
| 单条大小 | 密文 ≈ 明文长度 + nonce 12B + 元数据 → 10000 条 ≈ MB 级 |
| 缓存内容 | 只缓存密文（密钥中间态），**绝不缓存 provider key 明文** |

**冷启动预热：**

- 运行期滚动维护「最近活跃的 **1000** 个 key_id 列表」，**seal 后落盘**。
- 重启时读取列表 → 批量凑份额还原这批明文 → DEK/AEAD 再加密 → 预填入 LRU；预热**限速/分批**（如 8 worker），避免打爆 P2P 连接（1000 条 ≈ 秒级）。
- 预热依赖同伴验证者在线；n=3、t=2 时只需任意一个同伴即可凑齐。

### 5.5 非验证节点路由

provider key 只有验证者能解 → 非验证 TEE 节点处理模型请求时，把这类请求**代理到验证者 relay 端点**；验证者 enclave 内解密后调上游。

### 5.6 安全边界（诚实声明）

- **DEK 层是纵深防御，不是银弹**：DEK/AEAD 把「内存整体泄露」的后果从「全量明文」压到「全量密文」，但**不能替代 TEE 硬件信任**。若侧信道强到能恢复出 ProviderKeyDEK 本身，明文缓存也一样被恢复——DEK 层救不了。
- **侧信道是预期内可接受风险**：SGX 侧信道（L1TF/MDS/推测执行等）是**概率性、局部性**泄露，只能恢复当前在内存/LRU 里的**少量 key**，达不到「一次性拖库全量密钥」。少量 key 泄露 ≠ 项目被攻陷——这是本设计的预期安全模型，不为侧信道做额外防护。
- **内存加密挡住「直接读」**：DRAM 被内存加密控制器（MEE/TME-MK）实时加密，冷启动/外部 dump 拿不到明文。侧信道绕过的是微架构而非内存加密，属不同威胁面。
- **DEK 泄露 = 对应 key 泄露**：缓存 DEK 是用「内存常驻风险」换性能。防线：单条 DEK 只泄一条 key（AAD 绑定）、TTL 缩小窗口、DEK 只存 enclave 加密内存、明文即用即毁。
- **前向安全**：epoch 锚点 + 份额轮换使旧份额失效；但**被移除验证者**在份额轮换完成前仍可能解旧密文（门限轮换固有窗口）。如需收紧：移除验证者时强制触发一次 proactive refresh。
- **信任假设**：t 个验证者，容忍 ≤ t-1 个被攻破不泄露。
- **规模**：100 万 key 下门限方案链上 O(1)；DEK 缓存后稳态每次请求 µs 级，冷启动预热秒级。

---

## 6. 场景三：auth 业务配置敏感字段

SMTP 密码、OAuth client secret、relay API key 等 `AuthConfig` 业务配置中的敏感字段，按 **epoch 锚点** 模式加密（同 provider key：客户端加密 → 密文上链 → 验证节点用当前份额解密）：

- 这类数据**可轮换**（改配置即重写密文），不要求创世锚定的永久稳定。
- 解密结果随 `LoadConfig` 缓存；配置变更（新版本号）即失效重取。
- 量小（每节点一份配置），不需要 DEK LRU，直接解密后缓存即可。

### 6.1 实施形态（✅ 2026-12-05）

四个敏感字段（SMTPPassword + Google/GitHub/Twitter ClientSecret）**合并为一份 JSON blob** 整体门限加密（改一个 secret 整包重写，可轮换数据无代价）：

```
链上（两个独立存储，AuthConfig 只剩非敏感字段）：
  auth.config   AuthConfig{SMTPHost/Port/User/From/FromName, MockEmail, OTP*, *ClientID, *RedirectURL}
  auth.secrets  EncryptedAuthSecrets{Version uint32, EncCmt, EncScrt}   ← 密文 blob，Version 合约自增

加密（GraphQL SetAuthConfig resolver，服务层）：
  明文四字段 → JSON blob → EncryptSecret(当前 epoch 群公钥) → set_secrets(encCmt, encScrt)
  非敏感字段走 set_config（12 参数，已重构去掉位置参数陷阱中的 secret 位）

解密（验证节点 LoadConfig）：
  读密文 → P2P 汇聚 ≥ t 份份额（复用 provider key 通道）→ Recover → DecryptSecret → JSON 解析
  → 明文填充 AuthConfig 随缓存；链上 Version 变更 → 缓存失效重取
  DKG 未就绪/份额不足 = 临时态：返回非敏感字段、不缓存、下次重试

对外查询（AuthConfig query）：敏感字段固定返回空（不再回吐明文/脱敏值）；schema 字段保留兼容。
```

⚠️ 合约结构重构未上线无存量：`AuthConfig` 直接删敏感字段（不迁移、`NativeVersion` 不升）；`SetConfig` 从 16 参数降为 12（去掉 4 个 secret 位）；新增 `set_secrets`（2 参数）。codec/ABI 已重生成并同步 `apps/dapp/public/contract/`。

---

## 7. 周边安全加固（已定方案，摘要）

以下措施与加密存储配套，构成完整安全边界（详细讨论记录见 git 历史中 `docs/auth/tee-key-security-hardening-plan.md`）：

| 工作流 | 内容 | 状态 |
|--------|------|------|
| A. Attestation fail-closed | `report.Debug` 直接拒绝；`ErrTCBLevelInvalid` 拒绝；SignerID/UniqueID/ProductID 白名单校验；启动自检拒绝 debug/simulation | 部分实施 |
| A5. 启动版本门禁 | `main.go` 启动时读主链 `GetCodeVersions` 校验自身 measurement 是否在允许列表，不合理直接退出 | ✅ 已实施（`pkg/services/gate/`） |
| B. Seal 绑定 | `SealWithUniqueKey`（measurement 绑定）替代 product-key seal；升级需治理性重新解密 | 评估后暂缓：当前保留 product-key seal（保升级连续性），measurement 绑定由 A5 门禁在准入层把关；切换只需改 `EcryptoSealer` 实现（见该文件注释） |
| C. 最小 Key Enclave | 缩小 key enclave TCB：不把 HTTP/TLS/GraphQL/OAuth/SMTP 与密钥放同一 enclave | 明确不做 |
| D. Threshold signing | 高价值用户私钥用门限签名，不依赖单节点重建完整 key | 明确不做 |
| E. 轮换 + envelope | 密钥/配置轮换 + 旧 key 销毁；明确「已上链旧密文无法追溯保护」边界 | 明确不做 |

> 主链信任锚说明：版本门禁经公共 RPC 读取主链，官方 RPC ≠ Polkadot 验证者共识（网关信任）；多 RPC 一致性只防单点伪造，不共享 Polkadot 共识安全性。后续以 HTTPS 写死公链地址 + 公链 meta 校对收敛（详见 git 历史讨论记录）。

---

## 8. 验收标准

**通用**
1. 共识执行路径与合约内无任何 `crypto/rand`；同一加密文 tx 在三节点产出相同状态根。
2. 链上无明文密钥，只有密文 + 承诺（seedCheck / AAD）。
3. AAD 替换/搬用（跨模型、跨链）解密被拒。

**auth seed（创世锚点）**
4. DKG 就绪后各节点派生一致的三把密钥（标签见 §4.2）；未就绪时 fail-closed 且不影响共识。
5. 篡改密文 / 份额不足 / 份额损坏三种失败可区分；损坏份额节点被判定有害退出，网络抖动不误杀。
6. 单测钉死「seed 加密锚定创世公钥，严禁当前纪元公钥」；回复校验用当前 epoch commits，epoch 轮换后 seed 仍可解密（`TestVerifyReencryptAuthSeedReply_AfterShareRotation`）。

**provider key（epoch 锚点）**
7. 非验证节点无法解密；t-1 份份额解密失败；t 份成功。
8. 链上只存 `EncCmt`+`EncScrt` 门限密文，无 DEK/Nonce/Ciphertext/ThresholdCipher 字段；无明文。
9. DEK/AEAD 密文 LRU：LRU 只存密文不存明文；容量/TTL 淘汰时 zeroize；重启预热 1000 条成功且限速；日志无明文；LRU 被整体 dump 拿不到明文（无 ProviderKeyDEK 解不开）。
10. 非验证节点模型请求正确代理到验证者 relay 端点。

---

## 9. 实施顺序

| 阶段 | 内容 |
|------|------|
| P1 | auth seed P2P 份额收集接线 + 创世后一次性注入驱动 + 有害节点退出（`auth-seed-management-plan` Phase 3/4 内容） |
| P2 | provider key：gateway 独立 store（直接门限加密，无 DEK/AEAD 中间层）+ 客户端加密 + 验证者解密端（DEK/AEAD 密文 LRU + 预热）+ 非验证节点代理路由 |
| P3 | auth 业务配置字段加密（epoch 锚点模式复用） |
| P4 | 周边加固按 §7 表推进（A5 版本门禁、B seal 绑定优先） |
