#!/usr/bin/env bash
# verify_migration.sh — 迁移后验收（总数对账 + 抽样明细 + 登录冒烟 + 余额对账）。
#
# 检查项（任一 FAIL → 退出码 1；全 PASS → 0）：
#   [1] 快照校验和复验（SHA256SUMS）
#   [2] 总数对账：新库各数据集行数 >= 快照行数（幂等导入跳过冲突行，允许新库更多）
#   [3] 抽样明细核对：随机抽 N 个 user_id，比对「快照经 mapping 改写后的期望视图」vs 新库的
#       idp/email/wallet_addr/status（--mapping 与 import 用同一份文件；未传则用快照原值）
#   [4] 强制对账：manifest 中 require_reconcile 的数据集逐个按 reconcile_mode 比对——
#       balance = migrate_balances.py 三方逐行对账（要求 ZERO-DIFF）；key_subset =
#       「快照主键集合 ⊆ 新库主键集合」上界校验（migrate_core.py key-subset）。
#       新库侧实时导出；连不上库 = FAIL，不允许 SKIP。
#   [5] 登录冒烟：对抽样用户跑 auth 服务 /gql requestOTP（HTTP 200 + success=true 即通过）；
#       AUTH_BASE_URL 未设置则 SKIP（纯离线验收模式）
#   [6] 迁移审计留痕：migration_audit 里本 run_id 的记录数 >= 2（export + import）
#
# 用法（仓库根）：
#   bash apps/tee-node/docs/migration/web3auth-balance-migration/scripts/verify_migration.sh \
#     --snapshot-dir apps/tee-node/cache/migration/R-20261112-0300 [--sample 5] \
#     [--auth-base-url http://127.0.0.1:8008] [--old-bal f.jsonl --new-bal f.jsonl \
#      --ledger f.jsonl --chain f.json --users f.jsonl] [--mapping mapping.json]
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
SAMPLE=5
AUTH_BASE_URL="${AUTH_BASE_URL:-}"
OLD_BAL=""; NEW_BAL=""; LEDGER=""; CHAIN=""; USERS=""; MAPPING=""   # MAPPING 与 import 用同一份文件
while [ $# -gt 0 ]; do
  case "$1" in
    --snapshot-dir) SNAPSHOT_DIR="$2"; shift 2 ;;
    --sample) SAMPLE="$2"; shift 2 ;;
    --auth-base-url) AUTH_BASE_URL="$2"; shift 2 ;;
    --old-bal) OLD_BAL="$2"; shift 2 ;;
    --new-bal) NEW_BAL="$2"; shift 2 ;;
    --ledger) LEDGER="$2"; shift 2 ;;
    --chain) CHAIN="$2"; shift 2 ;;
    --users) USERS="$2"; shift 2 ;;
    --mapping) MAPPING="$2"; shift 2 ;;
    *) echo "verify_migration: unknown arg $1" >&2; exit 2 ;;
  esac
