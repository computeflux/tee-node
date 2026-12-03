# 状态 Trie 持久化与 Proof 校验实施计划

> 状态：**部分实现（Phase 0 + Phase 1 基础层）**
> 关联模块：`pkg/statetrie`、`tee-chain/state_root.go`、`tee-chain/trie_store.go`、`tee-chain/consensus.go`、`pkg/types/db_txn.go`、`graph/`
> 前置工作：Substrate Base-16 MPT（`pkg/statetrie`）+ 增量哈希 + `AppHash` 已启用（见 `pkg/statetrie/README.md`）

---

## 1. 目标与非目标

### 目标

1. **Trie 节点持久化**：按 `blake2b(node)` 把节点编码存进 Pebble（独立前缀，不参与状态根），随区块 txn 原子提交。
2. **启动从 root 加载**：启动时读取 `AppState.StateRoot`，从节点存储加载 trie，不再全量扫描合约状态重建。
3. **旧节点回收**：引用计数 + 归零删除（或等价的保守 GC），保证稳态下磁盘不无限增长。
4. **Proof**：`Prove` / `VerifyProof`，语义与 `sp-trie` 的 `generate_trie_proof` / `verify_trie_proof` 对齐，供轻客户端/跨链验证。
5. **状态根字节不变**：任何阶段都不得改变 root 算法；升级前后同一状态必须得到同一 `AppHash`。

### 非目标（本计划不做）

- CometBFT State Sync（`ListSnapshots`/`OfferSnapshot`/`ApplySnapshotChunk`）——节点存储是它的前置，但快照协议单独排期。
- 历史状态查询（按高度回溯）——默认只保留**当前** root 可达的节点；archive 模式可作为后续开关。
- child trie / 多状态版本（Substrate 的 `state_version`）——当前只有 LayoutV1。

---

## 2. 现状与差距

| 能力 | 现状 | 差距 |
|------|------|------|
| 状态根算法 | ✅ `pkg/statetrie`，已对 sp-trie/Gossamer 向量 | 无 |
| 增量 root | ✅ 节点哈希缓存，`Root()` 只重算变更路径 | 无 |
| 区块提交 root | ✅ `FinalizeBlock` → `AppState.StateRoot` → `AppHash` | 无 |
| 节点编码 | ✅ `encodeNode` | ❌ **无 `decodeNode`** |
| 节点落盘 | ❌ 纯内存，每块只更新内存 trie | 需新增存储层 |
| 启动 | ❌ `buildConsensusTrie()` 全量扫描 `SECRET_DB` 共识前缀 | 改为从 root 节点加载 |
| GC | ❌ 无（内存 trie 覆盖旧节点） | 需 refcount / 保守 GC |
| Proof | ❌ 无 | 需生成 + 校验 |
| 对外接口 | ❌ 只有 `contractDryRun` 等 | 需 `stateProof` 查询 |

关键代码位置：

- `pkg/statetrie/trie.go`：`Trie`、`node`、`encodeNode`、`Root`、`makeValueRef`、`valueRef`、`ValueHashAt`
- `tee-chain/state_root.go`：`consensusStatePrefixes`、`buildConsensusTrie`、`applyBlockWrites`、`verifyBlockWrites`、`VerifyStateRoot`
- `tee-chain/trie_store.go`：`persistTrieChanges`、`verifyPersistedTrie`、`loadTrieFromStore`、`bootstrapTrieStore`
- `tee-chain/consensus.go`：`NewTeeChain`、`InitChain`、`FinalizeBlock`、`Commit`
- `pkg/types/db_txn.go`：`Txn`（`pebble.IndexedBatch` + 明文 `Writes()` 追踪）
- `tee-chain/app.go`：`AppState.StateRoot`

---

## 3. 总体设计

### 3.1 架构

