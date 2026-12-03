# Auth 密钥改造方案（DKG-Sealed Seed + 密钥职责拆分）

> 状态：门限密封部分**核心已实施**（合约/派生/服务层就绪，P2P 份额收集待接线）；密钥职责拆分部分**规划中**。
> 关联模块：`tee-chain/runtime/module/auth`、`pkg/services/auth`、`pkg/services/wallet`、`graph/`
> 相关文档：[`unified-auth-design.md`](unified-auth-design.md)

本文合并原两份计划（`auth-dkg-sealed-seed-plan` 与 `auth-secret-refactor-plan`），二者是同一件事的两半：**密钥从哪来**（门限密封 seed）与**密钥怎么用**（按职责拆分派生域）。

---

## Part I — 密钥来源：DKG 门限密封 seed

### 1. 背景与问题

`auth` 合约的 `SetConfig`（`tee-chain/runtime/module/auth/auth.go`）曾在**首次**设置配置时，于**共识执行路径内**用 `crypto/rand.Read` 生成 `JWTSecret` / `SeedSecret`，明文写入链上 `auth_config`。

这带来两个问题：

1. **共识非确定性（致命）**：三个节点各自 `rand.Read`，生成的密钥各不相同 → `auth_config` 的 SCALE 字节不同 → 状态根 / AppHash 分叉。启用状态根后这是必须消除的隐患。
2. **明文密钥落链**：JWT/seed 明文进入区块数据，任何能读状态的人都拿得到。

此前尝试过的「product-key 密封 seed」方案已回退（密封物对所有同产品 enclave 可读，信任边界过宽）。本方案改用 **DKG 门限加密**，把信任边界收紧到「≥2/3+1 节点协同」。

### 2. 目标

- 消除 `SetConfig` 的共识非确定性：共识状态里只存**确定性密文**。
- seed 明文永不落链；只有凑齐 DKG 门限份额的节点集合才能重建。
- 与项目信任模型对齐：不信任单节点，信任 TEE + BFT(>2/3 诚实) + DKG 门限。

### 3. 非目标

- 不做密钥主动轮换（seed 一次设定，长期有效）。
- 不做跨纪元 seed 重加密（见 §5 锚定约束）。
- 不改 auth/wallet 密钥的**使用方式**（JWT 签发、seed 派生、keywrap），只改**密钥来源**。

### 4. 核心决策（已确认）

| # | 决策 | 说明 |
|---|------|------|
| D1 | **加密公钥锚定创世世代** | seed 用**创世后首个 DKG 群公钥**（`G_dkg_pub_key`，创世代写入）加密，永久存链上；纪元轮换换新群公钥，但**不对 seed 重加密**。轮换不改变 seed。 |
| D2 | **set_config / set_seed 复用 ContractMutation** | 首次写 seed 以 `caller = dkgPub`（系统账户）提交，`sudo = dkgPub`（`contract.go:127`）→ `CallbySystem()` 为真 → 走系统分支写密文。密文是调用者传入的确定性字节，合约只搬运。 |
| D3 | **DKG 就绪事件触发一次性解密 + 缓存** | 节点 DKG 就绪后参与门限重加密、重建 seed、派生密钥并缓存内存；不在每次读配置时解密。 |
| D4 | **解密校验失败 = 有害节点，退出** | 重建出的 seed 校验不过 → 判定有害，节点退出。份额不足/超时是临时态，只重试，不退出。 |

### 5. 密码学与锚定约束

复用 `pkg/proxy-reenc/mod.go`：

- `EncryptSecret(suite, dkgPk, seed) -> (encCmt, encScrt)`（`mod.go:342`）
- `DecryptSecret(suite, encScrt, dkgPk, xncCmt, rdrSk) -> seed`（`mod.go:379`）
- `Recover(suite, shares, t, n) -> xncCmt`（`mod.go`，`t = len(n) - (len(n)-1)/3`，见 `pkg/dkg/consensus.go:164`）

**锚定不变式（实现必须钉死）**：

- 加密 seed 的 `dkgPk` == 解密时 `DecryptSecret` 的 `dkgPk` == **创世代群公钥**（`G_dkg_pub_key` 在创世代写入后，seed 加密固定用它）。
- 门限重加密的份额承诺与加密时 `dkgPk` **同源**（同一批 DKG commits）。
- 纪元轮换会写新的 `G_dkg_pub_key`（`epoch.go:193`）；seed 密文不随之更新。**实现时严禁用「当前纪元群公钥」加密 seed**，必须锚定创世代那把（实现见 `tee-chain/epoch.go` 的 `DKG_GENESIS_PUB_KEY`/`DKG_GENESIS_PUB_COMMITS` 冻结与 `tee-chain/util.go` 的 `GetGenesisDkgCommits()`）。

