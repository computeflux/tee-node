#!/usr/bin/env bash
# export_snapshot.sh — 从旧库导出 Web3Auth（auth_*）+ 余额（c2c_*）快照。
#
# 产物（apps/tee-node/cache/migration/<RUN_ID>/）：
#   raw/<dataset>.jsonl    规范化快照（NULL → null，逐行 JSON；值内控制字符以 --batch 转义形态保留）
#   export.plan.json       导出计划（数据集/列序/谓词，import 与 verify 共用）
#   SHA256SUMS             每个 JSONL 的 SHA256（校验和）
#   snapshot.meta.json     元信息（run_id / cutoff / 行数 / 校验和）
#   audit_export.sql       本阶段迁移审计 INSERT（同时尽力写入 migration_audit）
#   <RUN_ID>.tar.gz.gpg    整目录 AES256 对称加密归档（安全要求：快照加密存储）
#
#   * mysql 只用 --batch（**绝不加 --raw**）：--batch 对值内 TAB/CR/NUL/Ctrl-Z/换行做
#     反斜杠转义，每条记录恰好一行、字段数恒等于列数；--raw 会关闭这层转义，导致含
#     换行的文本列拆行、字段数不匹配、导出在任意行硬失败；
#   * tsv_to_rows 把上述转义**还原成真实字符**后写 JSONL（快照存源值本身，往返恒等）；
#   * 关键数据集（users/refresh_tokens/token_blacklist/balances）导出 0 行 = 非零退出（防
#     verify [4] 在空快照上得到 ZERO-DIFF 假 PASS；确知为空时显式 MIG_ALLOW_EMPTY_CRITICAL=1）；
#   * 全程写迁移审计（migration_audit 表 + apps/tee-node/cache/migration/<RUN_ID>/audit_export.sql）；
#   * 快照目录（含 PII）全程 0700；加密归档生成后**删除明文目录**，只留 <RUN_ID>.tar.gz.gpg（600）；
#     删明文前对归档做**解密回读 + SHA256SUMS 复验**（round-trip），不过即保留明文并硬失败——
#     绝不留下「存在但不可解」的归档；
#   * cutoff 与 DB 会话时区强制对齐：导出前与 SELECT NOW() 比对，偏移 >120s 硬失败
#     （DATETIME 谓词按会话时区解释；显式传 --cutoff 视为运维显式决定放行）；
#   * 凭据文件（宿主临时文件 + 容器内 /tmp/mig.cnf）由 EXIT trap 统一清理。
#
# 用法（仓库根）：
#   MIGRATION_PASSPHRASE_FILE=/secrets/mig.pass \
#     bash apps/tee-node/docs/migration/web3auth-balance-migration/scripts/export_snapshot.sh \
#     [--run-id R-20261112-0300] [--cutoff "2026-11-12 03:00:00"] \
#     [--audit-since "2026-01-01 00:00:00"] [--no-encrypt]
set -euo pipefail

SELF_DIR="$(cd "$(dirname "$0")" && pwd)"
DOC_DIR="$(dirname "$SELF_DIR")"
# 仓库根：scripts → <pkg> → migration → docs → tee-node → apps → 仓库根（上六级）
REPO_ROOT="$(cd "$DOC_DIR/../../../../.." && pwd)"
MANIFEST="$DOC_DIR/migration.manifest.json"
# 快照产物根目录默认落在**本子树内**（apps/tee-node/cache/migration/<RUN_ID>/）：.gitignore 的
# 规则只对所在目录及其子目录生效，写在 monorepo 根的 cache/ 不受 apps/tee-node/.gitignore 保护
# （git add -A 会把含 PII 的快照明文与加密归档提交进仓库）。运维可用 SNAPSHOT_DIR 显式覆盖。
COMPOSE_FILE="$REPO_ROOT/deploy/docker-compose.yml"

env_val() { # 从根 .env 取一个键（不能 source：.env 含 cron `*/2` 等非 shell 安全值）
  [ -f "$REPO_ROOT/.env" ] && \
    grep -E "^[[:space:]]*$1=" "$REPO_ROOT/.env" | tail -n1 | cut -d= -f2- || true
}

RUN_ID="R-$(date -u +%Y%m%d-%H%M%S)"
CUTOFF="$(date -u '+%Y-%m-%d %H:%M:%S')"   # 默认 = 宿主机 UTC；导出前与 DB NOW()（会话时区）比对，偏移 >120s 即失败（见「时区对齐」）
CUTOFF_EXPLICIT=0                           # 显式传 --cutoff（冻结窗口切点）时置 1，视为运维显式决定
AUDIT_SINCE="1970-01-01 00:00:00"
ENCRYPT=1
MYSQL_DATABASE="${MYSQL_DATABASE:-$(env_val MYSQL_DATABASE)}"; MYSQL_DATABASE="${MYSQL_DATABASE:-workflow}"

