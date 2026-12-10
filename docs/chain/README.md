# 侧链（Tee Chain）

本目录包含侧链核心（CometBFT ABCI）相关的设计文档。

| 文档 | 说明 |
|------|------|
| [`tee-chain-design.md`](tee-chain-design.md) | 侧链逻辑架构图（初始化、秘密上传/解密、DKG、交易处理、代理重加密） |
| [`relay-design.md`](relay-design.md) | 主链→侧链 Relay 同步架构（信任 RPC + nonce 防重放） |
| [`tee-tx-retry-design.md`](tee-tx-retry-design.md) | 交易失败重试机制设计 |
| [`unified-tx-design.md`](unified-tx-design.md) | 统一交易格式与生命周期设计 |
| [`state-trie-persistence-plan.md`](state-trie-persistence-plan.md) | 状态 Trie 持久化 + 节点 GC + Proof 校验实施计划（规划中） |
| [`state-key-inventory.md`](state-key-inventory.md) | 存储键清单：共识状态（进状态根，多节点同步）vs 节点本地（缓存/会话/队列，不同步）与判定标准 |