> 推论：seed 生命周期 == 全链生命周期。将来若要主动轮换 seed，另立设计（跨纪元 re-share），不在本方案范围。

### 6. 端到端流程

```
创世 + 首个 DKG 就绪
   │
   ├─(链下) 生成 32B seed；seedCheck = blake2b-256("tee-auth-seed-check-v1" || seed)
   ├─(链下) EncryptSecret(创世群公钥, seed) -> (encCmt, encScrt)
   ├─ ContractMutation(caller=dkgPub, sudo=dkgPub) -> auth.set_seed(encCmt, encScrt, seedCheck)
   │     └─ 合约系统分支：把密文 + seedCheck 写入 seed store；不生成任何随机
   │        （set_config 只写业务配置字段，不再涉及密钥）
   │
   └─(每节点) DKG 就绪事件触发一次性解密：
         BroadcastReencryptReq -> 收集 >= t 份 ReencryptReply
         Recover(shares, t, n) -> xncCmt
         DecryptSecret(...) -> seed
         blake2b("tee-auth-seed-check-v1" || seed) == seedCheck ?
            ├─ 是 -> 派生并缓存（域分离标签见 Part III）：
            │        SeedSecret    = hex(blake2b("tee-auth-seed-v1" || seed))
            │        KeyWrapSecret = hex(blake2b("tee-auth-kw-v1"   || seed))
            └─ 否 -> D4：判定有害，节点退出
```

份额不足 / 收集超时：重试（临时态），不退出。仅「份额齐全 + 重建出 seed + 校验失败」才判有害。

### 7. 时序与门控

- **auth/wallet 服务懒加载 + 就绪门控**：DKG 未就绪时 `LoadConfig` 返回「服务未就绪」（只带非密钥字段、不缓存），绝不阻塞节点启动或共识主链路。解密在 DKG 就绪事件后异步触发一次。
- **首次 set_config 门控**：DKG 未就绪（`G_dkg_pub_key` 不存在）时，合约侧拒绝非系统的 `set_config`；系统调用由 DKG 就绪后注入。
- **DKG 就绪信号**：以 `app.dkg != nil && app.dkg.Signer != nil && GetDkgPubkey() 可取`（对齐 `consensus.go:527`、`util.go:52`）为就绪判据；就绪后触发一次解密任务。

### 8. 代码改动清单

| 文件 | 改动 | 状态 |
|------|------|------|
| `tee-chain/runtime/module/auth/auth.go` | `SetConfig` 去掉 `rand.Read`，只写业务字段；新增 `SetSeed(encCmt, encScrt, seedCheck)`（系统调用、一次性）与 `AuthSecret.GetSeed()`（节点内部读密文）。 | ✅ 已实施 |
| `tee-chain/runtime/module/auth/types.go` | `AuthConfig` 移除 `JWTSecret/SeedSecret`；新增 `AuthSeedStore{RawEncCmt, RawEncScrt, SeedCheck}`（无 json tag，scale-codec-gen 用 PascalCase 字段名做前缀）。 | ✅ 已实施 |
| `auth_gen.go` / `runtime/abis/auth.json` | `set_seed` selector `0x134a5592` 由 contractgen 生成校验；ABI 已同步 dapp `public/contract/auth.json`。 | ✅ 已实施 |
| `pkg/services/auth/seed_derive.go` | `SeedCheck(seed)` + `DeriveJWTSecret/DeriveSeedSecret/DeriveKeyWrapSecret`（blake2b 域分离）。 | ✅ 已实施 |
| `pkg/services/auth/config.go` | `LoadConfig`：DKG 未就绪/份额不足 → 只返回非密钥字段、不缓存；就绪且份额齐 → 解密派生 → 缓存。 | ✅ 已实施（仅收集本节点份额） |
| `tee-chain/auth_seed.go` | `SealAuthSeed` / `BuildReencryptAuthSeedReq` / `HandleReencryptAuthSeedReq` / `VerifyReencryptAuthSeedReply` / `DecryptAuthSeed*` / `SubmitAuthSeedTx` / `SignAndSubmitSystemTx` 等门限解密原语。 | ✅ 已实施（单测跑通） |
| `tee-chain/epoch.go` / `tee-chain/util.go` | 首个纪元冻结创世代群公钥锚点（`DKG_GENESIS_PUB_KEY`/`DKG_GENESIS_PUB_COMMITS`），供 seed 加解密固定使用。 | ✅ 已实施 |
| P2P 份额收集（`ReencryptAuthSeedReq/Reply` 广播与汇聚） | 每节点收集 ≥ t 份重加密份额；驱动 DKG 就绪后自动触发。 | ⬜ Phase 3 |
| 创世后 seed 注入驱动（DKG 就绪 → `SealAuthSeed` + `SubmitAuthSeedTx`） | 一次性系统交易把密文写链。 | ⬜ Phase 3 |
| 有害节点退出（seedCheck 失败 → 进程退出） | 现仅 ok=false 不缓存；退出判定待接。 | ⬜ Phase 4 |

