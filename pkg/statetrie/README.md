# statetrie — Substrate-style Base-16 Modified Merkle Patricia Trie (Go)

纯 Go 实现的 Substrate 状态树，用于给 TEE 子链的合约状态提供**确定性承诺（state root）**。

## 1. 为什么不用 Gossamer

Go 生态里确实有现成实现：

- `github.com/ChainSafe/gossamer/pkg/trie`（v0.9.0）
  - 完整的 base-16 MPT、LayoutV0/V1、child trie、proof、快照、增量 delta。
  - 但它 **LGPL-3.0-only**；`go.mod` 要求 Go 1.21，并强制
    `go-ethereum v1.13.13`、`pebble v1.1.0`，还有
    `replace github.com/tetratelabs/wazero => github.com/ChainSafe/wazero`。
    引入会与当前 TEE 工程的依赖（`go-ethereum v1.10.20`、旧版 pebble、wazero）冲突，
    且静态链接 LGPL 代码进商业 TEE 产品有合规风险。
  - 其源码中部分边界（如 `ClearPrefixLimit`）带有
    `TODO check this is the same behaviour as in substrate`，不保证与 `sp-trie` 字节级一致。

因此本包采用 **“借规范、Go 自研”**：直接按
`substrate/primitives/trie/src/{node_header,node_codec,trie_stream}.rs`
与 `paritytech/trie/trie-db/src/{node,triedbmut}.rs` 的编码与结构实现，
不引入 Gossamer 依赖。Gossamer 只作为**测试预言机**使用（见下面已知向量）。

## 2. 实现的规范细节

| 项目 | 实现 |
|------|------|
| 基数 | 16 叉（nibble），路径压缩在 leaf/branch 的 partial key |
| 节点类型 | leaf / branch(no value) / branch(with value) / hashed-value leaf / hashed-value branch |
| 扩展节点 | 不单独编码；单子节点 branch 折叠为 branch 的 partial（`USE_EXTENSION=false`） |
| 长度编码 | SCALE compact（不是 RLP） |
| 分支子节点 | 16-bit little-endian bitmap |
| 子节点内联 | `len(encoded) < 32` 时内联为 `compact(len)||node`，否则 `compact(32)||blake2b(node)` |
| 大 value | `len(value) >= 32` 时使用 hashed-value 变体，节点内只存 32 字节哈希 |
| 节点哈希 | blake2b-256 |
| 空树根 | `blake2b_256([0x00])` |
| root | 永远是根节点编码的 blake2b-256（即使根节点 <32 字节也哈希） |

## 3. API

```go
tr := statetrie.New()                 // LayoutV1, 阈值 32，保留外部 value 供 Get
tr := statetrie.NewV0()               // LayoutV0, 全部内联
tr := statetrie.NewRootOnly(32)       // 只算 root，不保留外部 value（推荐链上使用）
tr := statetrie.BuildFromPairs(pairs, 32)

tr.Put(key, value)
tr.Delete(key)
value, ok := tr.Get(key)
root := tr.Root()                     // 增量：仅重算变更路径（节点哈希缓存）
enc := tr.RootNodeEncoding()          // 调试/测试用
entries := tr.Entries()               // 按 key 排序
```

## 4. 共识接入（已启用）

- `TeeChain.stateTrie`：启动时从已提交的共识 KV 建树，内存中维护。
- `tee-chain/state_root.go`：
  - `consensusStatePrefixes` / `consensusStateDeniedPrefixes`：共识 namespace 白名单；
    排除 `web3auth` 会话缓存、`G_partial_sig_`、`G_tx_index_`、`G_tx_err_pool_`、`_appstate` 等本地数据。
  - `buildConsensusTrie()`：启动 / `InitChain` 后重建。
  - `applyBlockWrites()`：每块只应用**共识 key** 的明文增量。
- `pkg/types.Txn` 增加 `NewTrackedTransaction()` / `Writes()`：捕获区块的明文写入集
  （同一 key 多次写取最终值，删除记 tombstone）。
- `FinalizeBlock`（Substrate 风格）：
  - 使用 tracked txn；`FinalizeTx` 整块执行成功后，`applyBlockWrites()` 应用整块 changeset；
  - `Trie.Root()` 使用节点哈希缓存，只重算变更路径（约 O(changes·log N)），不再每块全量扫描/重建；
  - root 写入 `AppState.StateRoot` 并作为 ABCI `AppHash`（与 Substrate 把 `state_root` 写进块头一致），
    跨节点一致性由下一个块头 `AppHash` 校验完成；
  - 本地安全网：高度 1 及每 `stateRootAuditInterval`（1024）块做一次全量重建比对
    （`VerifyStateRoot`），不一致则 rollback + 重建内存 trie + 返回 error（共识 halt）。
- `AppState.Hash()`：**始终**返回 32 字节状态根作为 ABCI `AppHash`；
  尚未建树时（如 `InitChain` 前）返回空 trie 根 `blake2b([0x00])`，
  不再回退到旧的常量 hash。没有环境变量开关。

同时修掉两个会直接制造分歧的写路径：

- `SetEpochStatus` 改为走区块 txn（`TxnSetEpochStatus`），不再直写 DB。
- `HubSyncStep2` / `HubSyncEnd` 的 `LastSync` 改用区块时间，不再用 `time.Now()`。