```
                 ┌────────────────────────────────────────────┐
  区块执行        │ FinalizeTx  →  txn.Writes()（明文 changeset）│
                 └───────────────────┬────────────────────────┘
                                     │ applyBlockWrites
                                     ▼
                 ┌────────────────────────────────────────────┐
                 │ 内存 Trie（节点哈希缓存，副本写时失效）        │
                 │  Root() → 32B state root                    │
                 └───────────────────┬────────────────────────┘
                                     │ 收集本块变更节点/值 + refcount 增量
                                     ▼
                 ┌────────────────────────────────────────────┐
                 │ 区块 txn（同一 pebble.IndexedBatch）          │
                 │  - 合约状态 key（Sealed，tracked）            │
                 │  - _trie_v1_node_<hash>（内部，不 tracked）   │
                 │  - _trie_v1_val_<hash>（内部，不 tracked）    │
                 │  - _trie_v1_rc_<hash>（内部，不 tracked）     │
                 └───────────────────┬────────────────────────┘
                                     │ Commit（原子）
                                     ▼
                               PebbleDB
                                     │ 启动
                                     ▼
        AppState.StateRoot → 从 _trie_v1_node_ 加载 root →（懒）加载子节点
```

### 3.2 存储布局

所有内部 key 使用独立前缀，**绝不进入 `consensusStatePrefixes`**：

| Key | Value | 说明 |
|-----|-------|------|
| `_trie_v1_node_` + `hash[32]` | 节点明文编码（入库前 Sealed） | 只有「被父节点按 hash 引用」的节点和 root 才落盘 |
| `_trie_v1_val_` + `hash[32]` | 外部 value 明文（入库前 Sealed） | `len(value) >= 32` 的 hashed-value |
| `_trie_v1_rc_` + `hash[32]` | `uint64` LE 引用计数 | 节点与 value 共用一套计数空间 |
| `_trie_v1_meta_` + `name` | 描述 | 如 `version=1`、`genesis_root` |

要点：

- **hash 永远对明文编码计算**（`blake2b(plaintext)`），存储加密与承诺无关。读取时先 `Unseal` 再解码/校验。
- 子节点编码 `<32` 时内联在父节点里，**不单独落盘、不单独计数**；root 无论大小都落盘。
- 外部 value（`>=32`）按内容 hash 去重，可能被多个叶子共享，因此必须有 refcount。
- 内部 key 必须被 `isConsensusStateKey` 明确排除（在 `consensusStateDeniedPrefixes` 加 `_trie_v1_`，并在测试中断言）。

### 3.3 生命周期

| 时机 | 行为 |
|------|------|
| 启动 | 读 `AppState.StateRoot` → 存在则 `LoadTrie(root)`；否则/失败则 `buildConsensusTrie()` 全量重建并 **bootstrap** 节点存储 |
| `InitChain` | genesis 写入后全量重建 → bootstrap 节点存储 → 写 genesis root |
| `FinalizeBlock` | apply changeset → `Root()` → 收集变更 → 写节点/value/refcount 到**区块 txn** → `AppState.StateRoot` |
| `Commit` | 区块 txn 原子提交（状态 + 节点 + 计数一起生效） |
| 崩溃后重启 | DB 回到上一个已提交块；CometBFT 重放未提交块 → 重新 apply（幂等） |
| 每块校验 | `verifyBlockWrites`（写集→Trie，含外部 value 的 `ValueHashAt`）+ `verifyPersistedTrie`（变更节点/根/外部 value 与区块 txn 内容逐字节比对）；bootstrap 重建 root 必须等于父 `AppState.StateRoot`；跨节点由 CometBFT AppHash 保证 |

---

## 4. 详细设计

### 4.1 节点解码器（Phase 0，一切的前置）

`pkg/statetrie` 目前只有编码。需要新增 `decode.go`：

```go
// decodeNode 是 encodeNode 的严格逆过程，按 node_header 解析：
// - size_and_prefix 的长度头（SCALE compact 变体）
// - partial key（nibble packing）
// - branch 的 16-bit LE bitmap
// - inline child（<32）/ hashed child（compact(32)||hash）
// - inline value / hashed value（32B）
func decodeNode(enc []byte) (*node, error)
```

验收：

- 对所有节点类型（leaf / branch / branch-with-value / hashed-value 变体）满足 `decode(encode(n)) == n`。
- 对 `pkg/statetrie` 现有 sp-trie 向量做「编码→解码→再编码」字节级相等。
- 对截断/多余字节/非法 bitmap 返回 error（解析必须严格，便于发现存储损坏）。

### 4.2 变更节点收集

需要知道「本块哪些节点变了」，且不能 O(N) 扫全树。

设计：给 `Trie` 增加可选的收集钩子（仅区块执行期开启）：

