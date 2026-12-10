# Web3Auth 与余额数据迁移方案

> 工作项：wi-1796008658-c5b5 · 把现有 Web3Auth（认证/用户体系，`apps/auth` 服务 + `apps/web3auth` SDK 后端）与余额数据（c2c 积分账本 + 链上押注）迁移到新环境（新实例/新链/新数据库）。
> 适用场景：新 MySQL 实例、新链（chainId 变更）、新部署环境（如独立集群/灰度集群）。

## 1. 迁移范围盘点

| 数据集 | 表 / 存储 | 内容 | 迁移策略 |
|---|---|---|---|
| users | `auth_users` | 统一身份主数据（ULID id、idp/idp_subject、email、wallet_addr） | 全量迁移（主键保序，id 不变） |
| user_roles | `auth_user_roles` | 用户-角色分配 | 全量迁移 |
| roles / permissions / role_permissions | `auth_roles` / `auth_permissions` / `auth_role_permissions` | RBAC 定义 | 全量迁移 |
| sessions | `auth_refresh_tokens` | 不透明 refresh token（多会话/轮换） | **只迁未吊销且未过期**；过期会话新环境强制重登 |
| token_blacklist | `auth_token_blacklist` | access token jti 黑名单 | **必须原样带走**（否则旧 access token 在新环境复活） |
| verifier / client 配置 | JWT RS256 私钥（`AUTH_JWT_PRIVATE_KEY_PATH`，文件不落库）+ OAuth client id/secret（.env）+ SDK `clientId` | issuer/audience/kid/client key | **不导数据，走字段映射 + 密钥重发**（见 §4） |
| 私钥分片（Shard） | tee-node TEE 内密钥派生（web3auth SDK 嵌入式钱包链路）；`auth_users.wallet_addr` 仅是派生地址 | **私钥永不出 TEE、永不落库** | 不迁移私钥本体；新链场景由 tee-node 侧独立做密钥重置/重派生流程（本方案只迁地址映射与余额） |
| balances | `c2c_balances`（镜像表，源 = c2c KV `mbal/ebal/bbal/comm`） | merchant / escrow / buyer / commission 四类余额 | 全量迁移 + 三方对账（§5） |
| tx_logs | `c2c_points_ledger`（镜像表，源 = c2c KV ledger） | 积分流水（amount + balance_after） | 全量迁移，用于余额重放对账 |
| audit | `auth_audit_logs`（近段） | 登录/授权审计 | 只读导出合并，只增不删 |

数据集与谓词全部定义在 [`migration.manifest.json`](migration.manifest.json)；export/import/verify 三个脚本共用该清单，避免漂移。

## 2. 迁移策略：三选一（按停机容忍度）

| 策略 | 窗口 | 做法 | 适用 |
|---|---|---|---|
| A. 停机窗口（**默认推荐**） | 15–30 min 停写 | 停写 → export → import → verify → 切流 → 放量 | 内部 board/auth 流量低峰可停 |
| B. 双写窗口 | 0 停机 | 新库上线后双写（旧库为准）→ 追平 → 对账 → 切读 → 停旧写 | c2c 撮合不可停时；需要业务侧双写开关（本期未实现，走 A） |
| C. 灰度切流 | 0 停机 | import + verify 后按 5%→50%→100% 灰度放量（复用 S1 灰度状态机），每档跑对账，恶化回滚 | 大版本/新链上线 |

**新链（chainId 变更）附加步骤**：escrow 押注量无法直接搬——先在旧链全部 release/withdraw 回 merchant 可用余额，再 import，再由链上抓取任务把新链接收地址的余额写入 `chain.json` 参与对账。

## 3. 执行流程（策略 A）

