# Web3Auth 与统一鉴权

本目录包含身份认证和鉴权相关的设计文档。

| 文档 | 说明 |
|------|------|
| [`unified-auth-design.md`](unified-auth-design.md) | 统一鉴权设计方案（REST + GraphQL 统一为 API Key） |
| [`auth-seed-management-plan.md`](auth-seed-management-plan.md) | Auth 密钥改造方案（合并稿）：DKG 门限密封 seed（核心已实施）+ 密钥职责拆分 JWTSecret → KeyWrapSecret（规划中） |

迁移类文档在 [`../migration/web3auth-balance-migration/`](../migration/web3auth-balance-migration/)（Web3Auth 用户/会话 + 余额数据迁移：导出/导入/三方对账/验收/回滚 + 全程审计留痕）。