- `invalidate()` 时记录节点**首次失效前的 hash**（old hash）与节点指针；
- `ensureHash()` 计算新哈希后，记录 `(newHash, encoding)`；
- 区块结束时得到 `changedNodes` 与 `oldHash → newHash` 映射；
- 过滤规则：只写 `len(encoding) >= 32` 的节点，root 例外（总是写）；
- 外部 value：从 `txn.Writes()` 直接收集（`len(value) >= 32` 时 `hash = blake2b(value)`），无需保留在 trie 内存里。

> 现有 `Trie` 的哈希缓存已经天然把「未变更子树」排除在重编码之外，收集钩子只会在缓存失效的节点上触发，成本 O(changes·log N)。

### 4.3 原子写入与 `Txn` 扩展

`FinalizeBlock` 已有 `app.onGoingBlock`（`pebble.IndexedBatch`）。节点写入必须走**同一个 batch**：

在 `pkg/types/db_txn.go` 增加内部写入 API（加密但**不进入** `Writes()`）：

```go
// SetInternal / DeleteInternal / GetInternal
// - 与 Set/Delete 一样经过 Sealer（保持 TEE 磁盘机密性）
// - 不调用 recordWrite，因此不会出现在 Writes() 中，也不影响状态根
func (txn *Txn) SetInternal(key, value []byte) error
func (txn *Txn) DeleteInternal(key []byte) error
func (txn *Txn) GetInternal(key []byte) ([]byte, error)
```

- 为什么用内部加密路径而不是裸 Pebble 写：保持「落盘内容不泄露合约值」的一致性；small value 会内联在节点里，裸存会把余额/计数等明文写到磁盘。
- 代价：每块多 O(changes) 次加解密；这是可接受的，且远小于旧的 O(N) 全量扫描。
- `recordWrite` 也可做防御：即使有人误用 `Set` 写 `_trie_v1_`，也在 `recordWrite` 里跳过内部前缀并打日志。

**顺带修正 `_appstate` 的原子性**：当前 `Commit` 先提交区块 txn，再单独
`saveAppState()` 写 `_appstate`（`AppState.StateRoot` / `Height` / `RuntimeVersion`）。
两步之间崩溃会让「合约状态 + trie 节点」已到 H、而 `_appstate` 仍在 H-1，启动加载
root 时会读到旧值。计划在 Phase 1 把 `_appstate` 并入同一个区块 txn
（`TxnSetJson(onGoingBlock, []byte("_appstate"), &app.state)`），实现状态、trie 节点、
AppState 三者原子提交；`Commit` 只在提交成功后清理内存状态。

### 4.4 启动加载（Phase 1 先 eager，Phase 2 再 lazy）

**Bootstrap（首次/迁移/损坏修复）**

1. `buildConsensusTrie()` 全量重建（现有逻辑）。
2. 遍历 trie，收集所有应落盘节点（rule 同 4.2）与外部 value。
3. 用一个 txn 写入 `_trie_v1_node_` / `_trie_v1_val_`，refcount 初始化为 1。
4. root 也计入 refcount（作为「持有者引用」）。
5. 提交，并校验重新加载的 root == 计算结果。

**正常启动**

1. `loadAppState()` 得到 `StateRoot`。
2. `LoadTrie(root)` 读 root blob → `decodeNode` → 递归加载 hashed children。
3. 若 root 不存在 / 解码失败 / 子节点缺失 → 打 ERROR，回退到 Bootstrap（全量重建），不要静默继续。
4. 校验加载后的 `Root() == StateRoot`。

**Lazy（Phase 2）**

- `node` 增加 `loaded bool`；未加载节点只持有 `hash`。
- `Get` / 变更时按需 `GetInternal` + `decodeNode`。
- 变更路径需要**写时复制**：`insert`/`remove` 在触达未加载节点时先物化，避免破坏共享节点。
- 注意：LAZY 只优化启动时间/内存；持久化格式与 Phase 1 相同。

### 4.5 GC 与引用计数

#### 方案 A：引用计数（目标方案，匹配 Substrate）

- `rc(hash)`：节点/value 被引用的次数。
- **区块级增量**：对每个被重写的父节点，比较其 old 编码与 new 编码的子引用集合：
  - 新增的 hashed child / external value hash → `rc++`
  - 消失的 hashed child / external value hash → `rc--`
  - inline child 不产生引用（已内联）