```bash
cd /repo   # 仓库根
# 0) 建迁移审计表（一次性）
cp apps/tee-node/docs/migration/web3auth-balance-migration/sql/migration_audit.sql apps/core/hacks/sql/
bash apps/core/hacks/bootstrap.sh

# 1) 导出快照（TSV→JSONL + SHA256SUMS + gpg AES256 加密归档）
MIGRATION_PASSPHRASE_FILE=/secrets/mig.pass \
  bash apps/tee-node/docs/migration/web3auth-balance-migration/scripts/export_snapshot.sh --run-id R-$(date +%Y%m%d)-01

# 2) 导入新库（校验和复验 → 幂等 ODKU + mapping → 单事务灌入 → 冲突检测）
#    --mapping 无默认值：生产必须显式传 secrets 里的真实 mapping（忘传 = 不做映射，醒目 WARN）
bash apps/tee-node/docs/migration/web3auth-balance-migration/scripts/import_snapshot.sh \
  --snapshot-dir apps/tee-node/cache/migration/R-<...>-01 \
  --mapping /secrets/mapping.R-<...>-01.json

# 3) 余额三方对账（旧库 vs 链上 vs 新库，要求 ZERO-DIFF）
python3 apps/tee-node/docs/migration/web3auth-balance-migration/scripts/migrate_balances.py \
  --old <old_bal.jsonl> --new <new_bal.jsonl> --ledger <ledger.jsonl> \
  --chain <chain.json> --users <users.jsonl> --out reconcile.json

# 4) 迁移后验收（校验和/总数/抽样/对账/登录冒烟/审计留痕，全 PASS 才放量）
bash apps/tee-node/docs/migration/web3auth-balance-migration/scripts/verify_migration.sh \
  --snapshot-dir apps/tee-node/cache/migration/R-<...>-01 --sample 5 \
  --auth-base-url http://127.0.0.1:8008 \
  --old-bal <old_bal.jsonl> --new-bal <new_bal.jsonl> \
  --ledger <ledger.jsonl> --chain <chain.json> --users <users.jsonl>
```

## 4. 字段映射（project_id / app id / client key 变更处理）

- **机制**：manifest 中数据集声明 `rewrite_columns`；`mapping.json` 按 `<dataset>.<column> → {旧值: 新值}`（value 是**扁平**旧→新字典，不要再套一层）精确改写；import 时应用，且 load 后经 `validate_mapping` 校验——key 必须命中某数据集已声明的 `rewrite_columns`，写错数据集/列名（如 `balances.balance`）或多套一层结构会**直接报错**，绝不静默不生效。示例见 [`mapping.example.json`](mapping.example.json)。
- **无默认 mapping**：`import_snapshot.sh` 不再默认指向 example——忘传 `--mapping` 时不加载任何映射并打醒目 WARN（历史缺陷：默认 example 会让生产迁移静默保留旧环境 idp_subject/wallet_addr，且全部验收项 PASS，只有用户登录才暴露）。演练/单测要用的话显式传 example 路径。
- **典型映射项**：
  - `users.idp_subject` / `users.wallet_addr`：新 OAuth app（新 client id 下 subject 会变）或新链重派生地址时，按旧→新映射改写；
  - OAuth client id/secret、`clientId`（SDK requestOTP/verifyOTP 透传字段）：**不进数据库**，属于 `.env`（`AUTH_GOOGLE_CLIENT_ID` 等）+ IdP 控制台回调登记，切换新环境时更新 .env 并重启 auth 服务即可；
  - `AUTH_ISSUER` / `AUTH_AUDIENCE` / JWT kid：新环境换密钥文件（0600，首次启动自动生成）+ 双公钥并存期由 JWKS 按 kid 取，老 token 在 TTL（15 min）内自然过期。
- **验收必须用同一份 mapping**：`verify_migration.sh --mapping <同一份文件>` 会先跑 `migrate_core.py snapshot-view` 把旧快照按导入同款规则改写成「期望视图」，再抽样与新库逐字段比（[3]）。历史缺陷：[3] 直接拿旧快照原值和新库比，凡做了映射的行（`users.wallet_addr` 加了 `eip155:1:` 前缀、`idp_subject` 换了 issuer 前缀）全部假失败。两侧同源（同一个 `rewrite_row`），mapping 写错会被 [3] 判成 FAIL 而不是静默通过。
- **红线**：真实 mapping（含生产 client key 对应关系）放 secrets 管理，**不提交 git**；仓库里只留 example。

## 5. 余额对账口径（migrate_balances.py）