### 9. 分阶段实施

#### Phase 1 — 端到端门限解密集成测试（关键路径，先坐实可行性）✅

真实多节点 DKG：`EncryptSecret(创世群公钥, seed)` → 广播重加密 → 收集份额 → `Recover` → `DecryptSecret == seed`。这是全方案唯一「生产未接线」的密码学环节（见 §8），跑通即证明技术成立。**验收**：seed 往返一致；篡改密文/份额不足/份额损坏分别产生预期结果（后两者可区分）。

#### Phase 2 — auth 合约加密文存储 + set_seed 系统分支 ✅

新增 seed store；DKG/密文缺失时拒绝；系统分支只搬运确定性字节。codec/dispatch/ABI 由 `hack/gen_codec.sh auth` + contractgen 重生成（生成物与实现一致，`go test ./tee-chain/runtime/module/auth/... ./tee-chain/runtime/wasm/...` 通过）。**验收**：三节点对同一 set_seed tx 产出相同状态根（接现有状态根审计）。

#### Phase 3 — 接线 LoadConfig + DKG 就绪触发解密 + P2P 份额收集 ⬜

懒加载 + 就绪门控（已就绪）+ P2P 广播收集 ≥ t 份额 + 创世后一次性注入驱动。**验收**：DKG 就绪前 auth 服务返回未就绪；就绪后各节点派生出相同密钥；密钥域分离且一致。

#### Phase 4 — 有害节点判定 ⬜

解密后校验 seedCheck；校验失败退出，份额不足仅重试。**验收**：注入损坏份额的节点被判定有害退出；网络抖动不误杀。

### 10. 迁移与灰度

- 测试环境**重新创世**：创世后首个 DKG 就绪即执行首次 set_seed，跳过历史明文 config 的迁移窗口。
- 生产若需迁移存量明文 config：属独立一次性流程，另立设计（旧明文 seed → 门限密封 → set_seed），本方案不覆盖。
- 灰度：Phase 1/2 在测试链验证共识确定性；Phase 3/4 验证重启/重放/有害判定不变式后再上生产。

### 11. 风险与开放问题

| 风险 | 说明 | 缓解 |
|------|------|------|
| 门限解密生产链路未接通 | P2P 份额收集未接线（Phase 3） | Phase 1 密码学原语已单测跑通，Phase 3 专项接通并测稳 |
| 加密公钥误用当前纪元 | 轮换后加密 → 创世代份额解不出 | §5 锚定不变式 + `epoch.go` 冻结锚点，单测钉死「锚定创世代」 |
| 解密阻塞启动/共识 | 门限解密是网络往返 | 懒加载 + 就绪事件异步触发，不阻塞主链路 |
| 误杀健康节点 | 份额不足被当有害 | D4：区分「未解出(重试)」与「解出但校验失败(退出)」 |
| seedCheck 泄露 | seedCheck=blake2b(label‖seed) 是单向承诺 | blake2b-256 抗原像；seed 32B 全熵，不可字典反推 |
| seed 内存驻留 | 运行期明文 seed/密钥在内存 | 与所有方案相同（用密钥必驻内存）；取到明文门槛提到门限协同 |

---

## Part II — 密钥职责拆分（JWTSecret → KeyWrapSecret）

### 12. 背景

service 层 `pkg/services/auth/config.go` 的 `AuthConfig`（由 seed 派生填充）里的两个密钥字段：

- `SeedSecret`：email → 钱包地址/私钥的派生根（`pkg/services/wallet/derive.go:37-50`）。
- `JWTSecret`：**名字说是给 JWT 用，但当前唯一的生产用途是钱包私钥的 key-wrap**：
  `serverKey(email) = sha256(JWTSecret + ":keywrap:" + email)`（`pkg/services/wallet/derive.go:69-72`），
  用于 AES-256-GCM 加密/解密用户的派生私钥（`aes-256-gcm-server`）。