- **root 持有者**：root 变化时，新 root `rc++`，旧 root `rc--`。
- `rc == 0` → 在同一 batch 内 `DeleteInternal`（节点 + value + rc key）。
- **同区块多次重写**：用一个 `pending` map 聚合净增量，区块结束统一应用；避免同一父节点被多写导致重复计数。
- **重放/失败**：
  - 变更集与 refcount 增量**只从已提交状态 + 本块 changeset 推导**；
  - `FinalizeBlock` 失败 → rollback batch + 从持久化/DB 恢复内存 trie；
  - `Commit` 失败 → 进程必须停止（不要带脏内存继续）；
  - 崩溃 → batch 未提交，重启重放，增量重新计算一次，幂等。
- **不变式**（测试与审计）：
  - 当前 root 可达的每个 hashed 节点在存储中存在且 `rc >= 1`；
  - `rc` 不为负；
  - 周期性用「遍历当前 trie 统计每条边」重算一遍 rc，与存储值比对（只在审计块做，O(N)）。

#### 方案 B：保守 GC（备选，若 refcount 风险过高）

- 每块记录写入了哪些 hash（`_trie_v1_meta_journal_<height>`），保留最近 `K` 块（覆盖重放窗口）。
- 周期性 mark：遍历当前 trie 收集可达 hash；sweep：删除 journal 中早于 `K` 且不可达的 hash。
- 简单、崩溃安全，但需要周期性 O(N) 扫描与额外 journal 空间。

> 建议：**先实现方案 A**（用户要求引用计数），把方案 B 作为回归/兜底路径；两者接口一致（`NodeStore`），可切换。

### 4.6 Proof（sp-trie 语义）

#### 生成

```go
// Prove 返回一个 StorageProof：一组 blob，每条按 blake2b(blob) 自寻址。
// 包含：路径上所有节点编码（inline 的已含在父节点里）+ 命中的外部 value blob。
// 外部 value 从 NodeStore/ValueStore 读取（内存 trie 只保留 hash，不保留明文）。
func (t *Trie) Prove(keys [][]byte) ([][]byte, error)
```

- 从 root 开始按 nibble 走，遇到 hashed child 读取并加入 proof，遇到 inline child 随父节点一起带出。
- 遇到 hashed-value 节点：把 value blob 加入 proof。
- 不存在的 key：把查找到失败位置的路径节点加入 proof（用于不存在性证明）。

#### 校验

```go
// VerifyProof 与 sp_trie::verify_trie_proof 语义一致：
// items = [(key, Option<expected value>)]，None 表示断言该 key 不存在。
func VerifyProof(root Hash, proof [][]byte, items []ProofItem) error
```

- 把 proof 建成 `map[blake2b(blob)]blob`（与 `sp-trie` 的 `MemoryDB` 相同）。
- 从 `root` 取 blob，`decodeNode`；子引用按 hash 从 map 取，inline 直接解析。
- 对每个 item：读取 key，比较期望值（或断言不存在）。
- 任何缺失 blob / hash 不匹配 / 解码失败 / 值不符 → error。
- 严格性：proof 中未被引用的多余 blob 允许存在（与 sp-trie 一致），但可选做「全部被消费」检查。

#### 兼容性验证

- 用 `sp-trie` 离线生成固定向量（root + keys + proof + 期望值），硬编码进测试，覆盖：存在/不存在、inline value、hashed value、branch-with-value、多 key。
- 可选：CI 中用一个小的 Rust 程序交叉验证我们的 proof 能被 `sp-trie` 接受（不引入 Go 依赖）。

### 4.7 对外接口

- GraphQL（`graph/`）新增：

```graphql
type StateProof {
  root: String!        # hex，32B
  height: Int!
  proof: [String!]!    # base64 blob
}

type Query {
  stateProof(keys: [String!]!): StateProof!
}
```

- 限制：单次 `keys <= 64`、proof 总大小上限（如 2MB），防 DoS。
- 客户端从 CometBFT 区块头拿到 `app_hash`（即 root），再用 proof 校验任意 key，无需信任单个节点。
- 目前只支持**当前高度**；历史高度需要 archive 模式（非目标）。

---

## 5. 代码改动清单