- 行引用 = `<scope>:<owner_id>`（scope ∈ merchant/escrow/buyer/commission，与 c2c KV `mbal/ebal/bbal/comm` 一一对应）。
- **逐条比对**：旧库 balance vs 新库 balance（不等 → `balance_mismatch`；单边缺行 → `missing_in_old/new`）。
- **流水重放**：`Σ ledger.amount` 按 actor 聚合，进报告 `ledger_delta` 列供逐行复核。
- **链上比对**：merchant/escrow 行经 `users.wallet_addr` 关联链上余额（地址小写归一），链上总额进 `totals.chain`；链上 ≠ 台账时逐行显示 `chain=` 列，由人工裁决（新链场景见 §2）。
- **零差异判定**：`rows_checked > 0` 且 `diff_count == 0`（exit 0）。空快照（rows_checked=0）**不是**零差异：export 对关键数据集（含 balances）导出 0 行直接非零退出；verify [4] 对 `require_reconcile` 数据集按 manifest 的 `reconcile_mode` 强制对账、不允许 SKIP——balances 走 `balance`（「快照 vs 新库」逐行余额比对，新库侧自动实时导出），refresh_tokens / token_blacklist 走 `key_subset`（「快照主键集合 ⊆ 新库主键集合」上界校验）。导入语句是 `INSERT ... ON DUPLICATE KEY UPDATE <首主键>=<首主键>`：冲突行 no-op 跳过、不覆盖新库已有值，这在 [2] 的行数对账里不可见（新库行数不减），只能逐行/逐 key 比对。import 侧同步用 affected rows 汇总冲突：require_reconcile 数据集有冲突行 = import 直接非零退出。验收标准要求测试环境跑通且零差异，用例如 [`tests/test_migrate_core.py`](tests/test_migrate_core.py) `test_migrate_balances_cli_zero_diff`。
  空快照判失败的三层拦阻：export 关键数据集 0 行 → 非零退出；`migrate_balances.py` / `reconcile`
  在 `rows_checked == 0` 时打 `RESULT: EMPTY` 并非零退出（两侧都空时 `diff_count` 恒为 0，只认
  `diff_count` 会给出 ZERO-DIFF 假 PASS）；`key_subset` 对空快照目录直接 FAIL（0 个 key 会退化成
  平凡 PASS）。

## 6. 回滚

见 [`ROLLBACK.md`](ROLLBACK.md)：分阶段检查点（export 后 / import 后 / 切流后），每阶段动作、验证与留痕要求。

## 7. 安全要求落实

