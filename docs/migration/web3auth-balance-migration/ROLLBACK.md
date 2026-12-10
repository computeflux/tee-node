# ROLLBACK — Web3Auth + 余额迁移回滚手册

> 原则：**旧环境在新环境验收全 PASS 并稳定运行 24h 之前，绝不退役**。每个阶段有明确检查点；
> 回滚动作全部写 `migration_audit`（phase=rollback）留痕。导入使用幂等
> `INSERT ... ON DUPLICATE KEY UPDATE <首主键>=<首主键>`（冲突行 no-op 跳过、绝不覆盖新库
> 已有行；affected rows 汇总出冲突数，require_reconcile 数据集有冲突 = import 非零退出）+
> `START TRANSACTION ... COMMIT`（会话级 `SET SESSION autocommit=0` + 显式事务，单事务内 mysql
> CLI 不再逐条提交，全部语句成功才 COMMIT，任何一条失败整批回滚；失败分支再显式 ROLLBACK
> 双保险，进程中途被杀由 InnoDB 的连接断开回滚兜底）。⚠️ **不要设「会话完成类型」系统变量**：MySQL
> 8.0 已移除该变量（ERROR 1193），MariaDB 只接受 NO_CHAIN/CHAIN/RELEASE（`ROLLBACK` 非法 →
> `--init-command` 解析失败 → 导入一步都起不来）。旧库全程只读（export 用 SELECT），
> **旧库数据不可能被迁移流程破坏** ——
> 回滚的重心是「流量与会话」，不是「数据恢复」。

## 1. 阶段与检查点

```
[C0 停写] → [C1 export] → [C2 import] → [C3 verify] → [C4 切流] → [C5 放量+24h]
```

| 检查点 | 判定通过的条件 | 通过后新增的不可逆度 |
|---|---|---|
| C0 | 业务停写开关生效；`migration_audit` 有 cutover(pre) 记录 | 无（可无损取消） |
| C1 | export exit 0（判定依据即退出码：关键数据集 users/refresh_tokens/token_blacklist/balances 任一导出 0 行时 export **非零退出**，除非显式 `MIG_ALLOW_EMPTY_CRITICAL=1` 放行）；SHA256SUMS/snapshot.meta.json 生成；行数符合预期；加密归档模式下明文目录已删除、只剩 `<RUN_ID>.tar.gz.gpg`（600） | 无（旧库只读） |
| C2 | import exit 0；服务端单事务 COMMIT（`autocommit=0` + 显式 `START TRANSACTION ... COMMIT`，见文档开头「原则」）；audit import 行落库 | 新库被写入（旧库不受影响） |
| C3 | verify_migration.sh **ALL PASS**（含 ZERO-DIFF + 登录冒烟 + 审计 ≥2 行） | 无（尚未切流） |
| C4 | 切流后 15 min（= access token TTL）内无 P0/P1 告警 | 用户已在新环境产生新会话 |
| C5 | 24h 稳定 + 每日对账零差异 | 新环境出现增量数据（回滚需回补，见 §4） |

## 2. C1–C3 回滚（切流前）——「取消迁移」

代价最低路径；旧环境从未被写，直接恢复业务开关即可。

1. 恢复业务写开关（C0 的反操作），旧环境照常服务；
2. 新库清理（可选，保留现场便于排障时**先不清**）。⚠️ 若 import 的冲突检测报出
   require_reconcile 数据集（balances / refresh_tokens / token_blacklist）存在被跳过的冲突行
   （新库这些 key 已有值且与快照不同），**必须先人工裁决**（逐 key 比对 `snapshot.meta.json`
   清单与新库现值：以新库为准 = 从清理清单剔除；以快照为准 = 显式 UPDATE），再执行下面的
   DELETE——余额类冲突直接删行有资损风险（R11），黑名单/会话类冲突漏裁决有 token 复活风险（R1）：
   ```sql
   -- 只删本 run 导入的行（按 migration_audit.detail 里记录的 run_id 关联快照主键清单逐个删）：
   -- DELETE FROM auth_users WHERE id IN (<snapshot raw/users.jsonl 的 id 清单>);
   -- 依此类推。注意 auth_audit_logs / migration_audit 只增不删，永远不清。
   ```
3. 留痕：`python3 scripts/migrate_core.py audit-sql --run-id <RUN> --phase rollback --detail '{"stage":"pre-cutover"}'` 灌入 `migration_audit`；
4. 排障结论写入 `apps/tee-node/cache/migration/<RUN>/rollback_note.md`。

## 3. C4 回滚（切流后 24h 内）——「切回旧环境」

