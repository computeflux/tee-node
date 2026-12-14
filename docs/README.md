# TEE Node 文档目录

> 本文档按模块/功能域组织，便于按关注点快速定位。

---

## 目录结构

| 目录 | 内容 |
|------|------|
| [`overview/`](overview/) | 项目总体架构、模块列表、融合方案 |
| [`chain/`](chain/) | 侧链核心（CometBFT ABCI、交易、Relay、Epoch） |
| [`contracts/`](contracts/) | 智能合约系统（存储、安全、WASM 运行时） |
| [`gateway/`](gateway/) | AI API 网关（路由、计费、结算、API Key） |
| [`auth/`](auth/) | Web3Auth 与统一鉴权 |
| [`kimi-testing-progress.md`](kimi-testing-progress.md) | 单元测试与合约审核进度报告 |
| [`plans/`](plans/) | 历史重构与规划文档 |
| [`designs/`](designs/) | 安全与架构设计草案 |
| [`migration/`](migration/) | 数据迁移方案（Web3Auth 认证 + 余额：导出/导入/对账/验收/回滚脚本包） |

---

## 快速索引

### 项目概览
- [`overview/architecture-overview.md`](overview/architecture-overview.md) — 总体架构设计
- [`overview/module-feature-list.md`](overview/module-feature-list.md) — 模块与功能列表
- [`overview/mirgration.md`](overview/mirgration.md) — web3auth + token 融合方案

### 侧链
- [`chain/tee-chain-design.md`](chain/tee-chain-design.md) — 侧链逻辑架构
- [`chain/relay-design.md`](chain/relay-design.md) — 主链→侧链 Relay 同步
- [`chain/tee-tx-retry-design.md`](chain/tee-tx-retry-design.md) — 交易失败重试机制
- [`chain/unified-tx-design.md`](chain/unified-tx-design.md) — 统一交易设计
- [`chain/state-trie-persistence-plan.md`](chain/state-trie-persistence-plan.md) — 状态 Trie 持久化 + GC + Proof 校验实施计划（规划中）
- [`chain/state-key-inventory.md`](chain/state-key-inventory.md) — **系统 State 地图**：全部存储键清单，共识状态（进状态根，多节点同步）vs 节点本地（缓存/会话/队列，不同步）与判定标准

### 合约与 WASM
- [`contracts/contract-storage-design.md`](contracts/contract-storage-design.md) — 合约存储分层设计
- [`contracts/contract-security-analysis.md`](contracts/contract-security-analysis.md) — 合约安全审计
- [`contracts/go-contract-to-wasm-migration.md`](contracts/go-contract-to-wasm-migration.md) — Go 合约→WASM 迁移方案
- [`contracts/wasm-runtime-host-functions.md`](contracts/wasm-runtime-host-functions.md) — WASM Host Functions 完整方案
- [`contracts/minimal-wasm-host-functions.md`](contracts/minimal-wasm-host-functions.md) — WASM Host Functions 实际实现

### AI Gateway
- [`gateway/ai-gateway-design.md`](gateway/ai-gateway-design.md) — Gateway 详细设计
- [`gateway/scheduler-relay-error-handling.md`](gateway/scheduler-relay-error-handling.md) — 调度与转发异常处理指南（错误分类/重试/熔断/流式断连归因/日志速查/故障案例）
- [`gateway/api-key-design.md`](gateway/api-key-design.md) — API Key 设计
- [`gateway/usage-settle-design.md`](gateway/usage-settle-design.md) — 用量上链结算
- [`gateway/usage-store-settle-design.md`](gateway/usage-store-settle-design.md) — 用量存储与结算
- [`gateway/api-history-endpoints.md`](gateway/api-history-endpoints.md) — 历史查询接口
- [`gateway/settlement-dual-storage-design.md`](gateway/settlement-dual-storage-design.md) — 结算双存储设计
- [`gateway/optimizer-usage-risk-analysis.md`](gateway/optimizer-usage-risk-analysis.md) — Optimizer 用量风险分析

- [`encryption-design.md`](encryption-design.md) — **链上加密存储设计（单一事实源）**：DKG 门限加密统一方案——双锚点模型（auth seed 锚创世 / provider key 锚 epoch）、密文结构、DEK LRU 缓存、派生标签规范、安全边界与验收标准

### 认证
- [`auth/unified-auth-design.md`](auth/unified-auth-design.md) — 统一鉴权设计
- [`encryption-design.md`](encryption-design.md) — **链上加密存储设计（单一事实源）**：DKG 门限加密统一方案——双锚点模型（auth seed 锚创世 / provider key 锚 epoch）、密文结构、DEK LRU 缓存、派生标签规范、安全边界与验收标准


### 安全与启动门控（新）
- [`designs/tee-dkg-storage-key/module-feature-design.md`](designs/tee-dkg-storage-key/module-feature-design.md) — TEE + DKG 模块与功能点总设计方案
- [`designs/tee-dkg-storage-key/README.md`](designs/tee-dkg-storage-key/README.md) — TEE + DKG 存储密钥与启动门控总览
- [`designs/tee-dkg-storage-key/threat-model.md`](designs/tee-dkg-storage-key/threat-model.md) — 威胁模型
- [`designs/tee-dkg-storage-key/architecture.md`](designs/tee-dkg-storage-key/architecture.md) — 总体架构
- [`designs/tee-dkg-storage-key/tee-attestation-flow.md`](designs/tee-dkg-storage-key/tee-attestation-flow.md) — TEE 证明与 DKG 入网流程
- [`designs/tee-dkg-storage-key/storage-key-design.md`](designs/tee-dkg-storage-key/storage-key-design.md) — 存储加密密钥设计
- [`designs/tee-dkg-storage-key/startup-gating.md`](designs/tee-dkg-storage-key/startup-gating.md) — 区块链启动门控
- [`designs/tee-dkg-storage-key/network-decoupling.md`](designs/tee-dkg-storage-key/network-decoupling.md) — DKG 与区块链网络解耦
- [`designs/tee-dkg-storage-key/dkg-bootstrap-network.md`](designs/tee-dkg-storage-key/dkg-bootstrap-network.md) — DKG 引导网络与节点发现
- [`designs/tee-dkg-storage-key/security-analysis.md`](designs/tee-dkg-storage-key/security-analysis.md) — 安全性分析
- [`designs/tee-dkg-storage-key/api-changes.md`](designs/tee-dkg-storage-key/api-changes.md) — API 与接口变更
- [`designs/tee-dkg-storage-key/migration-plan.md`](designs/tee-dkg-storage-key/migration-plan.md) — 迁移与实施计划
- [`designs/tee-dkg-storage-key/block-replay-at-startup.md`](designs/tee-dkg-storage-key/block-replay-at-startup.md) — 启动时区块重放问题调研
- [`designs/tee-dkg-storage-key/per-node-key-correction.md`](designs/tee-dkg-storage-key/per-node-key-correction.md) — 每节点独立存储密钥设计修正

### 规划（历史）
- [`plans/model-refactor-plan.md`](plans/model-refactor-plan.md) — Model 重构计划
- [`plans/query-refactor-plan.md`](plans/query-refactor-plan.md) — Query 重构计划

### 数据迁移
- [`migration/web3auth-balance-migration/README.md`](migration/web3auth-balance-migration/README.md) — Web3Auth + 余额迁移方案（策略/流程/映射/对账/风险）
- [`migration/web3auth-balance-migration/ROLLBACK.md`](migration/web3auth-balance-migration/ROLLBACK.md) — 回滚手册（检查点 + 演练记录）
