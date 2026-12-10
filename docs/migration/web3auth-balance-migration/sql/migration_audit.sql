-- Web3Auth + 余额迁移审计表（apps/tee-node/docs/migration/web3auth-balance-migration/README.md §7）。
-- 迁移全程审计留痕：export / import / verify / rollback / cutover 每个阶段每个数据集一行。
-- 与 audit_logs 同红线：只增不删（无删除 API；清理仅靠未来分区化，本轮不做）。
-- 安装：cp 本文件到 apps/core/hacks/sql/ 后 bash apps/core/hacks/bootstrap.sh；
--       或手工（凭据走 0600 凭据文件——**绝不用 -p<pwd>**：命令行口令会出现在 ps 进程参数里，同机可见）：
--         cd deploy && docker compose cp /secrets/db.cnf mysql:/tmp/db.cnf \
--           && docker compose exec -T mysql mysql --defaults-extra-file=/tmp/db.cnf workflow < /tmp/migration_audit.sql \
--           && docker compose exec -T mysql rm -f /tmp/db.cnf
--       （本机简化版：mysql --defaults-extra-file=/secrets/db.cnf workflow < 本文件；或交互式 mysql -uworkflow -p）
CREATE TABLE IF NOT EXISTS migration_audit (
  id BIGINT AUTO_INCREMENT PRIMARY KEY,
  run_id VARCHAR(64) NOT NULL,                     -- R-<ts>，一次迁移一个 run_id
  phase VARCHAR(32) NOT NULL,                      -- export | import | verify | rollback | cutover
  dataset VARCHAR(64) NOT NULL DEFAULT '',         -- 数据集名（migration.manifest.json）
  rows_affected BIGINT NOT NULL DEFAULT 0,
  actor VARCHAR(64) NOT NULL DEFAULT 'migration',  -- 执行人/脚本
  detail JSON,                                     -- 细节（cutoff / mapping / 报告路径）
  created_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  KEY idx_migration_audit_run (run_id, phase)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