1. **切流开关切回旧环境**（nginx/DNS/灰度档位，复用 S1 灰度回滚同一开关面）；
2. **吊销新环境会话**：新环境 auth 服务执行全量吊销（防双活双登）：
   - `auth_refresh_tokens`：`UPDATE ... SET revoked_at=NOW() WHERE revoked_at IS NULL;`
   - access token 靠 ≤15 min TTL 自然过期（期间黑名单由旧环境继续兜住）；
3. **密钥隔离确认**：若新环境用了新 JWT 私钥，旧环境 JWKS 无需变更（本就不认新 kid）；若复制了旧私钥（反例 R3），立即在新环境删除该密钥文件；
4. **余额冻结**：新环境产生的余额变动（切流窗口内的 topup/purchase）逐条从新库 `c2c_points_ledger` 导出，人工审核后在旧环境用同 ref_type/ref_id 幂等重放（ledger 有幂等键约束）；
5. verify_migration.sh 反向跑一遍（old↔new 参数互换），diff 报告归档；
6. 留痕：`audit-sql --phase rollback --detail '{"stage":"post-cutover","revoked":true}'`。

## 4. C5 之后（>24h）——「数据回迁」

新环境已有成规模增量，**不回滚流量，做增量回迁**：把回迁当作一次反向迁移（新→旧），
复用同一套 export/import/verify 脚本（manifest 与 mapping 反向配置）。触发条件、审批与
灰度推进沿用 S1 红线：人工审批放行，24h 超时过期，无默认通过。

## 5. 回滚演练记录（模板 + 首次演练）

> 每次演练/真实回滚都追加一节：日期、阶段、执行人、结果、证据路径。

### DRILL-000（模板）
- 日期 / 执行人：
- 演练阶段：C1→C2→C3（不切流）
- 步骤执行情况：export ✅ / import ✅ / verify ✅ / rollback-audit ✅
- 证据：`apps/tee-node/cache/migration/<RUN>/`（SHA256SUMS、reconcile_report.json、audit_*.sql）+ `migration_audit` 表 run_id 查询结果
- 结论与用时：

### DRILL-001（2026-11-12，脚本级演练 = CI 单测）
- 执行人：evolve 流水线（coder agent）
- 演练范围：三方对账零差异路径（`test_migrate_balances_cli_zero_diff`，exit 0 + ZERO-DIFF）、
  差异检出路径（balance_mismatch / missing_in_new，`test_reconcile_detects_*`）、
  导入幂等（`INSERT ... ON DUPLICATE KEY UPDATE <首主键>=<首主键>` 自赋值 no-op + 单事务 SQL
  形态断言，`test_import_sql_idempotent_no_overwrite_and_maps_fields` /
  `test_import_sql_balances_noop_key_is_scope`）、key_subset 上界校验
  （`test_key_subset_check` + `test_manifest_reconcile_modes`）、mapping 结构校验（`test_validate_mapping_accepts_example_and_rejects_bad_shapes`）、
  verify [4] 对 require_reconcile 数据集不允许 SKIP（`test_verify_migration_mandatory_reconcile_no_silent_skip`）、
  import 侧 affected-rows 冲突检测（`test_import_conflict_check_detects_hard_conflicts`：
  require_reconcile 数据集冲突 → hard 非空即 import 硬失败；普通数据集冲突仅告警；日志对不上
  → 降级 WARN 不猜数）、export cutoff↔DB NOW() 时钟检查（`test_export_clock_check_gates_cutoff_skew`：
  偏移 >120s 拒绝导出，显式 --cutoff 放行，只有表头/输出畸形（无法验证）拒绝导出）、导出→导入**转义往返恒等**（`test_roundtrip_batch_export_to_import_sql`：TAB/换行/CR/NUL/Ctrl-Z/反斜杠/引号逐字符还原；`test_sqlval_literal_backslash_n_is_not_null`：字面 `\N` 不被误判成 NULL）、空快照不是零差异（`test_reconcile_empty_snapshot_is_not_zero_diff`）、verify [3] 期望值与导入同源（同一份 mapping，`test_verify_sample_expects_mapped_values`）、原子性只走显式事务（`test_import_atomicity_uses_explicit_transaction`）、凭据文件宿主+容器双侧 EXIT trap 清理（export/import/**verify** 三脚本，`test_all_scripts_clean_container_credentials`）、空数据集逃生阀 MIG_ALLOW_EMPTY_CRITICAL 的 export 传递（`test_export_exports_allow_empty_critical_escape_hatch`）、审计 SQL 生成（`test_audit_sql_generation`）。
- 执行：`cd apps/tee-node/docs/migration/web3auth-balance-migration && python3 -m pytest tests -q` → **37 passed**（含本轮 6 条评审意见的回归用例）。
- 结论：脚本层回滚/对账路径可用。**上线前必须在测试环境按 DRILL-000 模板跑一次全链路演练
  （export→import→verify→rollback-audit，含一次故意注入差异验证 verify exit 1），并把证据归档。**