| 要求 | 落实 |
|---|---|
| 快照加密存储 | export 收尾 `tar + gpg --symmetric --cipher-algo AES256` → `apps/tee-node/cache/migration/<RUN_ID>.tar.gz.gpg`（归档 chmod 600）；**归档生成后删除明文快照目录**（默认只留加密归档；排障需明文时显式 `--no-encrypt`，且快照目录全程 `chmod 700`）；import 用 `--from-archive` 解密恢复 |
| 密钥不落明文 | DB 凭据走 `--defaults-extra-file`（0600 临时文件）；**export/import/verify 都在 EXIT trap 里同时删宿主临时文件与容器内 `/tmp/mig.cnf`**（覆盖成功/失败/信号全部退出路径；容器侧删除失败会告警提示人工确认——此前只删宿主侧，明文口令永久残留在容器文件系统）；gpg 口令走 `MIGRATION_PASSPHRASE_FILE`（0600 文件，`--passphrase-file`，不进命令行/进程参数）；JWT 私钥只在 `AUTH_JWT_PRIVATE_KEY_PATH`（0600 文件） |
| gitignore 收口 | **两个仓库各写一份**（`.gitignore` = 主仓库、`apps/tee-node/.gitignore` = 子仓库；子仓库的 `.gitignore` 不参与主仓库的匹配，主仓库的 `git add -A` 只看主仓库的规则）：产物根 `/cache/`（前导 / = 只匹配各自仓库根下的顶层 `cache/`，即 `export_snapshot.sh` 的默认产物根 `apps/tee-node/cache/migration/`；写成 `cache/` 会连带忽略任意层级名为 cache 的目录，让该进仓库的文件进不去）、按目录特征兜底 `**/migration/**/raw/` + `**/migration/**/import.sql` + `**/migration/**/import.log` + `**/migration/**/audit_*.sql`（运维显式把 `SNAPSHOT_DIR` 指到别处时仍挡住 PII 明文；`*` 不跨 `/`，固定文件名逐段写全）、`*.tar.gz.gpg`（归档）、`**/mapping*.json` + `!**/mapping.example.json`（真实 mapping 物理上进不了 git，只有 example 白名单放行）、`**/*passphrase*`（口令文件）；配合脚本红线（口令只走 0600 文件、mapping 生产版进 secrets）双保险 |
| 全程审计日志 | `migration_audit` 表（[`sql/migration_audit.sql`](sql/migration_audit.sql)，只增不删）：export/import/verify/rollback/cutover 每阶段一行 + 快照目录内 `audit_*.sql` 双份留痕；verify 第 [6] 项检查审计记录数 |
| 完整性 | SHA256SUMS（export 生成、import/verify 复验；export 加密归档在删明文前做**解密回读 + SHA256SUMS 复验**，round-trip 不过即保留明文并硬失败——防止留下「存在但不可解」的归档）；导入全部 `INSERT ... ON DUPLICATE KEY UPDATE <首主键>=<首主键>`（幂等、冲突行 no-op、绝不覆盖新库已有行，affected rows 可检测冲突）；导出侧 mysql 只用 `--batch`（**不加 `--raw`**：`--batch` 对值内 TAB/CR/NUL/Ctrl-Z/换行做反斜杠转义，一行一记录、NULL=`\N`；`--raw` 会关闭这层转义导致含换行的文本列拆行硬失败）；**导入侧与导出侧用同一套转义文法**（`\t \b \n \r \0 \Z \\ ' "`）：`tsv_to_rows` 在导出时把转义序列**还原成真实字符**（JSONL 存源值本身），`_sqlval` 再把真实值编成字面量——两侧同文法才**往返恒等**。历史缺陷：导出侧不还原、导入侧把反斜杠加倍 → 含 TAB/换行/反斜杠的列（detail JSON、name、avatar）被静默双重转义改写，SHA256SUMS/行数/抽样全 PASS 只有业务读数据才暴露。契约用例如 `test_roundtrip_batch_export_to_import_sql` |
| 事务原子性 | 导入是**服务端单事务**：`--init-command="SET SESSION autocommit=0"` + 显式 `START TRANSACTION ... COMMIT`（脚本在 import.sql 前后注入）。⚠️ mysql CLI 逐条执行语句、每条后自行 commit，单靠 autocommit=0 达不到全成全败；进入单事务后它不再逐条提交，全部语句成功才 COMMIT，任何一条失败整批回滚，失败分支再显式 `ROLLBACK` 双保险，进程中途被杀由 InnoDB 的连接断开回滚兜底。**不要设「会话完成类型」系统变量**：MySQL 8.0 已移除它（ERROR 1193 Unknown system variable），MariaDB 只接受 NO_CHAIN/CHAIN/RELEASE（设成 ROLLBACK 非法 → `--init-command` 解析失败 → 每次导入都起不来） |
| 谓词参数防注入 | `render_where()` 只接受 DATETIME 字面量（`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$`），拒绝空值 / 未替换占位符 / 含引号自由文本；`plan` 的 `--cutoff`、`--audit_since` 必填；export 对关键数据集（users / refresh_tokens / token_blacklist / balances）导出 0 行**直接非零退出**（verify [2] 是「新库 ≥ 快照行数」，0 行永远 PASS，拦不住静默空导出；确知为空的场景显式 `MIG_ALLOW_EMPTY_CRITICAL=1` 降级为告警） |

## 8. 文件清单

