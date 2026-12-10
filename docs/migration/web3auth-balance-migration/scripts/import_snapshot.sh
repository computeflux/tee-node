#!/usr/bin/env bash
# import_snapshot.sh — 把快照导入新库（含 project_id / app id / client key 字段映射）。
#
# 步骤：
#   1. 校验快照 SHA256SUMS（防篡改/截断）；
#   2. （可选）解密归档：--from-archive <RUN_ID>.tar.gz.gpg + MIGRATION_PASSPHRASE_FILE；
#   3. 按 migration.manifest.json + mapping.json 生成导入 SQL（全部 INSERT ... ODKU 自赋值，
#      绝不覆盖新库已有行）；
#   4. 灌入新库（--defaults-extra-file 凭据文件，命令行无密码）；
#   5. 冲突检测（灌入成功之后跑——import.log 由灌入产生，顺序颠倒 = 永远查不到数据）：
#      汇总 mysql 回显的 affected rows，主键冲突行（ODKU no-op 跳过）可见；
#      manifest 中 require_reconcile 的数据集（balances/refresh_tokens/token_blacklist）
#      有冲突行 = 非零退出，强制人工裁决（见 ROLLBACK.md §2）；
#   6. 写迁移审计（migration_audit，phase=import）。
#
# 安全红线：
#   * --mapping 无默认值：显式传的 mapping 文件必须存在；未传 = 不做映射并醒目 WARN
#     （真实 mapping 进 secrets，仓库只留 example；migrate_core.validate_mapping 校验结构，
#     key 必须命中 manifest 声明的 rewrite_columns，写错即报错、绝不静默不生效）；
#   * 全程 umask 077：import.sql/import.log（含 PII）与解密出的快照目录只有 owner 可访问；
#     --from-archive 解密后对快照目录 chmod 700 + 递归 go-rwx；
#   * 凭据文件（宿主临时文件 + 容器内 /tmp/mig.cnf）由 EXIT trap 统一清理。
#
# 用法（仓库根）：
#   bash apps/tee-node/docs/migration/web3auth-balance-migration/scripts/import_snapshot.sh \
#     --snapshot-dir apps/tee-node/cache/migration/R-20261112-0300 \
#     [--mapping /secrets/mapping.R-20261112-0300.json] \   # 生产必传（无默认值；演练显式传 example 路径）
#     [--dry-run]   # 只生成 SQL 到 <snapshot-dir>/import.sql，不连库
set -euo pipefail

SELF_DIR="$(cd "$(dirname "$0")" && pwd)"
DOC_DIR="$(dirname "$SELF_DIR")"
# 仓库根：scripts → <pkg> → migration → docs → tee-node → apps → 仓库根（上六级）
REPO_ROOT="$(cd "$DOC_DIR/../../../../.." && pwd)"
MANIFEST="$DOC_DIR/migration.manifest.json"
COMPOSE_FILE="$REPO_ROOT/deploy/docker-compose.yml"

env_val() {
  [ -f "$REPO_ROOT/.env" ] && \
    grep -E "^[[:space:]]*$1=" "$REPO_ROOT/.env" | tail -n1 | cut -d= -f2- || true
}

SNAPSHOT_DIR=""
MAPPING=""            # 无默认值：生产迁移必须显式 --mapping（防静默使用示例文件，见下）
DRY_RUN=0
ARCHIVE=""
while [ $# -gt 0 ]; do
  case "$1" in
    --snapshot-dir) SNAPSHOT_DIR="$2"; shift 2 ;;
    --from-archive) ARCHIVE="$2"; shift 2 ;;
    --mapping) MAPPING="$2"; shift 2 ;;
    --dry-run) DRY_RUN=1; shift ;;
    *) echo "import_snapshot: unknown arg $1" >&2; exit 2 ;;
  esac
