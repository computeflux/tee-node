#!/usr/bin/env python3
"""Web3Auth + 余额迁移核心引擎（stdlib only）。

被 export_snapshot.sh / import_snapshot.sh / verify_migration.sh 三个 shell 包装脚本调用，
子命令：
  plan          读清单 → 生成导出 SQL + 数据集元信息（stdout JSON）
  tsv2jsonl     mysql --batch 导出的 TSV → JSONL（NULL → null）
  import-sql    快照 JSONL + 映射规则（经 validate_mapping 校验）→ 导入 SQL（stdout）
  key-subset    主键集合上界校验：快照 keys ⊆ 新库 keys（verify [4] key_subset 模式）
  reconcile     三方余额对账：旧库余额 vs 链上余额 vs 新库余额 → diff 报告（JSON + 文本）
  snapshot-view 快照 JSONL + mapping → 导入后的期望视图（verify [3] 抽样明细用同一份映射）
  audit-sql     生成迁移审计记录 INSERT SQL（表 migration_audit）

入口封装：migrate_balances.py = `reconcile` 子命令的薄包装（验收标准里的对账脚本）。

红线：
  * 本模块**不连数据库**、**不读私钥**、**不打印任何 secret**；SQL 只生成到 stdout，
    由 shell 包装脚本通过 mysql --defaults-extra-file（凭据文件 0600）执行。
  * 导入 SQL 一律 INSERT ... ON DUPLICATE KEY UPDATE <首主键>=<首主键>（幂等：冲突行
    no-op 自赋值，绝不覆盖新库已有行；affected rows 可检测冲突，import 侧对
    require_reconcile 数据集的冲突硬失败）。
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import sys
from datetime import datetime, timezone

# ---------------------------------------------------------------------------
# 常量与清单
# ---------------------------------------------------------------------------

SOURCES = ("mysql", "mysql_mirror")


def load_manifest(path: str) -> dict:
    with open(path, encoding="utf-8") as f:
        m = json.load(f)
    names = [d["name"] for d in m["datasets"]]
    if len(set(names)) != len(names):
        raise ValueError("manifest: duplicate dataset name")
    for d in m["datasets"]:
        for k in ("name", "table", "source", "key_columns", "columns", "where"):
            if k not in d:
                raise ValueError(f"manifest: dataset {d.get('name', '?')} missing key {k}")
        if d["source"] not in SOURCES:
            raise ValueError(f"manifest: dataset {d['name']} bad source {d['source']}")
        if d.get("require_reconcile") and d.get("reconcile_mode") not in ("balance", "key_subset"):
            raise ValueError(
                f"manifest: dataset {d['name']} require_reconcile 必须配 reconcile_mode"
                "（balance=逐行余额比对 | key_subset=主键集合包含）")
        for col in d["columns"]:
            if not col.replace("_", "").isalnum():
                raise ValueError(f"manifest: dataset {d['name']} bad column {col}")
        for col in d["key_columns"]:
            if col not in d["columns"]:
                raise ValueError(f"manifest: dataset {d['name']} key column {col} not in columns")
    return m


def _q(ident: str) -> str:
    return "`" + ident.replace("`", "``") + "`"


DATETIME_RE = re.compile(r"^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$")


def render_where(where: str, params: dict) -> str:
    """把 {param} 占位符替换进 WHERE 谓词。

    红线：参数值只允许 DATETIME 字面量（`YYYY-MM-DD HH:MM:SS`）。空值 / 未替换 /
    含引号等自由文本一律拒绝——防止拼接破坏 SQL（注入），更防止 cutoff 为空时
    `expires_at > ''` 静默导出 0 行（verify [2] 的「新库 >= 快照」永远拦不住 0 行）。
    """
    out = where
    for k, v in params.items():
        s = str(v)
        if not DATETIME_RE.match(s):
            raise SystemExit(
                f"render_where: param {k}={v!r} 不是合法 DATETIME 字面量"
                "（要求 YYYY-MM-DD HH:MM:SS；拒绝空值/未替换占位符/含引号文本）"
            )
        out = out.replace("{" + k + "}", s)
    if "{" in out or "}" in out:
        raise SystemExit(f"render_where: 存在未替换的占位符: {out}")
    return out


def export_sql(manifest: dict, params: dict) -> list[str]:
    """每个数据集一条 SELECT INTO OUTFILE 风格的导出语句。

    导出走 mysql --batch --raw（TSV，NULL → \\N），逐行落 JSONL；所以这里只需要
    确定性的 SELECT 列序（与 manifest.columns 一致），ORDER BY 主键保证可复现。
    """
    stmts = []
    for d in manifest["datasets"]:
        cols = ", ".join(_q(c) for c in d["columns"])
        stmts.append(
            f"SELECT {cols} FROM {_q(d['table'])} "
            f"WHERE {render_where(d['where'], params)} "
            f"ORDER BY {', '.join(_q(c) for c in d['key_columns'])};"
        )
    return stmts


def _row_key(d: dict, row: dict) -> tuple:
    return tuple(row.get(c) for c in d["key_columns"])


def validate_mapping(manifest: dict, mapping: dict) -> None:
    """mapping 结构校验（load 后立即跑，把配置错误挡在生成 SQL 之前）。

    合法结构：{ "<dataset>.<column>": { "<old_value>": "<new_value>" } }，且
    <dataset>.<column> 必须在该数据集的 rewrite_columns 中声明。历史上出过两类静默错误：
      - 写成 { "<dataset>": { "field_values": {...} } }（多套一层）；
      - 写了未声明 rewrite_columns 的数据集/列（如 balances.balance）——键名对不上时
        rewrite_row 的 mapping.get() 永远取不到规则，mapping 静默不生效。
    """
    for key, rules in mapping.items():
        if key == "_comment":
            continue
        dataset, _, col = key.partition(".")
        d = next((x for x in manifest["datasets"] if x["name"] == dataset), None)
        if d is None:
            raise ValueError(f"mapping: 未知数据集 {dataset!r}（manifest.datasets[].name 里没有）")
        if col not in d.get("rewrite_columns", []):
            raise ValueError(
                f"mapping: {key!r} 未在 manifest 的 {dataset}.rewrite_columns 中声明"
                f"（已声明: {d.get('rewrite_columns', [])}）——写在这里也不会生效，拒绝静默失效")
        if not isinstance(rules, dict):
            raise ValueError(f"mapping: {key!r} 的 value 必须是扁平 {{旧值: 新值}} 字典")


def rewrite_row(d: dict, row: dict, mapping: dict) -> dict:
    """字段映射：project_id / app id / client key / issuer 等环境相关列的重写。

    mapping 结构（见 mapping.example.json，import 前经 validate_mapping 校验）：
      { "<dataset>.<column>": { "<old_value>": "<new_value>" } }
    未在 mapping 中的列原样保留。
    """
    out = dict(row)
    for col in d.get("rewrite_columns", []):
        table = f"{d['name']}.{col}"
        rules = mapping.get(table)
        if not rules:
            continue
        v = out.get(col)
        if v is not None and str(v) in rules:
            out[col] = rules[str(v)]
    return out


def import_sql(manifest: dict, rows_by_dataset: dict, mapping: dict, batch: int = 500) -> list[str]:
    """导入 SQL：逐数据集按主键排序，每批一条语句。

    幂等且**可检测冲突**：`INSERT ... ON DUPLICATE KEY UPDATE <首主键>=<首主键>`——
    行不存在 → 插入；主键冲突 → 自赋值 no-op（MySQL 计 0 affected rows，绝不覆盖新库已有行，
    与旧 INSERT IGNORE 同安全性）。mysql CLI 回显 `Query OK, N rows affected`，N < 批内行数
    即有主键冲突行被跳过——import_snapshot.sh 据此对 require_reconcile 数据集硬失败
    （INSERT IGNORE 会连告警都没有，冲突完全不可见）。
    """
    stmts = []
    for d in manifest["datasets"]:
        rows = rows_by_dataset.get(d["name"], [])
        if not rows:
            continue
        rows = [rewrite_row(d, r, mapping) for r in rows]
        rows.sort(key=lambda r: [_sqlsort(r.get(c)) for c in d["key_columns"]])
        cols = ", ".join(_q(c) for c in d["columns"])
        for i in range(0, len(rows), batch):
            chunk = rows[i : i + batch]
            values = ",\n".join(
                "(" + ", ".join(_sqlval(r.get(c)) for c in d["columns"]) + ")" for r in chunk
            )
            noop = f"{_q(d['key_columns'][0])}={_q(d['key_columns'][0])}"
            stmts.append(
                f"INSERT INTO {_q(d['table'])} ({cols}) VALUES\n{values}\n"
                f"ON DUPLICATE KEY UPDATE {noop};")
    return stmts


def _sqlsort(v):
    return (v is None, "" if v is None else str(v))


def _sqlval(v):
    """MySQL 字符串字面量：与导出侧 mysql --batch **同一套**转义集（\\0 \\b \\n \\r \\t \\Z \\\\ ' "）。

    只转义 \\ 与 ' 是不够的：真实换行会把字面量拆成两行（mysql 客户端逐行解析 → 语法错误），
    \\x1a 会被 mysql 客户端当成 EOF 截断后续 SQL，NUL/CR/双引号同样敏感；**TAB 也一样**——导入
    走的读取/复算链路以 TAB 作字段分隔符，裸 TAB 会把一列拆成多列（串列写入）。全部转成
    MySQL 反斜杠转义序列，保证每条语句单行安全。
    """
    if v is None:
        return "NULL"
    if isinstance(v, bool):
        return "1" if v else "0"
    if isinstance(v, int):
        return str(v)
    s = str(v)
    # ⚠️ 先判**真实**控制字符、再判字面 "\\N"（顺序反了会把源值里字面的反斜杠+N 误判成 NULL）。
    # 真实 NUL / Ctrl-Z 已在下面转义成 \0 / \Z，不会再被 mysql 客户端当 EOF 截断后续 SQL。
    if s in ("\0", "\x1a"):   # 单字符源值：等价于 mysql --batch 的 \0 / \Z（未转义会截断流）
        return "NULL"
    s = (s.replace("\\", "\\\\").replace("'", "\\'").replace('"', '\\"')
          .replace("\n", "\\n").replace("\r", "\\r").replace("\t", "\\t")
          .replace("\0", "\\0").replace("\b", "\\b").replace("\x1a", "\\Z"))
    return "'" + s + "'"


# ---------------------------------------------------------------------------
# 余额对账（旧库 vs 链上 vs 新库）
# ---------------------------------------------------------------------------

# 行引用格式 "<scope>:<owner_id>"（与 c2c KV namespace mbal/ebal/bbal/comm 对齐）
def bal_key(scope: str, owner_id: str) -> str:
    return f"{scope}:{owner_id}"


def load_balances(path: str) -> dict[str, dict]:
    """读余额快照 JSONL：每行 {scope, owner_id, balance, reserved?}。"""
    out: dict[str, dict] = {}
    with open(path, encoding="utf-8") as f:
        for ln, line in enumerate(f, 1):
            line = line.strip()
            if not line:
                continue
            try:
                row = json.loads(line)
            except json.JSONDecodeError as e:
                raise ValueError(f"{path}:{ln}: bad JSON: {e}") from e
            for k in ("scope", "owner_id", "balance"):
                if k not in row:
                    raise ValueError(f"{path}:{ln}: missing field {k}")
            k = bal_key(str(row["scope"]), str(row["owner_id"]))
            if k in out:
                raise ValueError(f"{path}:{ln}: duplicate balance row {k}")
            out[k] = row
    return out


def load_ledger(path: str) -> list[dict]:
    """读积分流水 JSONL：每行 {actor_type, actor_id, type, amount, balance_after}。"""
    rows = []
    with open(path, encoding="utf-8") as f:
        for ln, line in enumerate(f, 1):
            line = line.strip()
            if not line:
                continue
            try:
                row = json.loads(line)
            except json.JSONDecodeError as e:
                raise ValueError(f"{path}:{ln}: bad JSON: {e}") from e
            for k in ("actor_type", "actor_id", "type", "amount"):
                if k not in row:
                    raise ValueError(f"{path}:{ln}: missing field {k}")
            rows.append(row)
    rows.sort(key=lambda r: int(r.get("id") or 0))
    return rows


def ledger_delta_by_actor(ledger: list[dict]) -> dict[str, int]:
    """按 (actor_type→scope, actor_id) 聚合流水 delta，用于余额重放对账。"""
    agg: dict[str, int] = {}
    for r in ledger:
        k = bal_key(str(r["actor_type"]), str(r["actor_id"]))
        agg[k] = agg.get(k, 0) + int(r["amount"])
    return agg


def key_subset_check(snapshot_rows: list[dict], live_rows: list[dict],
                    key_columns: list[str]) -> dict:
    """主键集合上界校验：快照主键集合 ⊆ 新库主键集合（verify 的 key_subset 模式）。

    用于 token_blacklist / refresh_tokens 这类「漏迁即安全事故」的数据集：行数对账是下界
    判定（新库自身多出的行会掩盖快照侧少带的行），只有逐 key 比对才能发现漏迁。
    """
    def keys(rows):
        return {tuple(str(r.get(c)) for c in key_columns) for r in rows}
    snap, live = keys(snapshot_rows), keys(live_rows)
    missing = sorted(snap - live)
    return {
        "mode": "key_subset",
        "key_columns": key_columns,
        "snapshot_keys": len(snap),
        "live_keys": len(live),
        "missing_count": len(missing),
        "missing_sample": [list(k) for k in missing[:50]],
    }


def load_chain_balances(path: str) -> dict[str, int]:
    """链上余额：JSON 对象 { "<address_lower>": wei } 或 JSONL {"address":..,"balance":..}。"""
    with open(path, encoding="utf-8") as f:
        text = f.read().strip()
    out: dict[str, int] = {}
    if text.startswith("{"):
        obj = json.loads(text)
        for a, b in obj.items():
            out[a.lower()] = int(b)
        return out
    for ln, line in enumerate(text.splitlines(), 1):
        line = line.strip()
        if not line:
            continue
        try:
            row = json.loads(line)
        except json.JSONDecodeError as e:
            raise ValueError(f"{path}:{ln}: bad JSON: {e}") from e
        if "address" not in row or "balance" not in row:
            raise ValueError(f"{path}:{ln}: need address+balance")
        out[str(row["address"]).lower()] = int(row["balance"])
    return out


def reconcile(old: dict, new: dict, ledger: list[dict], chain: dict, users: dict) -> dict:
    """三方对账，返回报告 dict。零差异 = rows_checked > 0 且 report["diff_count"] == 0；

    rows_checked = |set(old) ∪ set(new)|，**两侧都空时为 0**（调用方必须判失败，见
    cmd_reconcile / fmt_report），空快照不是零差异。

    users: 旧库 users 快照 {row_key: row}，wallet_addr 非空的行才参与链上比对。
    """
    diffs: list[dict] = []
    replay = ledger_delta_by_actor(ledger)
    keys = sorted(set(old) | set(new))
    for k in keys:
        o = old.get(k)
        n = new.get(k)
        kinds = []
        if o is None:
            kinds.append("missing_in_old")
        if n is None:
            kinds.append("missing_in_new")
        ob = int(o["balance"]) if o else 0
        nb = int(n["balance"]) if n else 0
        if o is not None and n is not None and ob != nb:
            kinds.append("balance_mismatch")
        scope, owner = k.split(":", 1)
        entry = {"key": k, "scope": scope, "owner_id": owner, "old": ob, "new": nb,
                 "ledger_delta": replay.get(k, 0), "kinds": kinds}
        # 链上比对：仅 merchant/escrow（押注在合约里的量）对应钱包地址。
        addr = ""
        if scope in ("merchant", "escrow"):
            u = users.get(owner) or {}
            addr = str(u.get("wallet_addr") or "").lower()
            if addr and addr in chain:
                entry["chain"] = chain[addr]
        if kinds:
            diffs.append(entry)
    # 链上总额：每个余额行按 owner 的钱包地址计入一次（merchant+escrow 同地址 → 计两次，
    # 对应「押注在合约里的量 = merchant 可用 + escrow 押住」口径；buyer/commission 是积分域，不链上）。
    chain_total = 0
    for k in keys:
        scope, owner = k.split(":", 1)
        if scope not in ("merchant", "escrow"):
            continue
        u = users.get(owner) or {}
        addr = str(u.get("wallet_addr") or "").lower()
        if addr and addr in chain:
            chain_total += chain[addr]
    report = {
        "generated_at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
        "rows_checked": len(keys),
        "ledger_rows": len(ledger),
        "diff_count": len(diffs),
        "totals": {
            "old": sum(int(v["balance"]) for v in old.values()),
            "new": sum(int(v["balance"]) for v in new.values()),
            "ledger_delta": sum(replay.values()),
            "chain": chain_total,
        },
        "diffs": diffs,
    }
    return report


def fmt_report(report: dict) -> str:
    lines = [
        f"# 余额对账报告  {report['generated_at']}",
        f"rows_checked={report['rows_checked']}  ledger_rows={report['ledger_rows']}  diff_count={report['diff_count']}",
        "totals: old={old} new={new} ledger_delta={ledger_delta} chain={chain}".format(**report["totals"]),
    ]
    for d in report["diffs"]:
        extra = f" chain={d['chain']}" if "chain" in d else ""
        lines.append(
            f"DIFF {d['key']} old={d['old']} new={d['new']} ledger_delta={d['ledger_delta']}"
            f"{extra} kinds={','.join(d['kinds'])}"
        )
    if report["diff_count"] == 0:
        # 零差异判定（README §5）：rows_checked > 0 且 diff_count == 0。空快照不是零差异——
        # 两侧都空时 diff_count 恒为 0，若只认 diff_count 会打出一张 ZERO-DIFF 假 PASS 报告。
        lines.append("RESULT: ZERO-DIFF ✅" if report["rows_checked"] > 0
                     else "RESULT: EMPTY (rows_checked=0，两侧都没有余额行，不是零差异) ❌")
    else:
        lines.append(f"RESULT: {report['diff_count']} DIFF(s) ❌")
    return "\n".join(lines)


# ---------------------------------------------------------------------------
# 快照文件校验和 / 加密文件名约定
# ---------------------------------------------------------------------------

def sha256_file(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def write_manifest_file(out_dir: str, files: list[tuple[str, int]]) -> str:
    """写 SHA256SUMS（<sha>  <name>），返回路径。"""
    p = os.path.join(out_dir, "SHA256SUMS")
    with open(p, "w", encoding="utf-8") as f:
        for name, size in files:
            f.write(f"{sha256_file(os.path.join(out_dir, name))}  {name}\n")
            f.write(f"# size {name} {size}\n")
    return p


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------

def cmd_plan(args) -> int:
    manifest = load_manifest(args.manifest)
    params = {"cutoff": args.cutoff, "audit_since": args.audit_since}
    payload = {
        "export": export_sql(manifest, params),
        "datasets": [
            {"name": d["name"], "table": d["table"], "columns": d["columns"],
             "key_columns": d["key_columns"], "optional": bool(d.get("optional")),
             "require_reconcile": bool(d.get("require_reconcile")),
             "reconcile_mode": d.get("reconcile_mode")}
            for d in manifest["datasets"]
        ],
    }
    json.dump(payload, sys.stdout, ensure_ascii=False, indent=2)
    sys.stdout.write("\n")
    return 0




def cmd_import_sql(args) -> int:
    manifest = load_manifest(args.manifest)
    mapping = {}
    if args.mapping:
        with open(args.mapping, encoding="utf-8") as f:
            mapping = json.load(f)
        validate_mapping(manifest, mapping)
    rows_by_dataset = {}
    for d in manifest["datasets"]:
        p = os.path.join(args.snapshot_dir, d["name"] + ".jsonl")
        if not os.path.exists(p):
            if d.get("optional"):
                continue
            raise SystemExit(f"import-sql: missing snapshot file {p}")
        rows_by_dataset[d["name"]] = read_jsonl(p)
    for stmt in import_sql(manifest, rows_by_dataset, mapping, batch=args.batch):
        sys.stdout.write(stmt + "\n")
    return 0


def read_jsonl(path: str) -> list[dict]:
    rows = []
    with open(path, encoding="utf-8") as f:
        for ln, line in enumerate(f, 1):
            line = line.strip()
            if not line:
                continue
            try:
                rows.append(json.loads(line))
            except json.JSONDecodeError as e:
                raise SystemExit(f"{path}:{ln}: bad JSON: {e}") from e
    return rows


def tsv_to_rows(header: list[str], lines: list[str]) -> list[dict]:
    """mysql --batch（**不加 --raw**）的 TSV → dict 行。

    --batch 会对值内的 \\t / \\n / \\r / \\0 / \\x1a 做反斜杠转义，并对值内的**反斜杠加倍**，
    因此每条记录恰好占一行、字段数恒等于列数；NULL 输出为字面 \\N。⚠️ 加 --raw 会关闭这层
    转义：含换行的文本列（name/detail/avatar 等）会拆行导致字段数不匹配，整个导出在任意
    一行上硬失败。

    ⚠️ 本函数把转义序列**还原成真实字符**（\\t→TAB、\\n→LF、\\r→CR、\\0→NUL、\\Z→Ctrl-Z、
    \\\\→单个反斜杠），JSONL 存的是**源值本身**。还原必须在此处一次做完：import 侧的
    _sqlval 负责「真实值 → MySQL 字面量」的完整转义，若这里把 \\t（反斜杠+t）原样带进
    JSONL，_sqlval 会把反斜杠再加倍 → 落库变字面 \\t，含反斜杠/TAB/换行的列（detail JSON、
    name 等）会被**静默双重转义改写**（导出→导入往返不恒等）。

    逐字符扫描而非 str.replace 链：链式 replace 无法区分「源串里的字面反斜杠+n」与「一个
    TAB」（两者都导出成 \\t），按 mysql 转义文法逐字符解码才能无损还原。
    """
    rows = []
    for ln, line in enumerate(lines, 2):  # 第 1 行是表头
        if not line.strip():
            continue
        parts = line.split("\t")
        if len(parts) != len(header):
            raise SystemExit(
                f"tsv2jsonl: line {ln}: {len(parts)} fields != {len(header)} columns "
                f"(header={header}) — 检查 mysql 导出是否误用了 --raw（关闭 --batch 转义）"
            )
        rows.append({h: (None if p == "\\N" else unescape_batch(p)) for h, p in zip(header, parts)})
    return rows


def unescape_batch(s: str) -> str:
    """把 mysql --batch（无 --raw）的反斜杠转义序列还原成真实字符（逐字符解码，无损）。

    mysql 侧的转义集合是 \\0 \\' \\" \\b \\n \\r \\t \\Z 与 \\\\；未识别的转义（如值内字面
    反斜杠后跟 x，导出成 \\x）保持原样，不猜语义。"""
    if "\\" not in s:
        return s
    out = []
    i, n = 0, len(s)
    while i < n:
        c = s[i]
        if c != "\\" or i + 1 >= n:
            out.append(c)
            i += 1
            continue
        nxt = s[i + 1]
        if nxt == "0":
            out.append("\0")
        elif nxt == "b":
            out.append("\b")
        elif nxt == "n":
            out.append("\n")
        elif nxt == "r":
            out.append("\r")
        elif nxt == "t":
            out.append("\t")
        elif nxt == "Z":
            out.append("\x1a")
        elif nxt == "\\":
            out.append("\\")
        elif nxt in ("'", '"'):
            out.append(nxt)
        else:
            out.append(s[i:i + 2])
        i += 2
    return "".join(out)


def cmd_tsv2jsonl(args) -> int:
    with open(args.tsv, encoding="utf-8", newline="") as f:
        lines = f.read().splitlines()
    if not lines:
        raise SystemExit(f"tsv2jsonl: empty file {args.tsv}")
    rows = tsv_to_rows(lines[0].split("\t"), lines[1:])
    with open(args.out, "w", encoding="utf-8") as f:
        for r in rows:
            f.write(json.dumps(r, ensure_ascii=False) + "\n")
    print(f"tsv2jsonl: {len(rows)} rows -> {args.out}")
    return 0

def cmd_reconcile(args) -> int:
    old = load_balances(args.old)
    new = load_balances(args.new)
    ledger = load_ledger(args.ledger) if args.ledger else []
    chain = load_chain_balances(args.chain) if args.chain else {}
    users_rows = read_jsonl(args.users) if args.users else []
    users = {str(r.get("id")): r for r in users_rows}
    report = reconcile(old, new, ledger, chain, users)
    text = fmt_report(report)
    if args.out:
        with open(args.out, "w", encoding="utf-8") as f:
            json.dump(report, f, ensure_ascii=False, indent=2)
            f.write("\n")
    print(text)
    # 零差异判定（README §5）：rows_checked > 0 且 diff_count == 0。空快照（两侧都空，
    # rows_checked=0）不是零差异：它会让 verify [4] 的 balance 模式在「新库导出为空文件」时
    # 得到 diff_count=0 的假 PASS——与 export 侧拦「关键数据集 0 行」、key_subset 拦空快照同基线。
    if report["rows_checked"] == 0:
        print("RESULT: EMPTY (rows_checked=0，两侧都没有余额行，不是零差异) ❌", file=sys.stderr)
        return 1
    return 0 if report["diff_count"] == 0 else 1


def load_mapping(manifest: dict, path: str) -> dict:
    """读 mapping JSON 并做结构校验（import 与 verify 共用同一份校验，两侧口径必须一致）。"""
    with open(path, encoding="utf-8") as f:
        mapping = json.load(f)
    validate_mapping(manifest, mapping)
    return mapping


def rewrite_rows(manifest: dict, rows_by_dataset: dict, mapping: dict) -> dict:
    """把 mapping 施加到**快照行**上（与 import_sql 内部走同一条 rewrite_row 路径）。

    verify 侧的抽样明细核对必须先过这里再和新库比：导入会把 rewrite_columns（idp_subject /
    wallet_addr 等环境相关列）改写成新环境取值，直接拿旧快照原值比对必然逐行假失败。
    """
    return {d["name"]: [rewrite_row(d, r, mapping) for r in rows_by_dataset.get(d["name"], [])]
            for d in manifest["datasets"]}


def cmd_key_subset(args) -> int:
    cols = [c.strip() for c in args.key_columns.split(",") if c.strip()]
    result = key_subset_check(read_jsonl(args.snapshot), read_jsonl(args.live), cols)
    json.dump(result, sys.stdout, ensure_ascii=False, indent=2)
    sys.stdout.write("\n")
    return 0 if result["missing_count"] == 0 else 1


def cmd_snapshot_view(args) -> int:
    """把快照 JSONL 经**导入同款**字段映射后输出为期望视图 JSONL（verify [3] 抽样明细用）。

    动机：导入会按 mapping 重写 rewrite_columns（idp_subject / wallet_addr 等环境相关列），
    新库里落的是映射后的取值；验收若拿旧快照原值和新库逐行比，凡做了映射的行都会假失败。
    这里复用 import_sql 内部的 rewrite_row，保证「期望视图」与「实际写入」同源。
    """
    manifest = load_manifest(args.manifest)
    mapping = load_mapping(manifest, args.mapping) if args.mapping else {}
    d = next(x for x in manifest["datasets"] if x["name"] == args.dataset)
    rows = rewrite_rows(manifest, {args.dataset: read_jsonl(args.snapshot)}, mapping)[args.dataset]
    with open(args.out, "w", encoding="utf-8") as f:
        for r in rows:
            f.write(json.dumps(r, ensure_ascii=False) + "\n")
    print(f"snapshot-view: {len(rows)} rows ({args.dataset}, mapping: "
          f"{os.path.basename(args.mapping) if args.mapping else '<none>'}) -> {args.out}")
    return 0


def cmd_audit_sql(args) -> int:
    """生成迁移审计 INSERT（表 migration_audit，DDL 见 sql/migration_audit.sql）。"""
    detail = json.dumps(json.loads(args.detail) if args.detail else {}, ensure_ascii=False)
    # 与 _sqlval 同口径的完整转义集（双引号/换行/CR/NUL/Ctrl-Z；detail 是 JSON 序列化结果，
    # 真实换行会拆行破坏 mysql 客户端逐行解析，\x1a 会被当成 EOF 截断后续 SQL）
    def v(s):
        s = str(s)
        s = (s.replace("\\", "\\\\").replace("'", "\\'").replace('"', '\\"')
              .replace("\n", "\\n").replace("\r", "\\r").replace("\t", "\\t")
              .replace("\0", "\\0").replace("\b", "\\b").replace("\x1a", "\\Z"))
        return "'" + s + "'"
    print(
        "INSERT INTO `migration_audit` (`run_id`,`phase`,`dataset`,`rows_affected`,"
        "`actor`,`detail`) VALUES ("
        + v(args.run_id) + ", " + v(args.phase) + ", " + v(args.dataset) + ", "
        + str(int(args.rows)) + ", " + v(args.actor) + ", " + v(detail) + ");"
    )
    return 0


def main(argv=None) -> int:
    p = argparse.ArgumentParser(prog="migrate_core.py", description=__doc__.splitlines()[0])
    sub = p.add_subparsers(dest="cmd", required=True)

    sp = sub.add_parser("plan", help="生成导出计划（SQL + 数据集元信息）")
    sp.add_argument("--manifest", required=True)
    # cutoff/audit_since 必填且必须是 DATETIME 字面量（render_where 严格校验格式：
    # 空串/未替换/含引号会直接报错——防止 `expires_at > ''` 静默导出 0 行）
    sp.add_argument("--cutoff", required=True, help="替换 where 里的 {cutoff}（DATETIME 字面量 YYYY-MM-DD HH:MM:SS）")
    sp.add_argument("--audit_since", required=True, help="替换 where 里的 {audit_since}（DATETIME 字面量）")
    sp.set_defaults(fn=cmd_plan)

    si = sub.add_parser("import-sql", help="由快照 JSONL + 映射规则生成导入 SQL")
    si.add_argument("--manifest", required=True)
    si.add_argument("--snapshot-dir", required=True)
    si.add_argument("--mapping", default="", help="字段映射 JSON：<dataset>.<column> → {old: new}")
    si.add_argument("--batch", type=int, default=500)
    si.set_defaults(fn=cmd_import_sql)

    st = sub.add_parser("tsv2jsonl", help="mysql --batch TSV → JSONL")
    st.add_argument("--tsv", required=True)
    st.add_argument("--out", required=True)
    st.set_defaults(fn=cmd_tsv2jsonl)

    sr = sub.add_parser("reconcile", help="三方余额对账（旧库 vs 链上 vs 新库）")
    sr.add_argument("--old", required=True, help="旧库余额快照 JSONL")
    sr.add_argument("--new", required=True, help="新库余额快照 JSONL")
    sr.add_argument("--ledger", default="", help="积分流水 JSONL（余额重放）")
    sr.add_argument("--chain", default="", help="链上余额 JSON/JSONL")
    sr.add_argument("--users", default="", help="users 快照 JSONL（wallet_addr → 链上地址）")
    sr.add_argument("--out", default="", help="报告输出路径（JSON）")
    sr.set_defaults(fn=cmd_reconcile)

    sk = sub.add_parser("key-subset", help="主键集合上界校验：快照 keys ⊆ 新库 keys")
    sk.add_argument("--snapshot", required=True, help="快照 JSONL（旧库侧）")
    sk.add_argument("--live", required=True, help="新库实时导出 JSONL")
    sk.add_argument("--key-columns", required=True, help="逗号分隔主键列，如 jti 或 scope,owner_id")
    sk.set_defaults(fn=cmd_key_subset)
    sv = sub.add_parser("snapshot-view", help="快照 JSONL + mapping → 导入后的期望视图 JSONL（verify [3]）")
    sv.add_argument("--manifest", required=True)
    sv.add_argument("--dataset", required=True)
    sv.add_argument("--snapshot", required=True, help="快照 JSONL（旧库侧原值）")
    sv.add_argument("--mapping", default="", help="字段映射 JSON（与 import 用同一份文件）")
    sv.add_argument("--out", required=True)
    sv.set_defaults(fn=cmd_snapshot_view)


    sa = sub.add_parser("audit-sql", help="生成迁移审计记录 INSERT SQL")
    sa.add_argument("--run-id", required=True)
    sa.add_argument("--phase", required=True)
    sa.add_argument("--dataset", default="")
    sa.add_argument("--rows", default="0")
    sa.add_argument("--actor", default="migration")
    sa.add_argument("--detail", default="")
    sa.set_defaults(fn=cmd_audit_sql)

    args = p.parse_args(argv)
    return args.fn(args)


if __name__ == "__main__":
    sys.exit(main())