| 文件 | 改动 |
|------|------|
| `pkg/statetrie/decode.go`（新） | `decodeNode`、`decodeValue`，严格解析 |
| `pkg/statetrie/proof.go`（新） | `Prove`、`VerifyProof`、`ProofItem` |
| `pkg/statetrie/trie.go` | 变更收集钩子；可选 lazy 加载；`valueSink`（外部 value 落盘收集） |
| `pkg/statetrie/nodestore.go`（新） | `NodeStore` 接口 + 内存实现（测试用） |
| `pkg/types/db_txn.go` | `SetInternal` / `GetInternal` / `DeleteInternal`；`recordWrite` 跳过内部前缀 |
| `tee-chain/state_root.go` | `_trie_v1_` 加入 deny；`persistTrieChanges`、`loadTrieFromStore`、`bootstrapNodeStore`、refcount 算法 |
| `tee-chain/consensus.go` | `NewTeeChain` 从 root 加载；`InitChain` bootstrap；`FinalizeBlock` 写节点/值/计数 |
| `tee-chain/app.go` | 无结构变化（`StateRoot` 已是事实来源）；可选加 `TrieVersion` |
| `graph/*.graphql` + resolvers | `stateProof` 查询 |
| `docs/chain/README.md`、`docs/README.md` | 索引本计划 |
| `pkg/statetrie/README.md` | 增补持久化/GC/proof 章节 |

---

## 6. 分阶段实施

### Phase 0 — 解码器 + 存储骨架（无行为变化）

- 实现 `decodeNode` 与往返测试。
- 定义 `NodeStore` 接口；实现 `Trie.Collect()`（返回应落盘节点与外部 value）。
- `Txn.SetInternal/GetInternal/DeleteInternal`。
- **验收**：`decode(encode)` 全类型通过；`Collect` + 内存 store 回读 root 一致；现有测试全绿。

### Phase 1 — 原子持久化 + 启动加载（eager，archive 不删旧节点）

- `FinalizeBlock` 收集变更并写入区块 txn；`Commit` 原子落盘。
- `_appstate` 并入区块 txn，与状态、trie 节点原子提交（见 4.3）。
- `NewTeeChain` 从 root 加载；失败回退全量重建 + bootstrap。
- `InitChain` bootstrap。
- **验收**：连续 N 块后 kill -9 重启，加载成功且 `AppHash` 不变；节点存储与内存 trie 的 root 一致；`_trie_v1_` 不在状态根内（单测）；`Commit` 前崩溃不会出现「节点已落盘但 `_appstate` 未更新」。

### Phase 2 — Lazy 加载

- 节点按需解码；写时复制物化路径。
- **验收**：启动时间与内存显著下降；所有 Phase 1 测试保持通过；变更逻辑与 eager 结果字节一致。

### Phase 3 — Refcount + GC

- 编码差量 → refcount 增量；root 持有者引用；归零删除；`pending` 聚合。
- 审计钩子：周期重算 refcount 并与存储比对。
- **验收**：稳态写入磁盘有界；删除不误伤可达节点；重复执行/重放幂等；不变式测试通过。

### Phase 4 — Proof

- `Prove` / `VerifyProof`；sp-trie 向量；GraphQL `stateProof`。
- **验收**：存在/不存在/hashed value/branch-with-value 全部通过；篡改/缺失 proof 被拒；与 sp-trie 向量一致。

> 顺序说明：解码器是一切基础；持久化先于 lazy；GC 依赖「变更收集 + 旧编码读取」；proof 依赖解码器与节点存储。

---

## 7. 测试计划

| 类型 | 内容 |
|------|------|
| 单元 | 解码往返（全节点类型）；proof 正/负例；refcount 差量计算 |
| 持久化 | build → 落盘 → 重新加载 → root/Get 一致；块 txn 回滚不留下节点 |
| 重启 | N 块后重启加载；与全量重建 root 对比 |
| 幂等 | 同一 changeset 重放/重复 FinalizeBlock，存储与计数不变 |
| GC | 共享子树存活；归零删除；`rc` 非负；可达节点必存在 |
| Proof | sp-trie 固定向量；篡改/截断/替换 blob 均失败 |
| 集成 | 单节点重启、双节点一致性；审计块全量比对 |
| 基准 | 节点写入量/块、启动加载 vs 全量重建、proof 大小与生成耗时 |

---

## 8. 性能目标

| 指标 | 目标 |
|------|------|
| 每块额外写放大 | O(changes·log N) 个节点，通常 << 状态总量 |
| 启动 | 加载节点存储明显快于全量扫描 + Unseal 全部状态 |
| `Root()` | 保持当前 ~百 ns 级（缓存命中） |
| Proof | 单 key 路径 O(depth)，大小 O(depth·节点编码) |