done
[ -n "$SNAPSHOT_DIR" ] || { echo "import_snapshot: 需要 --snapshot-dir" >&2; exit 2; }
case "$SNAPSHOT_DIR" in /*) : ;; *) SNAPSHOT_DIR="$REPO_ROOT/$SNAPSHOT_DIR" ;; esac

# ---- mapping 校验（红线：真实 mapping 不进 git，仓库里只有 example）----
# 危险默认曾是指向 mapping.example.json：生产忘传 --mapping 时静默用示例（只含一条占位
# 地址），users.idp_subject / wallet_addr 等环境相关字段全部保留旧值入库，而 SHA256SUMS、
# 行数对账、抽样比对全部 PASS（抽样比的是 mapping 后的快照 vs 新库，两侧一致），只有用户
# 实际登录才暴露。现在：显式传的 mapping 必须存在；缺省不加载任何 mapping（= 不改写）并打
# 醒目 WARN；要用示例必须显式传路径。
if [ -n "$MAPPING" ]; then
  case "$MAPPING" in /*) : ;; *) MAPPING="$REPO_ROOT/$MAPPING" ;; esac
  [ -f "$MAPPING" ] || { echo "import_snapshot: FAIL: --mapping 文件不存在: $MAPPING" >&2; exit 2; }
else
  echo "[import] WARN: 未传 --mapping —— 本次导入不做任何字段映射（idp_subject/wallet_addr" >&2
  echo "         等环境相关字段将原样写入新库）。生产迁移请显式传 --mapping <secrets 中的真实 mapping>；" >&2
  echo "         演练/单测可用 $DOC_DIR/mapping.example.json（显式传路径）。" >&2
fi

# 本脚本落盘的一切（import.sql / import.log / 解密出的快照目录）都含 PII：umask 077，
# 明文只允许 owner 可读（与 export 侧「快照目录 0700 + 归档 600」同基线，README §7 R6）。
umask 077

# ---- 可选解密（gpg symmetric；口令文件 0600）----
if [ -n "$ARCHIVE" ]; then
  PASS_FILE="${MIGRATION_PASSPHRASE_FILE:-}"
  [ -n "$PASS_FILE" ] && [ -f "$PASS_FILE" ] || { echo "import_snapshot: --from-archive 需要 MIGRATION_PASSPHRASE_FILE" >&2; exit 1; }
  case "$ARCHIVE" in /*) : ;; *) ARCHIVE="$REPO_ROOT/$ARCHIVE" ;; esac
  mkdir -p "$(dirname "$SNAPSHOT_DIR")"
  gpg --batch --quiet --decrypt --passphrase-file "$PASS_FILE" "$ARCHIVE" \
    | tar -xzf - -C "$(dirname "$SNAPSHOT_DIR")"
  # tar 恢复的是归档内记录的模式（历史归档可能 644）：解密后递归收紧到仅 owner 可访问
  chmod 700 "$SNAPSHOT_DIR" && chmod -R go-rwx "$SNAPSHOT_DIR"
  echo "[import] decrypted $(basename "$ARCHIVE") -> $SNAPSHOT_DIR（权限已递归收紧 go-rwx）"
fi

# ---- 校验和 ----
( cd "$SNAPSHOT_DIR/raw" && sha256sum -c "$SNAPSHOT_DIR/SHA256SUMS" ) \
  || { echo "[import] FAIL: 快照校验和不匹配（SHA256SUMS）" >&2; exit 1; }
echo "[import] SHA256SUMS ok"

# ---- 生成导入 SQL（幂等 ODKU + 字段映射）----
IMPORT_SQL_ARGS=(--manifest "$MANIFEST" --snapshot-dir "$SNAPSHOT_DIR/raw")
[ -n "$MAPPING" ] && IMPORT_SQL_ARGS+=(--mapping "$MAPPING")
python3 "$SELF_DIR/migrate_core.py" import-sql "${IMPORT_SQL_ARGS[@]}" > "$SNAPSHOT_DIR/import.sql"
echo "[import] import.sql generated (mapping: ${MAPPING:+$(basename "$MAPPING")}${MAPPING:-<无，未做映射>})"

if [ "$DRY_RUN" = 1 ]; then
  echo "[import] dry-run: SQL at $SNAPSHOT_DIR/import.sql ($(grep -c '^INSERT' "$SNAPSHOT_DIR/import.sql") INSERTs)"
  exit 0
fi

# ---- 凭据文件（新库；MIG_NEW_MYSQL_DEFAULTS_FILE 优先，否则根 .env MYSQL_*）----
DEFAULTS_FILE="${MIG_NEW_MYSQL_DEFAULTS_FILE:-}"
CLEAN_DEFAULTS=0
if [ -z "$DEFAULTS_FILE" ]; then
  DEFAULTS_FILE="$(mktemp)"; CLEAN_DEFAULTS=1; chmod 600 "$DEFAULTS_FILE"
  {
    echo "[client]"
    echo "user=$(env_val MYSQL_USER)"
    echo "password=$(env_val MYSQL_PASSWORD)"
    echo "host=127.0.0.1"
    echo "port=3306"
    echo "database=${MYSQL_DATABASE:-$(env_val MYSQL_DATABASE)}"
  } > "$DEFAULTS_FILE"
fi
# 宿主临时凭据文件 + **容器内** /tmp/mig.cnf 一起清理（与 export 侧同基线，R15）：cp 进容器后
# 它一直留在容器文件系统，任何后续 exec 都能读到明文口令。EXIT trap 覆盖成功/失败/信号全部
# 退出路径；容器侧删除失败（容器已停等）只告警不掩盖主流程退出码。
cleanup() {
  [ "$CLEAN_DEFAULTS" = 1 ] && rm -f "$DEFAULTS_FILE" || true
  docker compose -f "$COMPOSE_FILE" exec -T mysql rm -f /tmp/mig.cnf >/dev/null 2>&1 \
    || echo "[import] WARN: 容器内 /tmp/mig.cnf 清理失败（容器已停？），请人工确认: docker compose -f $COMPOSE_FILE exec mysql rm -f /tmp/mig.cnf" >&2
}
trap cleanup EXIT

docker compose -f "$COMPOSE_FILE" cp "$DEFAULTS_FILE" mysql:/tmp/mig.cnf

IMPORT_LOG="$SNAPSHOT_DIR/import.log"
# ---- 灌入（服务端单事务：全部成功才 COMMIT，否则一律回滚）----
# ⚠️ mysql CLI 逐条执行语句；仅靠 `SET SESSION autocommit=0` 时，客户端在**每条语句后
# 自行 commit**，START TRANSACTION 形同虚设——第 N 条失败时前 N-1 条已落库。因此必须显式
# `SET SESSION autocommit=0`（走 --init-command，会话级生效）+ 显式 `START TRANSACTION ... COMMIT`：
# 单事务内 mysql CLI 不再逐条提交，全部语句成功才 COMMIT，任何一条失败即整批回滚。
# ⚠️ 前导 / = 只匹配本仓库根（apps/tee-node）下的顶层 cache/，即脚本默认产物根。写成 cache/
# 会连带忽略任意层级名为 cache 的目录（子项目里有构建期 cache/ 目录），让该进仓库的文件
# 莫名进不了 git。运维显式把 SNAPSHOT_DIR 指到别处时，按下面的目录特征匹配（* 不跨 /，
# 所以固定文件名要逐段写全）：raw/ = 明文数据集 JSONL；import.sql / import.log / audit_*.sql
# = 导入语句、mysql 回显与审计 INSERT（全含 PII 或环境敏感信息）。
# 失败分支再补一次显式 ROLLBACK（连接已断时为空操作，双保险）。
IMPORT_SQL="$SNAPSHOT_DIR/import.sql"
if docker compose -f "$COMPOSE_FILE" exec -T mysql \
     mysql --defaults-extra-file=/tmp/mig.cnf --default-character-set=utf8mb4 \
         --init-command="SET SESSION autocommit=0" \
     < <(printf 'START TRANSACTION;\n'; cat "$IMPORT_SQL"; printf '\nCOMMIT;\n') \
     > "$IMPORT_LOG" 2>&1; then
  echo "[import] rows loaded into new db (single transaction committed)"
else
  docker compose -f "$COMPOSE_FILE" exec -T mysql \
    mysql --defaults-extra-file=/tmp/mig.cnf --batch \
    -e "SET SESSION autocommit=0; ROLLBACK;" >/dev/null 2>&1 || true
  echo "[import] FAIL: 导入失败（单事务未 COMMIT，InnoDB 已回滚未提交事务；" >&2
  echo "         如曾出现部分 COMMIT，按 ROLLBACK.md §2 清理已写入行。详情见 $IMPORT_LOG）" >&2
  exit 1
fi

# ---- 冲突检测（require_reconcile 数据集硬失败；**必须在灌入成功之后**）----
# 导入语句是 INSERT ... ON DUPLICATE KEY UPDATE <pk>=<pk>：行不存在 → 插入（affected=行数），
# 主键冲突 → no-op 自赋值（affected=0，绝不覆盖新库已有行）。汇总 import.log 里每条语句的
# "Query OK, N rows affected"，N < 该语句批内行数 = 有冲突行被跳过。对 manifest 中
# require_reconcile=true 的数据集（余额/黑名单/会话——冲突即数据安全事故），存在冲突即
# 非零退出；其余数据集冲突仅告警。含义见 ROLLBACK.md §2（余额冲突=资损风险 R11）。
CONFLICT_PY="$SNAPSHOT_DIR/.import_conflict_check.py"
cat > "$CONFLICT_PY" <<'PYEOF'
import json, os, re, sys
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(sys.argv[1])), "scripts"))
from migrate_core import load_manifest

manifest_p, sql_p, log_p = sys.argv[1:4]
manifest = load_manifest(manifest_p)
text = open(sql_p, encoding="utf-8").read()
# 每条语句：INSERT INTO `table` (...) VALUES\n(...),(...)\nON DUPLICATE KEY UPDATE ...;
# 值内换行已被 sql_literal 转义为字面 \n，故行首 "(" 恒等于一条新记录。
stmts = []
for m in re.finditer(r"INSERT INTO `([^`]+)` \([^)]*\) VALUES\n(.*?)\nON DUPLICATE KEY UPDATE", text, re.S):
    table, values = m.group(1), m.group(2)
    # re.M 下 ^ 已匹配字符串开头，首行 "(..." 同样命中——不可再 +1（会把每批多算一行）
    nrows = len(re.findall(r"^\(", values, re.M))
    stmts.append((table, nrows))
log = open(log_p, encoding="utf-8").read() if os.path.exists(log_p) else ""
affected = [int(x) for x in re.findall(r"Query OK, (\d+) rows? affected", log)]
if len(affected) != len(stmts):
    print(json.dumps({"checked": False,
                      "reason": f"import.log 的 Query OK 行数({len(affected)}) != 语句数({len(stmts)})"}))
    raise SystemExit(0)
by_table = {d["table"]: d for d in manifest["datasets"]}
conflicts, hard = [], []
for (table, nrows), ok in zip(stmts, affected):
    if ok < nrows:
        item = {"table": table, "expected": nrows, "inserted": ok, "skipped": nrows - ok}
        conflicts.append(item)
        if by_table.get(table, {}).get("require_reconcile"):
            hard.append(item)
print(json.dumps({"checked": True, "conflicts": conflicts, "hard": hard}, ensure_ascii=False))
PYEOF
python3 "$CONFLICT_PY" "$MANIFEST" "$SNAPSHOT_DIR/import.sql" "$IMPORT_LOG" > "$SNAPSHOT_DIR/.conflict_check.json" \
  || echo "[import] WARN: 冲突检测脚本执行失败（import.sql/import.log 缺失或格式异常？）——以 verify [4] 逐行对账为准" >&2
CONFLICT_CHECK="$(cat "$SNAPSHOT_DIR/.conflict_check.json")"
rm -f "$CONFLICT_PY" "$SNAPSHOT_DIR/.conflict_check.json"
HARD_CONFLICTS="$(python3 -c 'import json,sys; r=json.loads(sys.argv[1]); print(len(r.get("hard",[])) if r.get("checked") else -1)' "$CONFLICT_CHECK")"
TOTAL_CONFLICTS="$(python3 -c 'import json,sys; r=json.loads(sys.argv[1]); print(len(r.get("conflicts",[])) if r.get("checked") else 0)' "$CONFLICT_CHECK")"
if [ "$HARD_CONFLICTS" = "-1" ]; then
  echo "[import] WARN: 冲突检测不可用（$(python3 -c 'import json,sys; print(json.loads(sys.argv[1]).get("reason"))' "$CONFLICT_CHECK")）——以 verify [4] 逐行对账为准" >&2
elif [ "$HARD_CONFLICTS" != "0" ]; then
  echo "[import] FAIL: require_reconcile 数据集存在主键冲突行被跳过（未覆盖新库已有值）:" >&2
  echo "         $CONFLICT_CHECK" >&2
  echo "         含义:新库这些 key 已存在且值与快照不同（余额被跳过=资损风险 R11；黑名单/会话" >&2
  echo "         缺行=token 复活风险 R1）。人工裁决后重跑，或按 ROLLBACK.md §2 处理。" >&2
  exit 1
elif [ "$TOTAL_CONFLICTS" != "0" ]; then
  echo "[import] WARN: 非强制对账数据集存在主键冲突行被跳过: $CONFLICT_CHECK" >&2
else
  echo "[import] conflict check: no primary-key conflicts"
fi

# ---- 审计留痕 ----
RUN_ID="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["run_id"])' "$SNAPSHOT_DIR/snapshot.meta.json")"
python3 "$SELF_DIR/migrate_core.py" audit-sql --run-id "$RUN_ID" --phase import \
  --detail "{\"mapping\":\"$(basename "$MAPPING")\"}" > "$SNAPSHOT_DIR/audit_import.sql"
if docker compose -f "$COMPOSE_FILE" exec -T mysql \
     mysql --defaults-extra-file=/tmp/mig.cnf --batch < "$SNAPSHOT_DIR/audit_import.sql" 2>/dev/null; then
  echo "[import] audit row -> migration_audit"
else
  echo "[import] WARN: migration_audit 不可写（表未建？）" >&2
fi

echo "[import] done: $SNAPSHOT_DIR（import.sql/import.log 含 PII，umask 077；验收后按 README §7 清理）"