while [ $# -gt 0 ]; do
  case "$1" in
    --run-id) RUN_ID="$2"; shift 2 ;;
    --cutoff) CUTOFF="$2"; CUTOFF_EXPLICIT=1; shift 2 ;;
    --audit-since) AUDIT_SINCE="$2"; shift 2 ;;
    --no-encrypt) ENCRYPT=0; shift ;;
    *) echo "export_snapshot: unknown arg $1" >&2; exit 2 ;;
  esac
done

OUT_DIR="${SNAPSHOT_DIR:-$REPO_ROOT/apps/tee-node/cache/migration/$RUN_ID}"
RAW_DIR="$OUT_DIR/raw"
mkdir -p "$OUT_DIR" && chmod 700 "$OUT_DIR"   # 快照目录含 PII，全程 0700（只有加密归档留在上层）
mkdir -p "$RAW_DIR" && chmod 700 "$RAW_DIR"

# ---- 凭据文件（0600；优先 MYSQL_DEFAULTS_FILE，缺省用根 .env 的 MYSQL_* 拼装临时文件）----
DEFAULTS_FILE="${MYSQL_DEFAULTS_FILE:-}"
CLEAN_DEFAULTS=0
if [ -z "$DEFAULTS_FILE" ]; then
  DEFAULTS_FILE="$(mktemp)"; CLEAN_DEFAULTS=1; chmod 600 "$DEFAULTS_FILE"
  {
    echo "[client]"
    echo "user=$(env_val MYSQL_USER)"
    echo "password=$(env_val MYSQL_PASSWORD)"
    echo "host=127.0.0.1"
    echo "port=3306"
    echo "database=$MYSQL_DATABASE"
  } > "$DEFAULTS_FILE"
fi
# 宿主临时凭据文件 + **容器内** /tmp/mig.cnf 一起清理：cp 进容器后它一直留在容器文件系统，
# 任何后续 exec docker compose exec mysql cat /tmp/mig.cnf 都能读到明文口令。EXIT trap 覆盖
# 所有退出路径（成功/失败/信号）；容器侧删除失败（容器已停等）只告警不掩盖主流程退出码。
cleanup() {
  [ "$CLEAN_DEFAULTS" = 1 ] && rm -f "$DEFAULTS_FILE" || true
  docker compose -f "$COMPOSE_FILE" exec -T mysql rm -f /tmp/mig.cnf >/dev/null 2>&1 \
    || echo "[export] WARN: 容器内 /tmp/mig.cnf 清理失败（容器已停？），请人工确认: docker compose -f $COMPOSE_FILE exec mysql rm -f /tmp/mig.cnf" >&2
}
trap cleanup EXIT

compose_mysql() { # 在 mysql 容器内用凭据文件跑 mysql（stdin = SQL）
  docker compose -f "$COMPOSE_FILE" exec -T mysql \
    mysql --defaults-extra-file=/tmp/mig.cnf --default-character-set=utf8mb4 "$@"
}

echo "[export] run_id=$RUN_ID cutoff=$CUTOFF db=$MYSQL_DATABASE"

# ---- 导出计划（数据集/列序/谓词）----
python3 "$SELF_DIR/migrate_core.py" plan --manifest "$MANIFEST" \
  --cutoff "$CUTOFF" --audit_since "$AUDIT_SINCE" > "$OUT_DIR/export.plan.json"

# 凭据文件送进容器（用完即删；不进镜像、不进 git）
docker compose -f "$COMPOSE_FILE" cp "$DEFAULTS_FILE" mysql:/tmp/mig.cnf
compose_mysql -e "SELECT 1" >/dev/null

# ---- 逐数据集导出（SQL 来自清单；TSV → JSONL）----
# MIG_ALLOW_EMPTY_CRITICAL 必须显式 export：内嵌 Python 用 os.environ.get() 读它；调用方以
# 「MIG_ALLOW_EMPTY_CRITICAL=1 bash export_snapshot.sh ...」前缀方式传值时，该变量只存在于
# 调用方 shell，不 export 就进不了本脚本进程环境 → 逃生阀静默失效、0 行仍硬失败（死循环）。
export MIG_SCRIPTS_DIR="$SELF_DIR" MIG_CUTOFF_EXPLICIT="$CUTOFF_EXPLICIT" \
       MIG_ALLOW_EMPTY_CRITICAL="${MIG_ALLOW_EMPTY_CRITICAL:-}"