---

## 9. 风险与开放问题

| 风险 | 说明 | 缓解 |
|------|------|------|
| 编解码不一致 | 解码器与编码器任何字节差异都会让 root 漂移 | 向量测试 + fuzz + 「解码再编码」字节相等 |
| refcount 删活节点 | 差量算错会删掉仍被引用的子树 | 不变式检查 + 周期重算 + 先 archive 再开 GC |
| 重放重复计数 | Commit 失败后内存已推进 | 失败即恢复 trie/停进程；增量只从已提交状态推导 |
| TEE 加解密开销 | 每块 O(changes) 次 Seal/Unseal | 只写变更；批量；必要时评估裸存（需接受明文落盘） |
| batch 过大 | 大块大量 key 变更导致写放大 | 监控节点数/字节数；必要时分片提交（牺牲单块原子性，不推荐） |
| 内联规则不一致 | `<32` 内联、root 例外必须与 sp-trie 一致 | 复用同一 `encodeNode` 判定，单一常量 `hashLength` |
| 历史/回滚 | 只保留当前 root | archive 模式作为后续开关；目前不做 |

### 待确认决策

1. 节点/value 落盘是否 **Sealed**？（建议：是，保持 TEE 磁盘机密性）
2. GC 先用 **refcount（A）** 还是先 archive + 保守 GC（B）？（建议：A，B 作兜底）
3. 重放保留窗口 `K`（若启用 journal/保守 GC）。
4. Proof 暴露在 GraphQL 还是独立 HTTP？key 数量/大小上限。
5. 是否需要 archive（历史 root 可查）——影响磁盘与 refcount 策略。

---

## 10. 回滚与灰度

- 所有阶段都不改变 root 算法；升级只需更换二进制。
- 首次启用持久化的节点会做一次 bootstrap（全量重建 + 写节点），CPU/IO 峰值在启动期，可与滚动升级配合。
- 若不满意，可通过前缀版本 `_trie_v1_` 整体废弃并回退到全量重建（代码保留 fallback 路径）。
- 灰度建议：先在测试链验证重启/重放/GC 不变式，再上生产；GC 默认关闭，观察稳定后再开启。

---

## 11. 实施状态（2026-11-30）

| Phase | 状态 | 说明 |
|-------|------|------|
| 0 解码器 + `NodeStore` + `Txn.SetInternal/GetInternal/DeleteInternal` | ✅ 完成 | `pkg/statetrie/decode.go`、`store.go`；`pkg/types/db_txn.go` |
| 1 原子持久化 | ✅ 完成 | `FinalizeBlock`：apply changeset → `Root()` → `persistTrieChanges` 写入区块 txn（节点 + 外部 value，走 `_trie_v1_` 内部前缀，不进状态根）；`Commit` 单批原子提交。Bootstrap：`FinalizeBlock` 检测到「前一 root 不在节点存储」时把创世节点集写入同一区块 txn（幂等、内容寻址） |
| `_appstate` 原子化 | ✅ 完成 | `Commit` 通过区块 txn 写 `_appstate`（`types.TxnSetJson`）后一次性提交；`FinalizeBlock` 末尾保留一次提前写（重放幂等点，且保持既有调用序语义） |
| 每块校验（Substrate 风格） | ✅ 完成 | 每块 `verifyBlockWrites`（写集→Trie）+ `verifyPersistedTrie`（变更节点/根/外部 value 与区块 txn 逐字节比对）；bootstrap 重建 root 必须等于父 `AppState.StateRoot`；启动时“加载的 Trie”与“从合约 KV 全量重建”的 root 必须一致，否则拒绝启动。跨节点一致性由 CometBFT AppHash 保证；不再做 O(state) 周期全量重建 |
| 1 启动加载 + 全量校验 | ✅ 完成 | `NewTeeChain` 优先 `loadTrieFromStore(AppState.StateRoot)` 并校验 `tr.Root()==root`；随后用 `buildConsensusTrie()` 从合约 KV 全量重建并比对 root，不一致拒绝启动。加载/校验失败则回退“全量重建 + bootstrap + 回读校验”。`InitChain` 写 genesis root 并 bootstrap |
| 2 Lazy 加载 | ⏸ 未开始 | 依赖启动加载接线 |
| 3 Refcount + GC | ⏸ 未开始 | 当前为 archive 行为：旧节点只增不删，磁盘随块增长 |
| 4 Proof | ⏸ 未开始 | |