```
apps/tee-node/docs/migration/web3auth-balance-migration/
├── README.md                     # 本文件：总览/策略/流程/映射/对账口径
├── ROLLBACK.md                   # 回滚步骤与检查点（含演练记录模板）
├── migration.manifest.json       # 数据集清单（export/import/verify 共用）
├── mapping.example.json          # 字段映射示例：<dataset>.<column> → {旧值: 新值}（生产版进 secrets，勿进 git；import 无默认值，须显式 --mapping）
├── sql/migration_audit.sql       # 迁移审计表 DDL（拷入 apps/core/hacks/sql/ 后 bootstrap）
├── scripts/
│   ├── migrate_core.py           # 核心引擎（清单/导出 SQL/TSV 转换/导入 SQL+映射/三方对账/审计 SQL）
│   ├── migrate_balances.py       # 余额对账入口（reconcile 薄包装，验收脚本）
│   ├── export_snapshot.sh        # 旧库导出（JSONL + SHA256SUMS + gpg 加密 + 审计）
│   ├── import_snapshot.sh        # 新库导入（校验和 + mapping 校验 + 幂等 ODKU 单事务 + 冲突检测 + 审计）
│   └── verify_migration.sh       # 迁移后验收（6 项检查，全 PASS 才放量）
└── tests/
    ├── test_migrate_core.py      # pytest 33 例（清单/导出时钟检查/凭据容器侧清理/导入幂等+冲突检测/映射校验/key_subset/对账/审计/verify 强制对账）
    └── fixtures/                 # 测试夹具（balances.tsv / ledger / chain / users）
```

## 9. 风险清单