### 增量哈希（Substrate 的更新方式）

`Put` / `Delete` 只使变更路径上的节点哈希缓存失效，`Root()` 只重新编码这条路径。
10k key 基准（`go test ./pkg/statetrie -bench`）：

| 操作 | 耗时 |
|------|------|
| 未变更 `Root()` | ≈ 170 ns |
| 单次 `Put` + `Root()` | ≈ 5 µs |
| 全量重建（旧实现每块做一次） | ≈ 6.5 ms |

### 上线（重新创世）

测试环境直接重新创世即可：

1. 用新二进制重新生成 genesis（`hack/chain_v2_init.sh` / `hack/chain_v2_gen_node.sh`），
   所有节点使用同一个 genesis。
2. 启动后 `InitChain` 写入的 genesis AppHash 就是状态根；之后每个区块的
   `AppHash` 都是执行后的状态根。
3. 首次 `setAuthConfig` 由请求节点在 enclave 内生成 sealed seed 并上链；
   新链没有 legacy 配置，不需要迁移。

注意：如果在**已有链**上直接启用（不重新创世），所有验证者必须同时升级且
状态完全一致；任一节点状态不同都会导致该区块 `AppHash` 不同，共识显式 halt。
这是期望行为（fail loudly）。

### auth secret 的确定性方案

`auth.SetConfig` **不再** 在共识执行里使用 `crypto/rand`：

- 链上新增独立存储 `auth.sealed_seed`（`StoreValue[[]byte]`），只存
  **product-key 密封后的密文**；`AuthConfig` 结构不变，无需 SCALE 迁移。
- `set_config` 新增一个尾部参数 `sealedSeed`（ABI 已重新生成）。
  请求节点在 enclave 内生成 32 字节 seed 并用 `SealWithProductKey` 密封。
- 宿主侧 `pkg/services/auth.LoadConfig` 在 enclave 内 `Unseal`，再用
  blake2b-256 + 域名分离派生：
  - `JWTSecret = hex(blake2b("tee-auth-jwt-v1" || seed))`
  - `SeedSecret = hex(blake2b("tee-auth-seed-v1" || seed))`
- 普通配置更新复用已存 sealed seed（`AuthSetConfig` 先查询再传回），不会轮换；
  system 更新显式传入新 seed 时才会轮换。

剩余注意点：

- 旧 runtime 版本若仍走 WASM 路径，`set_config` 的 17 参数 ABI 不被旧 WASM 支持；
  迁移调用应在新 native runtime 激活之后进行。
- 首次初始化沿用原权限模型（首个调用者不限 system）。
- **legacy 配置**（还没有 sealed seed）允许节点签名的 `set_config` 做一次性迁移；
  迁移完成后只有 system 能更新/轮换 sealed seed。
- GraphQL `setAuthConfig` 目前没有管理员指令保护，且提交者是节点签名密钥；
  生产环境建议在 GraphQL 层加管理员校验，避免抢跑首次初始化/迁移。

## 5. 验证

已通过：

- 全部单元测试：`go test ./pkg/statetrie/...`
- 官方 `sp-trie` 未哈希编码向量：
  - 单条 `0xaa -> 0xbb`：`42 aa 04 bb`
  - 两条不相交 key：`80 12 00 14 43 03 14 04 ff 14 43 08 19 04 fe`
  - `0xaa` / `0xaaaa` / `0xaabb` 的 branch-with-value 结构
- Gossamer 测试中的独立 Substrate 期望哈希：
  - 空根 `03170a2e...4c111314`
  - leaf `[1,2,3] -> [1]` `a8137cee...4e4ad9a3`
  - branch-with-value `aa7e5748...4821e3dd`
  - 32 字节内联值 `98fcd66b...1ab5965d`

## 6. 性能（i7-9700F，10k 条 40B key / 8–63B value）

| 操作 | 耗时 |
|------|------|
| 构建 10k（`BuildFromPairs`，含首次全量哈希） | ~6.5 ms |
| 未变更时 `Root()`（缓存命中） | ~170 ns |
| 单次 `Put` + `Root()` | ~5 µs |
| `Get` | ~186 ns |

`Put` / `Delete` 只使变更路径上的节点哈希缓存失效，`Root()` 只重新编码这条路径
（O(changes·log N)），不再每块全量重算。首次 `Root()`（或全量重建）仍是 O(N)。

## 7. 持久化与证明

已实现（库层）：

- 节点严格解码（`decode.go`：`decodeNode` / `decodeCompact`）
- `NodeStore` / `LoadTrie` / `Collect` / 变更节点收集（`store.go`）
- 链层 bootstrap / persist / load：`tee-chain/trie_store.go`（`_trie_v1_` 前缀，随区块 txn 原子提交）
- 区块接线：`FinalizeBlock` 应用 changeset、计算 root、增量写入节点；启动仍走全量重建

尚未实现：

- 启动从 `_trie_v1_` 加载（按当前需求暂不启用）
- GC / 引用计数、lazy 加载
- Merkle proof 生成/验证（`generate_trie_proof` / `verify_trie_proof`）
- 快照 / state sync（CometBFT）、child trie

实施计划见 [`docs/chain/state-trie-persistence-plan.md`](../../docs/chain/state-trie-persistence-plan.md)。