而真正的 JWT 能力（`pkg/services/auth/jwt.go` 的 `JWTService`：`IssueToken` / `IssueRecoveryToken` / `ParseToken`）
**没有任何生产调用点**，只有 `jwt_test.go` 引用。登录/恢复实际使用的是不透明 token：

| 凭证 | 形式 | 存储 |
|------|------|------|
| 访问 Token | `auth_tee_<64hex>` | `types.GatewayTokenInfo`（Pebble + 链上 gateway） |
| Refresh Token | `refresh_tee_<64hex>` | `types.RefreshTokenInfo`（30 天，轮换） |
| 签名/恢复 Token | `sig_<ts>_<email>` | `types.SignSession` |

由此产生三个问题：

1. **命名误导**：`JWTSecret` 实际是 key-wrap 密钥。
2. **职责耦合**：若将来启用 JWT 并轮换 `JWTSecret`，存量加密私钥会全部无法解密。
3. **fail-open**：旧实现（product-key 密封版）在 sealed seed 存在但解密封失败时，把两个 secret 置空并缓存；空 `JWTSecret` 会让 key-wrap 可被任何人复算，空 `SeedSecret` 会让地址可被任何人推导。Part I 的 `LoadConfig` 已改为「密钥未就绪 → 不缓存」，fail-closed 的钱包侧入口检查仍待做（见 §15）。

### 13. 目标与非目标

#### 目标

1. 把钱包 key-wrap 从 `JWTSecret` 解耦到独立字段 `KeyWrapSecret`。
2. 迁移安全：**存量 `aes-256-gcm-server` 密文必须继续可解**（密文可能已在链上）。
3. 跨节点一致：所有节点从同一个门限重建 seed 派生同一个 key（Part I 机制）。
4. 失败时 **fail-closed**：seed 不可用 / 密钥未就绪时，钱包相关操作明确报错，不再用空密钥。
5. 清理或明确标注未接线的 `JWTService`。

#### 非目标

- 不改变钱包地址派生算法（`SeedSecret` 保持不变）。
- 不启用 JWT 登录（是否接线另行决策）。
- 不改链上 `auth` 合约结构（链上只有密文 seed + seedCheck，密钥只存在于节点内存）。

### 14. 方案

> ⚠️ 历史注记：原计划方案 A 的过渡派生用标签 `tee-auth-jwt-v1`。本链为**测试环境重新创世**，
> 无存量密钥密文需要兼容，Part I 实施时已直接采用**三域独立标签**（§6），即一步到位的方案 B。
> 「零迁移」讨论仅对将来生产迁移（从旧明文链迁出）时有参考意义。

#### 目标形态（当前实现基线）

```go
// pkg/services/auth/seed_derive.go — seed → 三把域分离密钥
jwtSecret     = hex(blake2b-256("tee-auth-jwt-v1"     || seed))
seedSecret    = hex(blake2b-256("tee-auth-seed-v1"    || seed))
keyWrapSecret = hex(blake2b-256("tee-auth-keywrap-v1" || seed))
```

```go
// config.go
type AuthConfig struct {
    JWTSecret     string // 仅供 JWT（当前未接线）
    KeyWrapSecret string // 钱包私钥 key-wrap
    SeedSecret    string // 地址/私钥派生根
    ...
}
```

```go
// wallet/derive.go
func (s *WalletService) serverKey(email string) []byte {
    h := sha256.Sum256([]byte(s.cfg().KeyWrapSecret + ":keywrap:" + email))
    return h[:]
}
```

- wallet 代码不再引用 `JWTSecret`，密钥职责按域名隔离，可独立轮换（将来）。
- 若存在自旧明文链迁移来的 `aes-256-gcm-server` 存量密文：解密需**双读回退**——新 key（`tee-auth-keywrap-v1`）失败后回退旧 key（`sha256(jwtSecretV1 + ":keywrap:" + email)`，其中 `jwtSecretV1` 用 `tee-auth-jwt-v1` 派生），命中后用新 key 惰性重加密写回（本地 + 链上 `AuthStorePrivateKey`，失败只记日志）。重新创世环境无此需求。

#### 不采用的方案

| 方案 | 不采用原因 |
|------|-----------|
| 用 `SeedSecret` 直接做 key-wrap | 地址派生根泄露 = 所有用户私钥可推，两个职责绑死 |
| 每节点本地随机密钥 | 密文要上链共享，跨节点无法解密 |
| 直接用 `SECRET_DB.Seal(product key)` 存 seed | 密封物对所有同产品 enclave 可读，信任边界过宽（已回退的旧方案）；product key 轮换/换产品即全部失效 |