done
[ -n "$SNAPSHOT_DIR" ] || { echo "verify_migration: 需要 --snapshot-dir" >&2; exit 2; }
case "$SNAPSHOT_DIR" in /*) : ;; *) SNAPSHOT_DIR="$REPO_ROOT/$SNAPSHOT_DIR" ;; esac
if [ -n "$MAPPING" ]; then        # mapping 与 import 用同一份文件（相对路径同口径按仓库根解析）
  case "$MAPPING" in /*) : ;; *) MAPPING="$REPO_ROOT/$MAPPING" ;; esac
  [ -f "$MAPPING" ] || { echo "verify_migration: FAIL: --mapping 文件不存在: $MAPPING" >&2; exit 2; }
fi

FAILS=0
pass() { echo "PASS  $1"; }
fail() { echo "FAIL  $1" >&2; FAILS=$((FAILS + 1)); }
skip() { echo "SKIP  $1"; }

# ---- 凭据文件（新库）----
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
# 宿主临时凭据文件 + **容器内** /tmp/mig.cnf 一起清理（与 export/import 同构，R15）：cp 进容器后
# 它一直留在容器文件系统，任何后续 exec 都能读到明文口令。EXIT trap 覆盖成功/失败/信号全部退出
# 路径；离线验收（mysql 未运行、未投递）时容器侧删除失败只告警、不掩盖主流程退出码。
cleanup() {
  [ "$CLEAN_DEFAULTS" = 1 ] && rm -f "$DEFAULTS_FILE" || true
  docker compose -f "$COMPOSE_FILE" exec -T mysql rm -f /tmp/mig.cnf >/dev/null 2>&1 \
    || echo "[verify] WARN: 容器内 /tmp/mig.cnf 清理失败（容器已停/离线验收？），请人工确认: docker compose -f $COMPOSE_FILE exec mysql rm -f /tmp/mig.cnf" >&2
}
trap cleanup EXIT
# 离线验收（不连库）时跳过容器投递；连库检查会因缺文件而 FAIL，属预期。
if docker compose -f "$COMPOSE_FILE" ps -q mysql 2>/dev/null | grep -q .; then
  docker compose -f "$COMPOSE_FILE" cp "$DEFAULTS_FILE" mysql:/tmp/mig.cnf
fi

# ---- [1] 校验和 ----
if ( cd "$SNAPSHOT_DIR/raw" && sha256sum -c --quiet "$SNAPSHOT_DIR/SHA256SUMS" ) 2>/dev/null; then
  pass "[1] snapshot SHA256SUMS"
else
  fail "[1] snapshot SHA256SUMS"
fi

# ---- [2] 总数对账（新库行数 >= 快照行数）----
while IFS=$'\t' read -r dataset table snap_rows; do
  [ -n "$dataset" ] || continue
  live="$(docker compose -f "$COMPOSE_FILE" exec -T mysql \
    mysql --defaults-extra-file=/tmp/mig.cnf -N -B -e "SELECT COUNT(*) FROM \`$table\`" 2>/dev/null || echo -1)"
  if [ "$live" -ge "$snap_rows" ] 2>/dev/null; then
    pass "[2] $dataset: new_db=$live snapshot=$snap_rows"
  else
    fail "[2] $dataset: new_db=$live snapshot=$snap_rows"
  fi
done < <(python3 -c '
import json, sys, os
raw = sys.argv[1]
for d in json.load(open(sys.argv[2], encoding="utf-8"))["datasets"]:
    p = os.path.join(raw, d["name"] + ".jsonl")
    n = sum(1 for line in open(p, encoding="utf-8") if line.strip()) if os.path.exists(p) else 0
    print(d["name"], d["table"], n, sep="\t")
' "$SNAPSHOT_DIR/raw" "$MANIFEST")

# ---- [3] 抽样明细核对 ----
# 期望值来源 = 「快照 + 同一份 mapping」的视图（migrate_core.py snapshot-view，与 import 内部
# 走同一条 rewrite_row 路径）→ SNAP_VIEW。导入会按 mapping 重写 users.rewrite_columns
# （idp_subject / wallet_addr），新库里落的是映射后的取值；拿旧快照原值直接和新库比，凡做了
# 映射的行都会假失败。未传 --mapping 时视图 = 快照原值（与 import 未做映射时同口径）。
SNAP_VIEW="$SNAPSHOT_DIR/verify_users_mapped.jsonl"
if ! python3 "$SELF_DIR/migrate_core.py" snapshot-view --manifest "$MANIFEST" \
       --dataset users --snapshot "$SNAPSHOT_DIR/raw/users.jsonl" \
       ${MAPPING:+--mapping "$MAPPING"} --out "$SNAP_VIEW" >/dev/null; then
  fail "[3] 生成抽样期望视图失败（snapshot-view）——mapping 文件不合法？快照缺 users.jsonl？"
  SNAP_VIEW=""
fi
SAMPLE_FILE="$SNAPSHOT_DIR/verify_sample.json"
python3 - "${SNAP_VIEW:-$SNAPSHOT_DIR/raw/users.jsonl}" "$SAMPLE" "$SAMPLE_FILE" <<'PYEOF'
import json, random, sys
src, n, out = sys.argv[1], int(sys.argv[2]), sys.argv[3]
rows = [json.loads(l) for l in open(src, encoding="utf-8") if l.strip()]
random.seed(20261112)  # 固定种子：抽样可复现（验收留痕）
sample = random.sample(rows, min(n, len(rows)))
json.dump(sample, open(out, "w", encoding="utf-8"), ensure_ascii=False)
PYEOF
if [ ! -s "$SAMPLE_FILE" ]; then
  skip "[3] sample check (users.jsonl empty)"
else
  SAMPLE_FAIL=0
  while read -r uid; do
    live="$(docker compose -f "$COMPOSE_FILE" exec -T mysql \
      mysql --defaults-extra-file=/tmp/mig.cnf -N -B --raw -e \
      "SELECT CONCAT_WS('|',COALESCE(idp,''),COALESCE(email,''),COALESCE(wallet_addr,''),COALESCE(CAST(status AS CHAR),'')) FROM \`auth_users\` WHERE id='$uid'" 2>/dev/null || true)"
    want="$(python3 -c '
import json, sys
for r in json.load(open(sys.argv[1], encoding="utf-8")):
    if r["id"] == sys.argv[2]:
        print("|".join([r["idp"], r.get("email") or "", r.get("wallet_addr") or "", str(r["status"])]))
' "$SAMPLE_FILE" "$uid")"
    if [ "$live" = "$want" ]; then
      echo "      sample $uid ok"
    else
      fail "[3] sample $uid: db='$live' snapshot='$want'"
      SAMPLE_FAIL=1
    fi
  done < <(python3 -c 'import json,sys; [print(r["id"]) for r in json.load(open(sys.argv[1], encoding="utf-8"))]' "$SAMPLE_FILE")
  [ "$SAMPLE_FAIL" = 0 ] && pass "[3] sample detail check ($(python3 -c 'import json,sys; print(len(json.load(open(sys.argv[1]))))' "$SAMPLE_FILE") rows)"
fi

# ---- [4] 强制对账（零差异；数据集与比对方式全部来自 manifest，不在 shell 硬编码）----
# require_reconcile=true 的数据集逐个按 reconcile_mode 比对：
#   balance    —— 「快照 vs 新库」逐行余额三方对账（migrate_balances.py）；
#   key_subset —— 「快照主键集合 ⊆ 新库主键集合」上界校验（migrate_core.py key-subset）。
# 新库侧数据一律实时导出（mysql --batch → tsv2jsonl，SQL/列序由 manifest 生成）。
# 背景：导入用 INSERT ... ON DUPLICATE KEY UPDATE <pk>=<pk>（冲突行不覆盖新库已有值）；
# [2] 的行数对账是下界判定（新库多出的行掩盖快照少带的行），只有逐行/逐 key 比对才检得出
# 漏迁——token_blacklist 漏一行 = 已登出 token 复活（R1）。未来新增 require_reconcile 的
# 数据集自动进入本循环；reconcile_mode 缺失/未知时直接 FAIL，绝不静默降级为无校验。
REQ_JSON="$SNAPSHOT_DIR/verify_reconcile_plan.json"
cat > "$SNAPSHOT_DIR/.verify_reconcile_plan.py" <<'PYEOF'
import json, os, sys
from datetime import datetime, timezone
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(sys.argv[1])), "scripts"))
from migrate_core import export_sql, load_manifest
manifest = load_manifest(sys.argv[1])
plan_p = sys.argv[3]  # 同一次迁移的导出 plan：cutoff 以冻结切点为准，不掺当前时间
if os.path.exists(plan_p):
    plan_doc = json.load(open(plan_p, encoding="utf-8"))
    names = [d["name"] for d in plan_doc["datasets"]]
    sql_by_name = {n: sql for n, sql in zip(names, plan_doc["export"])}
else:
    now = datetime.now(timezone.utc).strftime("%Y-%m-%d %H:%M:%S")
    sqls = export_sql(manifest, {"cutoff": now, "audit_since": "1970-01-01 00:00:00"})
    sql_by_name = {d["name"]: sql for d, sql in zip(manifest["datasets"], sqls)}
plan = [{"name": d["name"], "mode": d.get("reconcile_mode"), "key_columns": d["key_columns"],
         "sql": sql_by_name[d["name"]]} for d in manifest["datasets"] if d.get("require_reconcile")]
json.dump(plan, open(sys.argv[2], "w", encoding="utf-8"), ensure_ascii=False)
PYEOF
python3 "$SNAPSHOT_DIR/.verify_reconcile_plan.py" "$MANIFEST" "$REQ_JSON" "$SNAPSHOT_DIR/export.plan.json"
rm -f "$SNAPSHOT_DIR/.verify_reconcile_plan.py"

while IFS=$'\t' read -r ds mode keycols sql; do
  [ -n "$ds" ] || continue
  LIVE_JSONL="$SNAPSHOT_DIR/verify_live_${ds}.jsonl"
  LIVE_TSV="$SNAPSHOT_DIR/verify_live_${ds}.tsv"
  SNAP_JSONL="$SNAPSHOT_DIR/raw/${ds}.jsonl"
  # 新库侧数据：优先实时导出（mysql --batch → tsv2jsonl）；显式离线文件（balance 模式的
  # --old-bal/--new-bal）允许无库验收——此时 key_subset 仍强制连库（token 类漏迁不允许离线放行）
  LIVE_OK=0
  if docker compose -f "$COMPOSE_FILE" exec -T mysql \
       mysql --defaults-extra-file=/tmp/mig.cnf --batch --default-character-set=utf8mb4 \
       -e "$sql" > "$LIVE_TSV" 2>/dev/null \
     && python3 "$SELF_DIR/migrate_core.py" tsv2jsonl --tsv "$LIVE_TSV" --out "$LIVE_JSONL" >/dev/null 2>&1; then
    LIVE_OK=1
  fi
  rm -f "$LIVE_TSV"
  if [ "$LIVE_OK" = 0 ] && [ "$mode" = balance ] && [ -n "$OLD_BAL" ] && [ -n "$NEW_BAL" ]; then
    echo "      [4] $ds (balance): 离线模式（--old-bal/--new-bal），跳过新库实时导出"
  elif [ "$LIVE_OK" = 0 ]; then
    fail "[4] $ds (${mode:-<no-mode>}): 新库实时导出失败（连不上新库？凭据文件未投递？）——强制对账不允许 SKIP"
    continue
  fi
  case "$mode" in
    balance)
      # balance 模式支持显式 --old-bal/--new-bal 覆盖（离线三方对账喂自定义快照）：
      # 显式传齐两侧时跳过新库实时导出（纯离线验收），未传齐仍强制实时导出、连不上即 FAIL
      if [ -n "$OLD_BAL" ] && [ -n "$NEW_BAL" ]; then
        OLD_BAL_RESOLVED="$OLD_BAL"; NEW_BAL_RESOLVED="$NEW_BAL"
      else
        [ -s "$LIVE_JSONL" ] || { fail "[4] $ds (balance): 未传齐 --old-bal/--new-bal 且新库实时导出失败——强制对账不允许 SKIP"; continue; }
        OLD_BAL_RESOLVED="${OLD_BAL:-$SNAP_JSONL}"; NEW_BAL_RESOLVED="$LIVE_JSONL"
      fi
      if python3 "$SELF_DIR/migrate_balances.py" --old "$OLD_BAL_RESOLVED" \
           --new "$NEW_BAL_RESOLVED" \
           ${LEDGER:+--ledger "$LEDGER"} ${CHAIN:+--chain "$CHAIN"} ${USERS:+--users "$USERS"} \
           --out "$SNAPSHOT_DIR/reconcile_report.json" > "$SNAPSHOT_DIR/reconcile_report.txt"; then
        pass "[4] $ds (balance): ZERO-DIFF"
      else
        fail "[4] $ds (balance): diffs (see $SNAPSHOT_DIR/reconcile_report.txt)"
      fi
      ;;
    key_subset)
      if [ ! -f "$SNAP_JSONL" ]; then
        fail "[4] $ds (key_subset): 快照 $SNAP_JSONL 不存在——无法做主键集合上界校验（0 个 key 会退化成平凡 PASS，空快照必须走 export 侧 MIG_ALLOW_EMPTY_CRITICAL 显式放行）"
      elif python3 "$SELF_DIR/migrate_core.py" key-subset --snapshot "$SNAP_JSONL" \
             --live "$LIVE_JSONL" --key-columns "$keycols" \
             > "$SNAPSHOT_DIR/key_subset_${ds}.json"; then
        pass "[4] $ds (key_subset): 快照主键集合为新库主键集合的子集（明细见 $SNAPSHOT_DIR/key_subset_${ds}.json）"
      else
        fail "[4] $ds (key_subset): 快照主键集合有 key 不在新库（漏迁，R1）——见 $SNAPSHOT_DIR/key_subset_${ds}.json"
      fi
      ;;
    *)
      fail "[4] $ds: manifest 未定义 reconcile_mode=${mode:-<空>}——强制对账不允许静默降级"
      ;;
  esac
done < <(python3 -c 'import json,sys; [print(p["name"], p["mode"] or "", ",".join(p["key_columns"]), p["sql"], sep="\t") for p in json.load(open(sys.argv[1], encoding="utf-8"))]' "$REQ_JSON")

# ---- [5] 登录冒烟（auth /gql requestOTP）----
if [ -n "$AUTH_BASE_URL" ] && [ -s "$SAMPLE_FILE" ]; then
  SMOKE_OK=1
  EMAIL="$(python3 -c 'import json,sys; rs=[r for r in json.load(open(sys.argv[1],encoding="utf-8")) if r.get("idp")=="email" and r.get("email")]; print(rs[0]["email"] if rs else "")' "$SAMPLE_FILE")"
  if [ -n "$EMAIL" ]; then
    BODY="$(python3 -c 'import json,sys; print(json.dumps({"query":"mutation($email:String!,$clientId:String!){requestOTP(email:$email,clientId:$clientId){success error}}","variables":{"email":sys.argv[1],"clientId":"migration-smoke"}}))' "$EMAIL")"
    RESP="$(curl -fsS -m 10 -X POST -H 'Content-Type: application/json' -d "$BODY" "$AUTH_BASE_URL/gql" 2>/dev/null || true)"
    if echo "$RESP" | grep -q '"success":true'; then
      pass "[5] login smoke: requestOTP($EMAIL)"
    else
      fail "[5] login smoke: requestOTP($EMAIL) resp=$RESP"
      SMOKE_OK=0
    fi
  else
    skip "[5] login smoke (抽样里无 email 用户)"
  fi
else
  skip "[5] login smoke (未设 --auth-base-url)"
fi

# ---- [6] 迁移审计留痕 ----
RUN_ID="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["run_id"])' "$SNAPSHOT_DIR/snapshot.meta.json")"
AUDIT_N="$(docker compose -f "$COMPOSE_FILE" exec -T mysql \
  mysql --defaults-extra-file=/tmp/mig.cnf -N -B -e \
  "SELECT COUNT(*) FROM \`migration_audit\` WHERE run_id='$RUN_ID'" 2>/dev/null || echo 0)"
if [ "$AUDIT_N" -ge 2 ] 2>/dev/null; then
  pass "[6] migration_audit rows=$AUDIT_N (run_id=$RUN_ID)"
else
  fail "[6] migration_audit rows=$AUDIT_N (run_id=$RUN_ID, 期望 >= 2)"
fi

echo
if [ "$FAILS" -eq 0 ]; then
  echo "VERIFY: ALL PASS ✅"
  exit 0
fi
echo "VERIFY: $FAILS FAIL(s) ❌（见 ROLLBACK.md）" >&2
exit 1