| # | 风险 | 影响 | 缓解 |
|---|---|---|---|
| R1 | access token 黑名单漏迁 | 已登出 token 在新环境复活（15 min 窗口） | manifest 强制带 `token_blacklist`（`require_reconcile` + `reconcile_mode=key_subset`）；verify [4] 逐 jti 上界校验（[2] 行数下界判定检不出被新库自身行掩盖的漏迁） |
| R2 | refresh token 全量带走 | 旧设备会话无限续期，密钥轮换失效 | 只迁未吊销+未过期；切流后强制全端重登（可 `RevokeAll`） |
| R3 | JWT 私钥直接复制新环境 | 新旧环境 token 互认，无法隔离吊销 | 新环境新密钥 + JWKS 双 kid 并存过渡（§4） |
| R4 | 链上 escrow 与新链余额时序差 | 对账出现瞬时 diff | cutoff 冻结窗口内导出；链上抓取与 import 同窗口；verify [4] 要求 ZERO-DIFF |
| R5 | 主键冲突行被跳过（脏数据撞车） | 新库保留已有行，冲突不可见 | 导入用 ODKU 自赋值 no-op（不覆盖）+ import 侧 affected-rows 冲突汇总（require_reconcile 数据集冲突=import 非零退出）+ verify [2] 总数对账 + [3] 抽样明细核对（CONCAT_WS 四字段全 COALESCE，防社交登录无 email 误报）兜底 |
| R6 | 快照文件泄露 | PII（email/地址）外泄 | 快照目录 0700 + gpg AES256 归档（600）+ **归档后删除明文目录** + SHA256SUMS + 口令文件 0600 + 审计留痕 |
| R7 | 迁移中途失败留半成品新库 | 新库数据不一致 | import 服务端单事务（`autocommit=0` + 显式 `START TRANSACTION ... COMMIT`，失败显式 ROLLBACK）+ ROLLBACK.md §2 |
| R8 | c2c KV → MySQL 镜像表未同步 | balances/ledger 导出为空 | manifest notes 标注；上线前由 deployctl/巡检任务生成镜像快照（README §1） |
| R9 | cutoff/audit_since 传空或含引号 | 谓词被破坏（注入）或 `> ''` 静默导出 0 行且验收拦不住 | `render_where` 严格 DATETIME 校验 + plan 参数必填 + export 关键数据集空结果**硬失败**（§7） |
| R10 | `--batch --raw` 组合关闭转义 | 值内换行/制表符拆行 → 字段数不匹配，导出在任意行硬失败且无表/列线索 | export 只用 `--batch`（保留 \t/\n/\r/\0/\x1a 转义，NULL=\N），并加导出后控制字符防御校验 |
| R11 | 主键冲突行被跳过（余额撞车） | 新库余额保留旧值，行数对账恒 PASS 检不出 | manifest `balances.require_reconcile=true` + `reconcile_mode=balance`；verify [4] 强制「快照 vs 新库」逐行余额对账（新库侧自动实时导出），失败即 FAIL，不允许 SKIP；import 侧 affected-rows 汇总到 balances 冲突即非零退出 |
| R12 | token_blacklist / refresh_tokens 漏迁 | 已登出/已吊销 token 在新环境复活（R1 同源） | manifest `require_reconcile=true` + `reconcile_mode=key_subset`；verify [4] 强制「快照主键集合 ⊆ 新库主键集合」上界校验（[2] 的下界行数判定会被新库自身多出的行掩盖，检不出漏迁） |
| R13 | cutoff 时区与 DB 会话时区不一致 | DATETIME 谓词窗口整体偏移（如 UTC vs UTC+8 差 8h），黑名单/会话少带或多带 | export 启动时对 `SELECT @@session.time_zone, NOW()` 做时钟比对，偏移 >120s 硬失败；显式传 `--cutoff`（以 DB NOW() 为基准的冻结切点）视为运维显式决定放行 |
| R14 | 加密归档「存在但不可解」（tar/gpg 管道上游失败、口令不符、归档写坏） | 明文目录已被删除 → 迁移数据不可恢复 | export 删明文前对归档做解密回读 + SHA256SUMS 逐文件复验（pipefail 生效），不过即保留明文、非零退出 |
| R15 | 凭据文件残留（宿主 mktemp 临时文件 / 容器内 /tmp/mig.cnf） | 口令以明文留在宿主 /tmp 或容器文件系统，任何 exec 可读 | **export/import/verify 三脚本**统一 EXIT trap：宿主临时文件与容器内 /tmp/mig.cnf 一并删除（覆盖成功/失败/信号全部退出路径；容器侧删除失败告警提示人工确认；verify 离线验收未投递时同样只告警） |
| R16 | import 落盘文件（import.sql/import.log/解密快照）权限过宽 | PII 明文对同机其他用户可读 | import_snapshot.sh 全程 `umask 077`；`--from-archive` 解密后对快照目录 `chmod 700` + 递归 `go-rwx`（tar 恢复的是归档内记录的模式，历史归档可能 644） |
| R17 | 导出→导入转义链两侧文法不一致（导出不还原、导入把反斜杠加倍） | 含 TAB/换行/CR/NUL/Ctrl-Z/反斜杠的列被静默双重转义改写；SHA256SUMS、行数对账、抽样比对全 PASS，只有业务读出脏数据才暴露 | `tsv_to_rows` 按 mysql 转义文法逐字符**解码**（JSONL 存源值），`_sqlval` 用同一套文法**编码**；`test_roundtrip_batch_export_to_import_sql` 断言逐字符往返恒等（§7「完整性」） |
| R18 | 时钟检查解析取错行（`mysql --batch` 未加 `-N`，首行是列名表头） | 默认路径（不传 `--cutoff`）导出必失败：`db_now="NOW()"` → `strptime` ValueError；或列数校验通过却拿到表头，检查形同虚设 | 显式取第 2 行做数据行，且「空输出 / 只有表头 / 列数异常」一律拒绝导出；单测喂**完整** `--batch` 输出（含表头）覆盖三种形态（`test_export_clock_check_gates_cutoff_skew`） |
| R19 | 快照产物落在 `.gitignore` 覆盖不到的目录（子仓库规则不参与主仓库匹配；无分隔符的 `cache/` 又会连带忽略任意层级 cache 目录） | 含 PII 的明文凭 `git add -A` 提交进仓库，或构建期 cache 目录里的文件莫名进不了 git | 产物根收口到脚本所在子仓库根下（`apps/tee-node/cache/migration/`）；主仓库与子仓库各写一份规则，固定文件名逐段写全（`*` 不跨 `/`）；`SNAPSHOT_DIR` 显式覆盖时按 `**/migration/**/raw/` 等目录特征兜底（§7「gitignore 收口」） |
| R20 | 验收抽样拿旧快照原值比新库（映射后的字段必然不等） | 凡做了 mapping 的行全部假失败，运维只能关掉 [3] 或改数据迁就校验 | verify [3] 的期望值来自 `snapshot-view`（快照 + **同一份** mapping，与导入共用 `rewrite_row`）；`--mapping` 与 import 传同一文件（§4「验收必须用同一份 mapping」） |