EXPORT_PY="$OUT_DIR/.export_datasets.py"
cat > "$EXPORT_PY" <<'PYEOF'
import json, os, subprocess, sys

manifest_path, raw_dir, cutoff, audit_since, compose_file = sys.argv[1:6]
# migrate_core.py 与本脚本同目录（scripts/），由外层 export_snapshot.sh 注入 MIG_SCRIPTS_DIR
sys.path.insert(0, os.environ["MIG_SCRIPTS_DIR"])
from migrate_core import export_sql, tsv_to_rows, unescape_batch  # noqa: E402

def mysql_batch(sql):
    """mysql --batch（不加 --raw：保留 \t/\n/\r/\0/\x1a 转义，一行一记录）跑 SQL 取 stdout。"""
    p = subprocess.run(
        ["docker", "compose", "-f", compose_file, "exec", "-T", "mysql",
         "mysql", "--defaults-extra-file=/tmp/mig.cnf", "--batch",
         "--default-character-set=utf8mb4"],
        input=sql, capture_output=True, text=True)
    if p.returncode != 0:
        raise SystemExit(f"[export] FAIL: mysql: {p.stderr.strip()}")
    return p.stdout


manifest = json.load(open(manifest_path, encoding="utf-8"))

# ---- 时区对齐：cutoff 必须与 DB 会话时区同基准 ----
# DATETIME 列无时区信息，mysql --batch 输出也不带时区；cutoff 若由宿主机 date -u 生成而
# 容器为 SYSTEM（如 UTC+8），refresh_tokens/token_blacklist 的谓词窗口整体偏移 8 小时——
# 少带即已登出 token 在新环境复活（R1）。这里把 cutoff 与 NOW()（会话时区墙上时间）比对，
# 偏移超过 120s 直接失败并给出修法。显式传 --cutoff（冻结窗口切点）视为运维显式决定，放行。
hdr = mysql_batch("SELECT @@session.time_zone, NOW();")
hdr_lines = [l for l in hdr.split("\n") if l != ""]   # 滤空行；第 1 行是 mysql --batch 的列名表头
# ⚠️ 取**数据行**（第 2 行）：mysql_batch 用 --batch 且未加 -N/--skip-column-names，首行是
# `@@session.time_zone\tNOW()` 列名行。取首行时 parts 长度恰为 2 能通过校验，但
# db_now="NOW()" → strptime ValueError → 默认路径（不传 --cutoff）导出必失败。
parts = hdr_lines[1].split("\t") if len(hdr_lines) > 1 else hdr_lines[:1]   # 第 2 行=数据行；stub 只回数据行
if len(parts) != 2:   # 空输出 / 只有表头（查询失败被吞）/ 列数异常 = 无法验证，一律拒绝导出
    raise SystemExit(f"[export] FAIL: 时钟检查查询异常（SELECT @@session.time_zone, NOW() 返回 {parts!r}）"
                     "——无法确认 cutoff 与 DB 会话时区同基准，拒绝导出（R13）")
if os.environ.get("MIG_CUTOFF_EXPLICIT") != "1":
    from datetime import datetime
    db_tz, db_now = parts[0], parts[1]
    try:
        delta = abs((datetime.strptime(db_now, "%Y-%m-%d %H:%M:%S")
                     - datetime.strptime(cutoff, "%Y-%m-%d %H:%M:%S")).total_seconds())
    except ValueError as e:
        raise SystemExit(f"[export] FAIL: cutoff/DB NOW 解析失败: {e}")
    if delta > 120:
        raise SystemExit(
            f"[export] FAIL: cutoff={cutoff} 与 DB NOW()={db_now}（会话时区 {db_tz}）相差 "
            f"{int(delta)}s——DATETIME 按会话时区解释，谓词窗口会整体偏移（R1/R2）。"
            "修法：显式传 --cutoff（以 DB 侧 NOW() 为基准的冻结切点，视为显式决定放行），"
            "或让 mysql 容器时区与 cutoff 基准一致（compose command 加 --default-time-zone='+00:00'）。")
    print(f"[export] clock check ok: DB NOW()={db_now} tz={db_tz} |Δ|={int(delta)}s")