### 15. 详细改动

#### 15.1 `pkg/services/auth/config.go`

- `AuthConfig` 新增 `KeyWrapSecret string`；由 `deriveAuthSecrets` 从 seed 派生填充（Part I 机制）。
- **fail-closed**：seed 未就绪时 `LoadConfig` 只返回非密钥字段且**不缓存**（已实现）；钱包加密/解密入口在密钥为空时返回明确错误，不得用空密钥继续。二选一实现：
  - 新增 `SecretsReady bool` / `SecretsErr error` 字段，wallet 相关入口检查后返回错误；
  - 或新增 `LoadSecrets(tc) (*Secrets, error)`，钱包只走这个入口（推荐，职责更清晰）。

#### 15.2 `pkg/services/wallet/derive.go` / `encrypt.go`

- `serverKey` 改用 `KeyWrapSecret`。
- （仅生产迁移时）新增 `legacyServerKey` + 统一 `openWith`，实现双读回退与惰性重加密。
- `encryptWithServerKey` / `DecryptWithServerKey` 在密钥不可用时返回明确错误。

#### 15.3 `pkg/services/auth/jwt.go`

- 若确定不启用 JWT：删除 `JWTService` 与 `jwt_test.go`（当前唯一调用方），并在 `config.go` 注释说明 `JWTSecret` 仅为兼容保留。
- 若保留：在 `NewJWTService` 处校验密钥非空（fail-closed 同样适用）。

#### 15.4 测试

- `graph/auth_test.go`、`pkg/services/wallet/wallet_test.go` 的 `AuthConfig` 字面量补充 `KeyWrapSecret`。
- 新增跨节点一致性：两个节点同 seed → `KeyWrapSecret` 相同。
- 新增 fail-closed：seed 不可用时钱包加密/解密返回错误，而不是用空密钥。
- （仅生产迁移时）新增回归：旧标签加密的 blob 在新实现下仍可通过回退解密。
- 现有 `TestWallet_EncryptWithServerKey_RoundTrip` 必须保持通过。

### 16. 迁移与灰度（Part II）

- 测试环境重新创世：无存量密文，直接采用三域独立密钥，一步到位。
- 生产迁移（若从旧明文链迁出）：先上线「新 key 加密 + 新/旧双读解密」，观察回退命中次数（日志/指标），存量迁移完、至少保留旧标签一个大版本后再删除回退分支。
- 轮换语义：将来轮换 seed 会同时改变 `SeedSecret`（地址派生）与 `KeyWrapSecret`；地址侧有 `AuthUser.Address` 优先复用，私钥侧必须依赖双读回退与重加密。轮换前需评估（且 seed 轮换本身超出 Part I 范围）。

---

## Part III — 派生标签汇总（规范）

| 密钥 | 派生 | 用途 |
|------|------|------|
| seedCheck | hex `blake2b-256("tee-auth-seed-check-v1" ‖ seed)` | 链上承诺，解密后校验 |
| SeedSecret | hex `blake2b-256("tee-auth-seed-v1" ‖ seed)` | email → 地址/私钥派生根 |
| KeyWrapSecret | hex `blake2b-256("tee-auth-kw-v1" ‖ seed)` | 钱包私钥 AES-256-GCM key-wrap |

标签变更 = 密钥变更 = 存量密文失效，任何改动必须同步更新本表并评估迁移路径。

> 已删除：`JWTSecret`（`tee-auth-jwt-v1`）与未接线的 `JWTService`（`jwt.go`/`jwt_test.go`）。登录/恢复用不透明 token，JWT 能力无生产调用点；将来启用 JWT 时新增独立域标签与密钥字段。

---

## 验收标准（整体）

**Part I（门限密封）**

1. `SetConfig`/合约执行路径无任何 `crypto/rand`；同一 set_seed tx 在三节点产出相同状态根。
2. 链上无 JWT/seed 明文，只有密文 + seedCheck。
3. DKG 就绪后各节点派生出一致的密钥；DKG 未就绪时 auth 服务返回未就绪且不影响共识。
4. 端到端门限解密集成测试通过；有害判定测试通过。

**Part II（职责拆分）**

5. wallet 只用 `KeyWrapSecret`（`tee-auth-kw-v1`），不再引用 `JWTSecret`；`JWTService` 已删除。
6. `go vet ./pkg/services/... ./graph/` 与相关单测通过。
7. seed 不可用时钱包操作 fail-closed（入口检查待接，见 §15.1）。