测试：`pkg/statetrie`（编解码向量）、`pkg/types`（tracked writes / internal writes）、`tee-chain`
（scope、增量 vs 重建、`TestFinalizeBlockPersistsTrieNodes`：连续两块后 block-1/block-2 root
均可从 `_trie_v1_` 存储加载且 root 一致，`_appstate` 与区块原子提交）。

⚠️ AppHash 变更：启用后 AppHash = blake2b-256（32B），旧链数据（8B legacy hash）不可续跑，需重新创世（测试环境已具备条件）。

---

## 11. 实施进度

### 已完成（Phase 0 + Phase 1 基础层）

- `pkg/statetrie/decode.go`：`decodeNode` / `decodeCompact`，严格解码（截断、尾随字节、非规范 compact、子节点哈希校验），覆盖全部节点类型。
- `pkg/statetrie/store.go`：`NodeStore`、`ValueHash`、`LoadTrie`、`Collect`、`BeginChangeTracking` / `ChangedNodes` / `EndChangeTracking`。
- `pkg/statetrie/trie.go`：在节点哈希缓存旁增加变更收集（只记录 root 与编码 >= 32B 的节点）。
- `pkg/types/db_txn.go`：`TrieInternalPrefix`、`SetInternal` / `GetInternal` / `DeleteInternal`（加密但不进 `Writes()`）；`recordWrite` 防御性跳过内部前缀。
- `tee-chain/trie_store.go`：`_trie_v1_` 布局、`txnTrieStore`、`buildConsensusTrieFromWithValues`、`bootstrapTrieStore`、`persistTrieChanges`、`loadTrieFromStore`、`trieRootExists`。
- `tee-chain/state_root.go`：`_trie_v1_` 加入 deny 列表；`buildConsensusTrieFrom` 复用带 values 的扫描。
- 测试：`pkg/statetrie/decode_test.go`（编解码往返、严格性、增量持久化）、`tee-chain/trie_store_test.go`（bootstrap/load/persist）、`pkg/types` 内部写测试。

### 已完成（区块接线）

- `tee-chain/consensus.go`：
  - `NewTeeChain` / `InitChain`：启动优先从 `AppState.StateRoot` 加载并校验 Trie，再与合约 KV 全量重建的 root 比对；不一致拒绝启动。加载失败则全量重建 + bootstrap + 回读校验；`InitChain` 写 genesis root。
  - `FinalizeBlock`：`NewTrackedTransaction` → `BeginChangeTracking` → `applyBlockWrites` → `verifyBlockWrites` → `Root()` → `persistTrieChanges` → `verifyPersistedTrie` → 写 `StateRoot`。
  - 失败路径：rollback + `restoreStateTrieAfterBlockFailure`（从已提交状态重建内存 trie）。
- `tee-chain/state_root.go`：新增 `restoreStateTrieAfterBlockFailure`。
- `tee-chain/state_root_finalize_test.go`：取消 Skip，`FinalizeBlock → Commit` 两连块端到端测试通过（每块日志可见 nodes/values 数量）。

验证：`go vet` + `go test ./pkg/statetrie/ ./pkg/types/ ./tee-chain/` 通过。

### 未完成

- **启动加载**（按当前需求暂不做）：`loadTrieFromStore` / `bootstrapTrieStore` 已实现但未接入 `NewTeeChain`；启动仍全量重建，节点存储由区块级增量写入。
- **`_appstate` 原子提交**：仍与区块 txn 分离。
- **GC / refcount**（Phase 3）。
- **Lazy 加载**（Phase 2）。
- **Proof**（Phase 4）。

### 启用注意事项（重要）

启用后 `AppHash` 从兼容期的 legacy 8 字节（`AppState.Hash` fallback）变为 32 字节 trie root。
如果链数据是在 statetrie 禁用期间产生的，CometBFT replay 会因为历史 AppHash 不匹配而失败
（`state.AppHash does not match AppHash after replay`）。因此：

- 测试环境：**重新创世**（推荐，当前环境允许）；
- 或实现按高度切换（activation height），旧高度继续返回 legacy hash，新高度返回 trie root。