summary = []
for d, sql in zip(manifest["datasets"], export_sql(manifest, {"cutoff": cutoff, "audit_since": audit_since})):
    out_rows = mysql_batch(sql)
    # ⚠️ 只按 "\n" 切分，绝不用 str.splitlines()：后者还会在 \v \f \x1c-\x1e \x85 \u2028
    # \u2029 处切分，而 mysql --batch 只转义 \t \n \r \0 \x1a——值内含 \x0b/\x0c（PDF/网页
    # 复制元数据里真实存在）或 \u2028 时，一条记录被拆成两行 → 字段数不匹配 → 导出硬失败。
    lines = out_rows.split("\n")
    lines = [l for l in lines if l != ""]
    rows = tsv_to_rows(lines[0].split("\t"), lines[1:]) if lines else []
    # 防御性校验：--batch（不带 --raw）已把值内 \t/\n/\r/\0/\x1a 转义；若转义链路被改动，
    # 或值里出现 mysql 不转义的行分隔符（\v/\f/\x1c-\x1e/\x85/\u2028/\u2029），当场失败并
    # 带数据集名+列名定位（tsv_to_rows 的字段数报错只提 --raw，这里补上真实原因线索）。
    LINE_SEP = ("\v", "\f", "\x1c", "\x1d", "\x1e", "\x85", "\u2028", "\u2029")
    for r in rows:
        for k, v in r.items():
            if not v:
                continue
            if "\x00" in v or "\x1a" in v:
                raise SystemExit(
                    f"[export] FAIL {d['name']}.{k}: 导出值含未转义控制字符（NUL/Ctrl-Z），"
                    "检查 mysql --batch 转义链路")
            hit = [f"\\x{ord(c):02x}" for c in LINE_SEP if c in v]
            if hit:
                raise SystemExit(
                    f"[export] FAIL {d['name']}.{k}: 导出值含 mysql --batch 不转义的行分隔符 "
                    f"{hit}（记录被拆行；转义链路本身正常，不是 --raw 问题）——"
                    "修法：在导出 SQL 侧对该列 REPLACE 掉这些字符，或清洗源数据")
    out = os.path.join(raw_dir, d["name"] + ".jsonl")
    with open(out, "w", encoding="utf-8") as f:
        for r in rows:
            f.write(json.dumps(r, ensure_ascii=False) + "\n")
    summary.append({"dataset": d["name"], "table": d["table"], "rows": len(rows)})
    print(f"[export] {d['name']:16s} rows={len(rows)}")
# 关键数据集空结果 = 硬失败（非零退出）：0 行几乎必然是 cutoff/谓词传错或镜像表未生成
# （如 balances 依赖的 c2c KV→MySQL 快照任务没跑）。只 WARN 不拦截会让 verify [4] 在
# 「旧库余额快照为空」时得到 rows_checked=0 / diff_count=0 的 ZERO-DIFF 假 PASS。
# 例外：MIG_ALLOW_EMPTY_CRITICAL=1（离线/新环境首迁等确知为空的场景）降级为告警。
CRITICAL = ("users", "refresh_tokens", "token_blacklist", "balances")
empty = [s["dataset"] for s in summary if s["dataset"] in CRITICAL and s["rows"] == 0]
if empty and os.environ.get("MIG_ALLOW_EMPTY_CRITICAL") != "1":
    raise SystemExit(f"[export] FAIL: 关键数据集导出 0 行: {empty}——"
                     "检查 --cutoff/--audit-since 与镜像表是否已生成；"
                     "确知为空（首迁/离线验收）时设 MIG_ALLOW_EMPTY_CRITICAL=1 降级为告警")
for name in empty:
    print(f"[export] WARN: 关键数据集 {name} 导出 0 行（已按 allow-empty 放行）", file=sys.stderr)
json.dump(summary, open(os.path.join(os.path.dirname(raw_dir), ".summary.json"), "w", encoding="utf-8"),
          ensure_ascii=False)
PYEOF
python3 "$EXPORT_PY" "$MANIFEST" "$RAW_DIR" "$CUTOFF" "$AUDIT_SINCE" "$COMPOSE_FILE"
rm -f "$EXPORT_PY"

# ---- 校验和 + 元信息 ----
python3 - "$RAW_DIR" "$OUT_DIR" "$RUN_ID" "$CUTOFF" <<'PYEOF'
import hashlib, json, os, sys
raw, out, run_id, cutoff = sys.argv[1:5]
files = sorted(f for f in os.listdir(raw) if f.endswith(".jsonl"))
sums, datasets = {}, []
with open(os.path.join(out, "SHA256SUMS"), "w", encoding="utf-8") as f:
    for name in files:
        h = hashlib.sha256()
        with open(os.path.join(raw, name), "rb") as fh:
            for chunk in iter(lambda: fh.read(1 << 20), b""):
                h.update(chunk)
        sums[name] = h.hexdigest()
        f.write(f"{h.hexdigest()}  {name}\n")
summary_path = os.path.join(out, ".summary.json")
if os.path.exists(summary_path):
    datasets = json.load(open(summary_path, encoding="utf-8"))
meta = {"run_id": run_id, "cutoff": cutoff, "datasets": datasets, "sha256": sums}
json.dump(meta, open(os.path.join(out, "snapshot.meta.json"), "w", encoding="utf-8"),
          ensure_ascii=False, indent=2)
print(f"[export] SHA256SUMS({len(files)}) + snapshot.meta.json written")
PYEOF

# ---- 审计留痕（migration_audit 表未建时仅告警，不阻断导出）----
ROWS_TOTAL="$(python3 -c 'import json,sys; print(sum(d["rows"] for d in json.load(open(sys.argv[1]))))' "$OUT_DIR/.summary.json")"
python3 "$SELF_DIR/migrate_core.py" audit-sql --run-id "$RUN_ID" --phase export \
  --rows "$ROWS_TOTAL" --detail "{\"cutoff\":\"$CUTOFF\"}" > "$OUT_DIR/audit_export.sql"
if compose_mysql --batch < "$OUT_DIR/audit_export.sql" 2>/dev/null; then
  echo "[export] audit row -> migration_audit"
else
  echo "[export] WARN: migration_audit 不可写（跑 bash apps/core/hacks/bootstrap.sh 建表？）" >&2
fi

# ---- 加密归档（快照文件加密存储）----
if [ "$ENCRYPT" = 1 ]; then
  PASS_FILE="${MIGRATION_PASSPHRASE_FILE:-}"
  if [ -z "$PASS_FILE" ] || [ ! -f "$PASS_FILE" ]; then
    echo "[export] FAIL: 加密需要 MIGRATION_PASSPHRASE_FILE（0600 口令文件）；测试可显式 --no-encrypt" >&2
    exit 1
  fi
  ARCHIVE="$(dirname "$OUT_DIR")/$(basename "$OUT_DIR").tar.gz.gpg"
  ( cd "$(dirname "$OUT_DIR")" && umask 077 && \
    tar -czf - "$(basename "$OUT_DIR")" | gpg --batch --symmetric --cipher-algo AES256 \
      --passphrase-file "$PASS_FILE" -o "$(basename "$OUT_DIR").tar.gz.gpg" )
  chmod 600 "$ARCHIVE"
  # ---- 加密后回读验证（round-trip）----
  # tar|gpg 管道只看 gpg 退出码：管道上游 tar 失败、口令文件与归档不匹配、归档写坏，
  # 都可能留下一个「存在但不可解」的归档，而明文目录马上就被删除——迁移数据将**不可恢复**。
  # 因此删明文前必须把归档完整解开、逐文件比对 SHA256SUMS；任何一步失败保留明文并硬失败。
  VERIFY_DIR="$(mktemp -d "$(dirname "$OUT_DIR")/verify.XXXXXX")"
  # set -o pipefail 已在脚本头生效：gpg 解密失败（口令不符/归档损坏）会让管道非零退出
  if gpg --batch --quiet --decrypt --passphrase-file "$PASS_FILE" "$ARCHIVE" \
       | tar -xzf - -C "$VERIFY_DIR" \
     && ( cd "$VERIFY_DIR/$(basename "$OUT_DIR")/raw" \
          && sha256sum -c "$VERIFY_DIR/$(basename "$OUT_DIR")/SHA256SUMS" >/dev/null ) \
     && [ -s "$VERIFY_DIR/$(basename "$OUT_DIR")/snapshot.meta.json" ]; then
    rm -rf "$VERIFY_DIR"
    # 归档已验证可解密且校验和一致：删除明文快照目录（README §7 保留策略：默认只保留 .tar.gz.gpg；
    # 需要现场排障时用 --no-encrypt 显式保留明文，且目录本身 0700）
    rm -rf "$OUT_DIR"
    echo "[export] encrypted + decrypt-verified -> $ARCHIVE（明文目录已清理）"
  else
    rm -rf "$VERIFY_DIR"
    echo "[export] FAIL: 加密归档回读验证失败（解密或 SHA256SUMS 复验不通过）——" >&2
    echo "         归档 $ARCHIVE 不可信，**明文目录 $OUT_DIR 已保留**供排查；禁止用它做导入。" >&2
    exit 1
  fi
fi

echo "[export] done: $OUT_DIR"
