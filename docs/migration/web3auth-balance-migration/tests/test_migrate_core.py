"""Web3Auth + 余额迁移脚本单测（pytest，stdlib only）。

覆盖验收标准：
  * 清单校验 / 导出 SQL 生成（列序 + 谓词参数化 + 主键排序）
  * TSV → JSONL（NULL → null，列数校验）
  * 导入 SQL：幂等 ODKU（冲突 no-op 不覆盖）+ 字段映射（含 mapping 结构校验）+ 批处理
  * key_subset 上界校验（黑名单/会话「快照 keys ⊆ 新库 keys」，漏迁检出）
  * 三方余额对账：零差异 / 余额差异 / 缺行 / 链上比对 / 流水重放聚合
  * 审计 SQL 生成（迁移全程留痕）
运行：cd apps/tee-node/docs/migration/web3auth-balance-migration && python3 -m pytest tests -q
"""
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
DOC_DIR = os.path.dirname(HERE)
SCRIPTS = os.path.join(DOC_DIR, "scripts")
FIXTURES = os.path.join(HERE, "fixtures")
sys.path.insert(0, SCRIPTS)

from migrate_core import (  # noqa: E402
    export_sql,
    key_subset_check,
    validate_mapping,
    import_sql,
    ledger_delta_by_actor,
    load_balances,
    load_chain_balances,
    load_ledger,
    load_manifest,
    reconcile,
    render_where,
    tsv_to_rows,
)


def _manifest():
    return load_manifest(os.path.join(DOC_DIR, "migration.manifest.json"))


def _mapping():
    return json.load(open(os.path.join(DOC_DIR, "mapping.example.json"), encoding="utf-8"))


# ---- manifest ----

def test_manifest_loads_and_validates():
    m = _manifest()
    names = [d["name"] for d in m["datasets"]]
    for expect in ("users", "refresh_tokens", "token_blacklist", "balances", "points_ledger"):
        assert expect in names
    for d in m["datasets"]:
        assert set(d["key_columns"]) <= set(d["columns"])


def test_manifest_rejects_bad_key_column(tmp_path):
    bad = {"datasets": [{"name": "x", "table": "t", "source": "mysql",
                         "key_columns": ["nope"], "columns": ["id"], "where": "1=1"}]}
    p = tmp_path / "m.json"
    p.write_text(json.dumps(bad))
    try:
        load_manifest(str(p))
        assert False, "should raise"
    except ValueError as e:
        assert "key column" in str(e)


def test_render_where_substitutes_params():
    assert render_where("expires_at > '{cutoff}'", {"cutoff": "2026-11-12 03:00:00"}) == \
        "expires_at > '2026-11-12 03:00:00'"


def test_render_where_rejects_empty_injection_and_unreplaced():
    # 空值（会让 `expires_at > ''` 静默导出 0 行）/ 含引号（破坏 SQL）/ 未替换占位符 → 全部拒绝
    for bad in ("", "2026-11-12 03:00:00' OR 1=1 --", "x' y", "not-a-date", "{cutoff}"):
        try:
            render_where("expires_at > '{cutoff}'", {"cutoff": bad})
            assert False, f"should reject {bad!r}"
        except SystemExit:
            pass


def test_plan_cli_requires_datetime_params():
    # cutoff 缺失（argparse required）与格式非法（render_where 校验）都必须失败：
    # 防止默认空串渲染成 `expires_at > ''` 静默导出 0 行。
    r = subprocess.run(
        [sys.executable, os.path.join(SCRIPTS, "migrate_core.py"), "plan",
         "--manifest", os.path.join(DOC_DIR, "migration.manifest.json")],
        capture_output=True, text=True)
    assert r.returncode != 0
    r = subprocess.run(
        [sys.executable, os.path.join(SCRIPTS, "migrate_core.py"), "plan",
         "--manifest", os.path.join(DOC_DIR, "migration.manifest.json"),
         "--cutoff", "", "--audit_since", "2026-01-01 00:00:00"],
        capture_output=True, text=True)
    assert r.returncode != 0 and "DATETIME" in (r.stderr + r.stdout)


# ---- export ----

def test_export_sql_columns_order_and_where():
    m = _manifest()
    stmts = export_sql(m, {"cutoff": "2026-11-12 03:00:00", "audit_since": "2026-01-01 00:00:00"})
    assert len(stmts) == len(m["datasets"])
    users = stmts[0]
    assert users.startswith("SELECT `id`, `idp`, `idp_subject`")
    assert "ORDER BY `id`" in users
    rt = next(s for s in stmts if "`device`" in s)
    assert "expires_at > '2026-11-12 03:00:00'" in rt


def test_tsv2jsonl_null_and_batch_escapes(tmp_path):
    """--batch（无 --raw）把值内 \t/\n/\r/\0/\x1a 转成反斜杠转义：每条记录恰好一行，
    字段数恒等于列数；NULL 是字面 \\N → None。"""
    rows = tsv_to_rows(["scope", "owner_id", "balance", "reserved"],
                       ["merchant\tA\t1500\t500", "buyer\tB\t300\t\\N"])
    assert rows[0] == {"scope": "merchant", "owner_id": "A", "balance": "1500", "reserved": "500"}
    assert rows[1]["reserved"] is None
    # 值内换行以字面 \n 形态到达（不拆行）→ 一行一记录；JSONL 存**还原后的真实值**
    # （与 import 侧 _sqlval 的「真实值 → MySQL 字面量」转义互逆：导出→导入往返恒等）
    rows = tsv_to_rows(["id", "name"], ["U1\tline1\\nline2"])
    assert rows == [{"id": "U1", "name": "line1\nline2"}]
    try:
        tsv_to_rows(["a", "b"], ["only_one"])
        assert False, "should raise"
    except SystemExit as e:
        assert "fields" in str(e) and "--raw" in str(e)  # 报错带表头与 --raw 线索


def test_export_sql_uses_batch_only(tmp_path):
    """export_snapshot.sh 的 mysql 调用必须只用 --batch（不带 --raw）：
    --raw 关闭 --batch 的输出转义，含换行/制表符的文本列会拆行导致导出硬失败。"""
    sh = open(os.path.join(SCRIPTS, "export_snapshot.sh"), encoding="utf-8").read()
    assert '"--batch"' in sh
    assert '"--raw"' not in sh, "export 不得用 --raw（关闭转义 → 拆行 → 字段数不匹配）"


def test_verify_sample_coalesces_all_concat_ws_args():
    """CONCAT_WS 跳过 NULL 参数：idp/email/status 必须全部 COALESCE，
    否则社交登录（无 email）用户每个都误报 FAIL [3]。"""
    sh = open(os.path.join(SCRIPTS, "verify_migration.sh"), encoding="utf-8").read()
    for line in sh.splitlines():
        if "CONCAT_WS" in line:
            assert "COALESCE(idp,'')" in line
            assert "COALESCE(email,'')" in line
            assert "COALESCE(wallet_addr,'')" in line
            assert "COALESCE(CAST(status AS CHAR),'')" in line
            # 不允许出现裸列名参数（idp / email / status 直接进 CONCAT_WS）
            inner = line.split("CONCAT_WS('|',", 1)[1]
            for bare in ("idp,", "email,", ",status"):
                assert bare not in inner.replace("COALESCE(idp,'')", "").replace(
                    "COALESCE(email,'')", "").replace("COALESCE(CAST(status AS CHAR),'')", "")


def test_tsv2jsonl_cli(tmp_path):
    out = tmp_path / "out.jsonl"
    r = subprocess.run(
        [sys.executable, os.path.join(SCRIPTS, "migrate_core.py"), "tsv2jsonl",
         "--tsv", os.path.join(FIXTURES, "balances.tsv"), "--out", str(out)],
        capture_output=True, text=True)
    assert r.returncode == 0, r.stderr
    rows = [json.loads(l) for l in out.read_text(encoding="utf-8").splitlines() if l.strip()]
    assert len(rows) == 4
    assert rows[2]["reserved"] is None  # \N → null


# ---- import ----

def _rows_by_dataset():
    # idp_subject / wallet_addr 用 mapping.example.json 的旧值：import_sql 应把它们改写成新值
    users = [{"id": "01USERAAA", "idp": "web3auth",
              "idp_subject": "web3auth|eip155:1:0x000000000000000000000000000000000000dEaD",
              "email": "alice@old.example", "name": "Alice", "avatar": None,
              "wallet_addr": "eip155:1:0x8ba1f109551bd432803012663ec136d6262235f4",
              "status": 1, "created_at": None, "updated_at": None}]
    balances = [{"scope": r["scope"], "owner_id": r["owner_id"], "balance": r["balance"],
                 "reserved": r.get("reserved"), "updated_at": None}
                for r in json.loads("[" + ",".join(
                    open(os.path.join(FIXTURES, "old_balances.jsonl"), encoding="utf-8").read().splitlines()) + "]")]
    return {"users": users, "balances": balances}


def test_import_sql_idempotent_no_overwrite_and_maps_fields():
    """导入语句：INSERT ... ON DUPLICATE KEY UPDATE <首主键>=<首主键>——冲突行 no-op 自赋值，
    绝不覆盖新库已有行（与 INSERT IGNORE 同安全性），且 affected rows 可检测冲突。"""
    m = _manifest()
    stmts = import_sql(m, _rows_by_dataset(), _mapping())
    assert stmts, "expected statements"
    for s in stmts:
        assert s.startswith("INSERT INTO") and "ON DUPLICATE KEY UPDATE" in s
        assert "IGNORE" not in s
        # no-op 赋值用的是该数据集的首主键列
        table = s.split("INTO `", 1)[1].split("`", 1)[0]
        d = next(x for x in m["datasets"] if x["table"] == table)
        pk = d["key_columns"][0]
        assert s.rstrip(";).\n").endswith(f"`{pk}`=`{pk}`"), s[-80:]
    joined = "\n".join(stmts)
    # mapping.example.json: users.idp_subject / users.wallet_addr 旧值 → 新值（环境相关字段重写）
    assert "eip155:1:0x8ba1f109551bd432803012663ec136d6262235f4" in joined
    assert "wallet|eip155:1:0x000000000000000000000000000000000000dEaD" in joined
    assert "'web3auth|eip155:1:0x000000000000000000000000000000000000dEaD'" not in joined
    assert "`auth_users`" in joined and "`c2c_balances`" in joined


def test_import_sql_null_and_quote_escaping():
    m = _manifest()
    rows = {"users": [{"id": "U1", "idp": "email", "idp_subject": "a'b@c",
                       "email": "a'b@c", "name": None, "avatar": None,
                       "wallet_addr": None, "status": 1,
                       "created_at": None, "updated_at": None}]}
    stmt = import_sql(m, rows, {})[0]
    assert "'a\\'b@c'" in stmt   # 单引号转义
    assert "NULL" in stmt        # None → NULL


def split_top_values(src: str) -> list[str]:
    """按**顶层**逗号切分一个 VALUES 元组体（单引号字面量内的逗号/转义不参与切分）。

    测试侧自己实现（不复用生产代码）：往返恒等断言必须用独立实现解码，否则实现与断言同源、
    转义写错也测不出来。
    """
    out, cur, i, in_str = [], [], 0, False
    while i < len(src):
        c = src[i]
        if in_str:
            if c == "\\":                       # 字面量内的转义序列：整对吞掉（含 \' \" \\）
                cur.append(src[i:i + 2]); i += 2; continue
            if c == "'":
                in_str = False
            cur.append(c); i += 1; continue
        if c == "'":
            in_str = True; cur.append(c); i += 1; continue
        if c == ",":
            out.append("".join(cur).strip()); cur = []; i += 1; continue
        cur.append(c); i += 1
    out.append("".join(cur).strip())
    return out


def test_roundtrip_batch_export_to_import_sql():
    """导出→导入**往返恒等**（转义链契约）：值内 TAB/换行/CR/NUL/Ctrl-Z/反斜杠/引号，经
    mysql --batch 转义 → tsv_to_rows 还原 → JSONL → _sqlval 生成字面量后，剥掉字面量的
    MySQL 转义必须得到源值本身。修复前 tsv_to_rows 保留 \\t 字面、_sqlval 再把反斜杠加倍，
    含这些字符的列（detail JSON / name 等）会被静默双重转义改写。"""
    tricky = "a\tb\nc\rd\0e\x1af\\g'h\"i"
    header = ["id", "note", "x1", "reserved", "updated_at"]
    # mysql --batch 对 tricky 的编码由 batch_encode 按文法生成，不手抄转义串：手抄的长转义串
    # 里 "\i"（反斜杠+i）不是 mysql 转义、会整串吃掉一个字段分隔符，把字段数弄乱掩盖真问题。
    def batch_encode(s):     # 按 mysql --batch 转义文法编码一个字段值（None → 字面 \N）
        if s is None:
            return "\\N"
        table = {"\0": "\\0", "\b": "\\b", "\n": "\\n", "\r": "\\r", "\t": "\\t",
                 "\x1a": "\\Z", "\\": "\\\\", "'": "\\'", '"': '\\"'}
        return "".join(table.get(c, c) for c in s)
    enc = "\t".join([batch_encode(v) for v in
                     ("R1", tricky, "123", None, "2026-11-12 03:00:00")])
    rows = tsv_to_rows(header, [enc])
    assert len(rows) == 1
    row = rows[0]
    assert row["note"] == tricky, f"tsv_to_rows 未无损还原: {row['note']!r}"
    assert row["id"] == "R1" and row["x1"] == "123" and row["reserved"] is None
    m = _manifest()
    m["datasets"] = [dict(m["datasets"][0], name="probe", table="probe_t",
                          key_columns=["id"], columns=header)]
    stmt = import_sql(m, {"probe": [row]}, {})[0]
    tuple_src = stmt.split("VALUES\n", 1)[1].split("\nON DUPLICATE")[0].strip()
    assert tuple_src.startswith("(") and tuple_src.endswith(")"), tuple_src
    lit = split_top_values(tuple_src[1:-1])[1]   # note 的 SQL 字面量（顶层逗号切分，忽略引号内）
    assert lit.startswith("'") and lit.endswith("'"), f"note 未成为字符串字面量: {lit}"
    # 字面量里必须看到 \\n / \\r / \\0 / \\Z / \\\\ 转义形态；**TAB 是例外**：mysql 的 batch
    # 行格式以 TAB 作字段分隔符，_sqlval 不转义 \t 时含 TAB 的列会在导入侧被拆成多列 →
    # 字段数不匹配（或串列写入相邻列），所以 \t 也必须转义（与导出侧 --batch 的转义集对齐）。
    for seq in ("\\n", "\\r", "\\0", "\\Z", "\\\\"):
        assert seq in lit, f"字面量缺转义序列 {seq}: {lit}"
    assert "\t" not in lit, f"字面量内含裸 TAB（导入侧会被字段分隔符拆开）: {lit!r}"
    body = lit[1:-1]
    esc = {"t": "\t", "n": "\n", "r": "\r", "0": "\0", "Z": "\x1a", "\\": "\\",
           "'": "'", '"': '"', "b": "\b"}
    out, i = [], 0
    while i < len(body):
        if body[i] == "\\":
            out.append(esc[body[i + 1]])
            i += 2
        else:
            out.append(body[i])
            i += 1
    assert "".join(out) == tricky, f"往返不恒等: {''.join(out)!r} != {tricky!r}"


def test_sqlval_literal_backslash_n_is_not_null():
    """_sqlval 判 NULL 的顺序：真实控制字符（\0 / \x1a 单字符值）→ NULL；源值里字面的
    反斜杠+N（两字符）必须原样转义成 '\\\\N'，绝不能被当成 mysql 的 NULL 记号。"""
    m = _manifest()
    m["datasets"] = [dict(m["datasets"][0], name="probe", table="probe_t",
                          key_columns=["id"], columns=["id", "note"])]
    stmt = import_sql(m, {"probe": [{"id": "R1", "note": "\\N"}]}, {})[0]
    assert "'\\\\N'" in stmt, stmt      # 字面 \N → '\\\\N'（不是 NULL）
    stmt = import_sql(m, {"probe": [{"id": "R1", "note": None}]}, {})[0]
    assert "NULL" in stmt              # None → NULL


def test_import_sql_escapes_all_mysql_sensitive_chars():
    """完整转义集：值内真实换行不得把语句拆行；\\x1a 必须转成 \\Z（mysql 客户端把裸
    Ctrl-Z 当 EOF，会截断后续全部 SQL）；双引号/CR/NUL/反斜杠同样转义。"""
    m = _manifest()
    tricky = "li1\nli2\r\nq\"z\0end\x1a\\tail"
    rows = {"users": [{"id": "U2", "idp": "email", "idp_subject": tricky,
                       "email": "e@e", "name": tricky, "avatar": tricky,
                       "wallet_addr": None, "status": 1,
                       "created_at": None, "updated_at": None}]}
    stmts = import_sql(m, rows, {})
    stmt = next(s for s in stmts if "`auth_users`" in s)
    # 语句内部允许 manifest 生成的一个换行（VALUES\n(...)），除此之外不得出现裸控制字符
    body = stmt.split("VALUES", 1)[1]
    assert "\n" in body                      # VALUES 后固定一个换行（批内每行一条 VALUES 元组）
    for raw in ("\r", "\0", "\x1a"):
        assert raw not in stmt, f"裸控制字符 {raw!r} 未转义"
    assert "\\n" in stmt and "\\r" in stmt and "\\0" in stmt and "\\Z" in stmt
    assert '\\"' in stmt                     # 双引号转义
    assert "\\\\tail" in stmt               # 反斜杠加倍：源 \tail → SQL 字面量 \\tail

def test_import_sql_balances_noop_key_is_scope():
    """balances 主键 (scope, owner_id)：no-op 赋值必须落在 scope 上（首主键），
    保证 token_blacklist(jti)/points_ledger(id)/balances(scope) 各用各的真实主键。"""
    m = _manifest()
    for name, pk in (("balances", "scope"), ("token_blacklist", "jti")):
        d = next(x for x in m["datasets"] if x["name"] == name)
        rows = {name: [{c: "x" for c in d["columns"]}]}
        stmt = import_sql(m, rows, {})[0]
        assert stmt.rstrip().endswith(f"`{pk}`=`{pk}`;"), stmt[-80:]


def test_import_sql_batches():
    m = _manifest()
    rows = {"users": [{"id": f"U{i:04d}", "idp": "email", "idp_subject": f"u{i}",
                       "email": f"u{i}@e", "name": None, "avatar": None,
                       "wallet_addr": None, "status": 1,
                       "created_at": None, "updated_at": None} for i in range(1200)]}
    stmts = import_sql(m, rows, {}, batch=500)
    users_stmts = [s for s in stmts if "`auth_users`" in s]
    assert len(users_stmts) == 3


# ---- reconcile ----

def _fx(name):
    return os.path.join(FIXTURES, name)


def test_reconcile_zero_diff_three_way():
    old = load_balances(_fx("old_balances.jsonl"))
    new = dict(old)  # 新库 = 旧库（导入后一致）
    ledger = load_ledger(_fx("ledger.jsonl"))
    chain = load_chain_balances(_fx("chain.json"))
    users = {r["id"]: r for r in
             (json.loads(l) for l in open(_fx("users.jsonl"), encoding="utf-8") if l.strip())}
    rep = reconcile(old, new, ledger, chain, users)
    assert rep["diff_count"] == 0, rep["diffs"]
    assert rep["rows_checked"] == 4
    # merchant+escrow 同地址：3500 = 1500+2000，链上/流水双对平
    assert rep["totals"]["chain"] == 3500 * 2  # merchant + escrow 两行同地址，各计一次
    assert rep["totals"]["old"] == rep["totals"]["new"] == 3920


def test_reconcile_detects_balance_mismatch_and_missing_rows():
    old = load_balances(_fx("old_balances.jsonl"))
    new = {k: dict(v) for k, v in old.items()}
    new["buyer:01USERBBB"]["balance"] += 1          # 金额差 1
    del new["commission:platform"]                   # 新库缺行
    rep = reconcile(old, new, [], {}, {})
    kinds = {d["key"]: d["kinds"] for d in rep["diffs"]}
    assert kinds["buyer:01USERBBB"] == ["balance_mismatch"]
    assert kinds["commission:platform"] == ["missing_in_new"]
    assert rep["diff_count"] == 2


def test_reconcile_chain_mismatch_reported_per_row():
    old = load_balances(_fx("old_balances.jsonl"))
    chain = {"0x00000000000000000000000000000000000000aa": 1234}  # ≠ 1500+2000
    users = {"01USERAAA": {"wallet_addr": "0x00000000000000000000000000000000000000AA"}}
    rep = reconcile(old, dict(old), [], chain, users)
    assert rep["diff_count"] == 0  # 库间一致；链上值只作展示列
    entry = [d for d in rep["diffs"]]
    assert entry == []
    # 链上总额进 totals（供人工复核链上 vs 台账）
    assert rep["totals"]["chain"] == 1234 * 2


def test_ledger_delta_aggregation():
    agg = ledger_delta_by_actor(load_ledger(_fx("ledger.jsonl")))
    assert agg["merchant:01USERAAA"] == 1500
    assert agg["buyer:01USERBBB"] == 300
    assert agg["commission:platform"] == 120


# ---- audit ----

def test_audit_sql_generation():
    r = subprocess.run(
        [sys.executable, os.path.join(SCRIPTS, "migrate_core.py"), "audit-sql",
         "--run-id", "R-T1", "--phase", "export", "--dataset", "users",
         "--rows", "42", "--detail", '{"cutoff":"2026-11-12 03:00:00"}'],
        capture_output=True, text=True)
    assert r.returncode == 0, r.stderr
    sql = r.stdout
    assert sql.startswith("INSERT INTO `migration_audit`")
    assert "'R-T1'" in sql and "'export'" in sql and "42" in sql


def test_audit_sql_escapes_control_chars():
    """审计 detail（自由文本）里的真实换行/CR/NUL/Ctrl-Z 必须转义：
    裸换行拆行、裸 \x1a 会被 mysql 客户端当 EOF 截断后续 SQL。"""
    tricky = "note\nline2\r\rp\0nul\x1az\\" + '"q"'
    r = subprocess.run(
        [sys.executable, os.path.join(SCRIPTS, "migrate_core.py"), "audit-sql",
         "--run-id", "R-T2", "--phase", "rollback", "--rows", "0",
         "--detail", json.dumps({"note": tricky})],
        capture_output=True, text=True)
    assert r.returncode == 0, r.stderr
    sql = r.stdout.rstrip("\n")          # 语句自身的行尾换行不算裸控制字符
    assert "\n" not in sql and "\r" not in sql and "\0" not in sql and "\x1a" not in sql
    # 控制字符全部变成转义序列（NUL/Ctrl-Z 由 json.dumps 预转 \uXXXX，SQL 层原样保留，
    # 同样不会拆行、不会被当 EOF）；双引号在 SQL 层转义。
    assert "\\n" in sql and "\\r" in sql and "\\u0000" in sql and "\\u001a" in sql
    assert '\\\"' in sql


def test_plan_cli_smoke():
    r = subprocess.run(
        [sys.executable, os.path.join(SCRIPTS, "migrate_core.py"), "plan",
         "--manifest", os.path.join(DOC_DIR, "migration.manifest.json"),
         "--cutoff", "2026-11-12 03:00:00", "--audit_since", "2026-01-01 00:00:00"],
        capture_output=True, text=True)
    assert r.returncode == 0, r.stderr
    plan = json.loads(r.stdout)
    assert len(plan["export"]) == len(plan["datasets"])


def test_manifest_balances_requires_reconcile():
    """balances 主键 (scope, owner_id) + ODKU no-op：主键冲突跳过在行数对账里
    不可见，manifest 必须标 require_reconcile=true，plan 输出透传该标记。"""
    m = _manifest()
    bal = next(d for d in m["datasets"] if d["name"] == "balances")
    assert bal.get("require_reconcile") is True
    r = subprocess.run(
        [sys.executable, os.path.join(SCRIPTS, "migrate_core.py"), "plan",
         "--manifest", os.path.join(DOC_DIR, "migration.manifest.json"),
         "--cutoff", "2026-11-12 03:00:00", "--audit_since", "2026-01-01 00:00:00"],
        capture_output=True, text=True)
    assert r.returncode == 0, r.stderr
    plan = json.loads(r.stdout)
    assert next(d for d in plan["datasets"] if d["name"] == "balances")["require_reconcile"] is True


def test_manifest_reconcile_modes():
    """require_reconcile 数据集必须声明合法 reconcile_mode：balances=balance（逐行余额），
    refresh_tokens / token_blacklist=key_subset（主键集合上界校验）；plan 输出透传。"""
    m = _manifest()
    expect = {"balances": "balance", "refresh_tokens": "key_subset", "token_blacklist": "key_subset"}
    for name, mode in expect.items():
        d = next(x for x in m["datasets"] if x["name"] == name)
        assert d.get("require_reconcile") is True, name
        assert d.get("reconcile_mode") == mode, name
    r = subprocess.run(
        [sys.executable, os.path.join(SCRIPTS, "migrate_core.py"), "plan",
         "--manifest", os.path.join(DOC_DIR, "migration.manifest.json"),
         "--cutoff", "2026-11-12 03:00:00", "--audit_since", "2026-01-01 00:00:00"],
        capture_output=True, text=True)
    assert r.returncode == 0, r.stderr
    plan = json.loads(r.stdout)
    for name, mode in expect.items():
        assert next(d for d in plan["datasets"] if d["name"] == name)["reconcile_mode"] == mode


def test_key_subset_check():
    """key_subset：漏 key（黑名单少带）→ missing_count>0；子集/超集 → 0；多列主键逐列比对。"""
    snap = [{"jti": "a"}, {"jti": "b"}, {"jti": "c"}]
    live = [{"jti": "a"}, {"jti": "c"}, {"jti": "z"}]
    r = key_subset_check(snap, live, ["jti"])
    assert r["missing_count"] == 1 and r["missing_sample"] == [["b"]]
    assert key_subset_check(snap, snap + [{"jti": "z"}], ["jti"])["missing_count"] == 0
    # 多列主键：(scope, owner_id) 元组比对，scope 相同 owner 不同不能算命中
    snap2 = [{"scope": "merchant", "owner_id": "u1"}, {"scope": "escrow", "owner_id": "u1"}]
    live2 = [{"scope": "merchant", "owner_id": "u1"}, {"scope": "escrow", "owner_id": "u2"}]
    r2 = key_subset_check(snap2, live2, ["scope", "owner_id"])
    assert r2["missing_count"] == 1 and r2["missing_sample"] == [["escrow", "u1"]]


def test_validate_mapping_accepts_example_and_rejects_bad_shapes():
    """example mapping 必须通过校验；未声明 rewrite_columns 的列、多套一层的结构直接报错——
    键名对不上时 rewrite_row 会静默不生效，必须在生成 SQL 前拒绝。"""
    m = _manifest()
    validate_mapping(m, _mapping())  # example 不抛异常
    for bad in (
        {"refresh_tokens.token_hash": {"a": "b"}},        # 未声明 rewrite_columns
        {"balances.balance": {"1": "2"}},                 # 同上（余额列不允许映射）
        {"users": {"field_values": {"a": "b"}}},          # 多套一层
        {"users.wallet_addr": "flat-string"},             # value 非 dict
        {"nonexistent.col": {"a": "b"}},                  # 未知数据集
    ):
        try:
            validate_mapping(m, bad)
            raise AssertionError(f"should reject: {bad}")
        except ValueError:
            pass


def test_verify_migration_mandatory_reconcile_no_silent_skip():
    """verify [4]：manifest 标了 require_reconcile=balances 时，未传 --old-bal/--new-bal
    且新库余额快照导出失败（离线/连不上库）→ 必须 FAIL（不允许 SKIP）。"""
    d = tempfile.mkdtemp()
    raw = os.path.join(d, "raw")
    os.makedirs(raw)
    # [3] 抽样依赖 users.jsonl：空文件 → skip；其余数据集补齐避免无关噪声
    manifest = load_manifest(os.path.join(DOC_DIR, "migration.manifest.json"))
    for ds in manifest["datasets"]:
        src = {"balances": "old_balances.jsonl", "users": "users.jsonl",
               "points_ledger": "ledger.jsonl"}.get(ds["name"])
        dst = os.path.join(raw, ds["name"] + ".jsonl")
        if src:
            shutil.copy(os.path.join(FIXTURES, src), dst)
        else:
            open(dst, "w").close()
    json.dump({"run_id": "R-T9", "cutoff": "2026-11-12 03:00:00", "datasets": [], "sha256": {}},
              open(os.path.join(d, "snapshot.meta.json"), "w", encoding="utf-8"))
    r = subprocess.run(
        ["bash", os.path.join(SCRIPTS, "verify_migration.sh"), "--snapshot-dir", d],
        capture_output=True, text=True, cwd=DOC_DIR)
    out = r.stdout + r.stderr
    # [4] 逐数据集输出 "[4] <dataset> (<mode>): ..."；require_reconcile 的数据集
    # （balances/refresh_tokens/token_blacklist）必须全部出现且为 PASS/FAIL，绝不允许 SKIP
    lines4 = [l for l in out.splitlines() if "[4] " in l]
    for ds in ("balances", "refresh_tokens", "token_blacklist"):
        hit = [l for l in lines4 if f"[4] {ds} " in l]
        assert hit and all(not l.startswith("SKIP") for l in hit), \
            f"require_reconcile={ds} 时 [4] 不允许 SKIP: {hit}"
    assert r.returncode != 0  # 离线环境必 FAIL（连库项同样 FAIL），绝非 ALL PASS


def test_all_scripts_clean_container_credentials():
    """R15：export/import/**verify** 三个脚本的 EXIT trap 必须同时删宿主临时凭据文件与容器内
    /tmp/mig.cnf——cp 进容器的副本不删就是永久明文口令残留（任何后续 exec 可读）。verify 曾只
    删宿主侧，验收每跑一次就在 mysql 容器里留一份 0644 明文口令。"""
    for script in ("export_snapshot.sh", "import_snapshot.sh", "verify_migration.sh"):
        sh = open(os.path.join(SCRIPTS, script), encoding="utf-8").read()
        m = re.search(r"cleanup\(\) \{\n((?:.*\n)*?)\}", sh)
        assert m, f"{script}: 未找到多行 cleanup()（EXIT trap 清理函数）"
        assert "rm -f \"$DEFAULTS_FILE\"" in m.group(1), f"{script}: cleanup 未删宿主临时凭据文件"
        assert re.search(r"exec -T mysql rm -f /tmp/mig\.cnf", m.group(1)), \
            f"{script}: cleanup 未删容器内 /tmp/mig.cnf（明文口令残留）"
        assert "trap cleanup EXIT" in sh, f"{script}: cleanup 未挂到 EXIT trap"


def test_import_atomicity_uses_explicit_transaction():
    """原子性 = autocommit=0 + 显式 START TRANSACTION ... COMMIT（脚本在 import.sql 前后注入）。
    ⚠️ 那个「会话完成类型」系统变量在 MySQL/MariaDB 的 mysql CLI 里都不可用：MySQL 8.0 已移除
    （ERROR 1193 Unknown system variable），MariaDB 只接受 NO_CHAIN/CHAIN/RELEASE（ROLLBACK
    是非法取值，--init-command 解析失败 → mysql 退出 → import 一步都跑不起来）。"""
    sh = open(os.path.join(SCRIPTS, "import_snapshot.sh"), encoding="utf-8").read()
    assert "completion_type" not in sh, "该变量在 MySQL/MariaDB 都不可用，原子性只走显式事务"
    assert "autocommit=0" in sh and "--init-command" in sh
    assert "START TRANSACTION" in sh and "COMMIT;" in sh, "缺显式事务边界 = 逐条提交，非全成全败"
    for doc in ("README.md", "ROLLBACK.md"):
        t = open(os.path.join(DOC_DIR, doc), encoding="utf-8").read()
        assert "completion_type" not in t, f"{doc} 仍在用该变量描述原子性（两处数据库都不支持）"


def test_export_exports_allow_empty_critical_escape_hatch():
    """MIG_ALLOW_EMPTY_CRITICAL 逃生阀必须进脚本进程环境：内嵌 Python 用 os.environ.get()
    读取，而「VAR=1 bash export_snapshot.sh」前缀式传参只把变量给调用方 shell——脚本不
    export 就静默失效，关键数据集 0 行仍硬失败，且失败提示让运维用同一条不生效的命令（死循环）。"""
    sh = open(os.path.join(SCRIPTS, "export_snapshot.sh"), encoding="utf-8").read()
    # 抓取 export MIG_SCRIPTS_DIR=... 语句（含反斜杠续行），到首个非续行行为止
    m = re.search(r"export MIG_SCRIPTS_DIR=(?:\\\n|[^\n])+", sh)
    assert m, "未找到 MIG_SCRIPTS_DIR 的 export 语句"
    assert "MIG_ALLOW_EMPTY_CRITICAL" in m.group(0), \
        "MIG_ALLOW_EMPTY_CRITICAL 未随 export 进入脚本进程环境（逃生阀对前缀式传参失效）"
    assert 'MIG_ALLOW_EMPTY_CRITICAL="${MIG_ALLOW_EMPTY_CRITICAL:-}"' in m.group(0), \
        "export 必须保留外部传值且未传时为空（\"\${VAR:-}\" 形态，set -u 下安全）"


def test_export_clock_check_gates_cutoff_skew():
    """R13：export 内嵌时钟检查段（从脚本源码抽出直接执行，stub mysql_batch）——
    cutoff 与 DB NOW() 偏移 >120s 必须非零退出；对齐则通过；显式 --cutoff
    （MIG_CUTOFF_EXPLICIT=1）放行；查询输出异常（无法验证）必须拒绝导出，绝不静默跳过检查。"""
    src = open(os.path.join(SCRIPTS, "export_snapshot.sh"), encoding="utf-8").read()
    body = re.search(r"cat > \"\$EXPORT_PY\" <<'PYEOF'\n(.*?)\nPYEOF\n", src, re.S).group(1)
    clock = body.split("summary = []")[0]
    # 时钟检查段 = mysql_batch 定义之前注入 stub、从 hdr = mysql_batch(...) 起执行
    pre, post = clock[:clock.index("def mysql_batch")], clock[clock.index("hdr = mysql_batch"):]
    # stub 从环境变量读 mysql_batch 返回值；argv[2] = cutoff；manifest 路径绝对化。
    # MIG_TEST_DB_OUT 喂**完整 --batch 输出**（第 1 行是列名表头，第 2 行是数据行），与真实
    # mysql_batch（--batch 未加 -N）的返回形态一致：只喂数据行会掩盖「解析取错行」这类错位。
    stub = (
        "import sys, os\n"
        "os.environ['MIG_SCRIPTS_DIR'] = os.path.abspath(sys.argv[1])\n"
        "sys.argv = ['x', os.path.abspath(sys.argv[2]), '/tmp/raw', sys.argv[3], "
        "'1970-01-01 00:00:00', 'docker-compose.yml']\n"
        "def mysql_batch(sql):\n    return os.environ['MIG_TEST_DB_OUT']\n"
    )
    pre = pre.replace("manifest_path, raw_dir, cutoff, audit_since, compose_file = sys.argv[1:6]",
                      "raw_dir, cutoff, audit_since, compose_file = sys.argv[2:6]")
    pre = pre.replace("sys.path.insert(0, os.environ[\"MIG_SCRIPTS_DIR\"])", "")
    # 时钟检查段只用 os/subprocess/SystemExit：把 migrate_core 的导入整行替换成桩，这样脚本
    # 内嵌段**新增导入**（如 unescape_batch）时不会让本测试静默拿到不存在的名字而炸在导入上。
    pre = re.sub(r"^from migrate_core import .*$",
                 "export_sql = tsv_to_rows = unescape_batch = None  # 时钟检查段不使用", pre,
                 flags=re.M)

    def run(db_out, explicit="0"):
        script = stub + pre + post
        env = dict(os.environ, MIG_CUTOFF_EXPLICIT=explicit, MIG_TEST_DB_OUT=db_out)
        return subprocess.run(
            [sys.executable, "-", SCRIPTS, os.path.join(DOC_DIR, "migration.manifest.json"),
             "2026-11-12 03:00:00"],
            input=script, capture_output=True, text=True, env=env, cwd=DOC_DIR)

    HDR = "@@session.time_zone\tNOW()\n"      # mysql --batch 未加 -N：首行是列名表头
    r = run(HDR + "SYSTEM\t2026-11-12 03:00:30\n")
    assert r.returncode == 0 and "clock check ok" in r.stdout
    r = run(HDR + "SYSTEM\t2026-11-12 11:00:00\n")   # 容器 UTC+8 vs cutoff UTC：偏 8h
    assert r.returncode != 0 and "FAIL: cutoff=" in r.stderr
    r = run(HDR + "SYSTEM\t2026-11-12 11:00:00\n", explicit="1")  # 显式 --cutoff：运维放行
    assert r.returncode == 0 and "FAIL" not in r.stderr + r.stdout
    r = run(HDR)                            # 只有表头（查询失败被吞）= 无法验证 → 拒绝导出
    assert r.returncode != 0 and "时钟检查查询异常" in r.stderr
    r = run("weird\n")                      # 输出畸形（单行单列）：同样拒绝导出
    assert r.returncode != 0 and "时钟检查查询异常" in r.stderr


def test_import_conflict_check_detects_hard_conflicts():
    """import 内嵌冲突检测段（从脚本源码抽出直接执行）：ODKU 自赋值下 affected rows < 批内
    行数 = 有主键冲突行被跳过。require_reconcile 数据集（balances）冲突 → hard 非空（import
    必须硬失败）；普通数据集（users）冲突只进 conflicts；全插入 → 两者皆空；import.log 与
    语句数对不上 → checked=false（降级为 WARN，不猜数）。"""
    src = open(os.path.join(SCRIPTS, "import_snapshot.sh"), encoding="utf-8").read()
    seg = re.search(r"cat > \"\$CONFLICT_PY\" <<'PYEOF'\n(.*?)\nPYEOF\n", src, re.S).group(1)
    manifest = _manifest()
    rows = {"users": [{"id": "u1", "idp_subject": "x", "wallet_addr": None}],
            "token_blacklist": [{"jti": "j1"}],
            "balances": [{"scope": "m", "owner_id": "u1", "balance": 5, "reserved": 0}]}
    with tempfile.TemporaryDirectory() as d:
        sql_p, log_p = os.path.join(d, "import.sql"), os.path.join(d, "import.log")
        stmts = import_sql(manifest, rows, {})
        open(sql_p, "w", encoding="utf-8").write("\n".join(stmts) + "\n")
        tables = [re.match(r"INSERT INTO `([^`]+)`", x).group(1) for x in stmts]

        def run(oks):
            open(log_p, "w", encoding="utf-8").write(
                "\n".join(f"Query OK, {n} rows affected" for n in oks) + "\n")
            r = subprocess.run([sys.executable, "-", os.path.join(DOC_DIR, "migration.manifest.json"),
                                sql_p, log_p], input=seg, capture_output=True, text=True, cwd=DOC_DIR)
            assert r.returncode == 0, r.stderr
            return json.loads(r.stdout)

        res = run([1, 1, 1])                       # 全部插入
        assert res["checked"] and res["conflicts"] == [] and res["hard"] == []
        res = run([1, 1, 0])                       # balances（require_reconcile）冲突
        assert res["hard"] == [{"table": "c2c_balances", "expected": 1, "inserted": 0, "skipped": 1}]
        res = run([0, 1, 1])                       # users（普通数据集）冲突：仅告警级
        assert res["conflicts"] and not res["hard"]
        res = run([1, 1])                          # Query OK 行数 != 语句数 → 不可用降级
        assert res["checked"] is False and "reason" in res


def test_migrate_balances_cli_zero_diff():
    """验收标准：对账脚本在测试环境跑通、零差异（exit 0 + ZERO-DIFF）。"""
    r = subprocess.run(
        [sys.executable, os.path.join(SCRIPTS, "migrate_balances.py"),
         "--old", _fx("old_balances.jsonl"), "--new", _fx("old_balances.jsonl"),
         "--ledger", _fx("ledger.jsonl"), "--chain", _fx("chain.json"),
         "--users", _fx("users.jsonl")],
        capture_output=True, text=True)
    assert r.returncode == 0, r.stderr + r.stdout
    assert "RESULT: ZERO-DIFF" in r.stdout


def test_reconcile_empty_snapshot_is_not_zero_diff(tmp_path):
    """空快照 ≠ 零差异：两侧都没有余额行时 diff_count 恒为 0，若只认 diff_count 会给出
    ZERO-DIFF 假 PASS（verify [4] 的 balance 模式在新库导出为空文件时就会踩到）。"""
    empty = tmp_path / "empty.jsonl"
    empty.write_text("", encoding="utf-8")
    r = subprocess.run(
        [sys.executable, os.path.join(SCRIPTS, "migrate_balances.py"),
         "--old", str(empty), "--new", str(empty)],
        capture_output=True, text=True)
    assert r.returncode != 0, "空快照必须非零退出（不能是 ZERO-DIFF）"
    assert "ZERO-DIFF ✅" not in r.stdout
    assert "rows_checked=0" in r.stdout and "EMPTY" in r.stdout + r.stderr
    # 有行且一致时仍是 ZERO-DIFF（本测试不能把正常判定一起废掉）
    r = subprocess.run(
        [sys.executable, os.path.join(SCRIPTS, "migrate_balances.py"),
         "--old", _fx("old_balances.jsonl"), "--new", _fx("old_balances.jsonl")],
        capture_output=True, text=True)
    assert r.returncode == 0 and "RESULT: ZERO-DIFF" in r.stdout


def test_verify_sample_expects_mapped_values(tmp_path):
    """verify [3] 的抽样期望值必须来自「快照 + 同一份 mapping」的视图（snapshot-view）：
    导入按 mapping 重写 users.wallet_addr / idp_subject，新库里落的是映射后的取值，拿旧快照
    原值比对必然逐行假失败。"""
    snap = tmp_path / "users.jsonl"
    snap.write_text(
        '{"id":"U1","idp":"web3auth","idp_subject":"web3auth|eip155:1:0x0000000000000000'
        '00000000000000000000dEaD","email":"a@a","name":"A","avatar":null,'
        '"wallet_addr":"0x000000000000000000000000000000000000dEaD","status":1}\n',
        encoding="utf-8")
    out_raw, out_map = tmp_path / "v_raw.jsonl", tmp_path / "v_map.jsonl"
    core = os.path.join(SCRIPTS, "migrate_core.py")
    man = os.path.join(DOC_DIR, "migration.manifest.json")
    base = [sys.executable, core, "snapshot-view", "--manifest", man,
            "--dataset", "users", "--snapshot", str(snap)]
    r = subprocess.run(base + ["--out", str(out_raw)], capture_output=True, text=True)
    assert r.returncode == 0, r.stderr
    r = subprocess.run(base + ["--mapping", os.path.join(DOC_DIR, "mapping.example.json"),
                               "--out", str(out_map)], capture_output=True, text=True)
    assert r.returncode == 0, r.stderr
    raw = json.loads(out_raw.read_text(encoding="utf-8").splitlines()[0])
    mapped = json.loads(out_map.read_text(encoding="utf-8").splitlines()[0])
    # 不传 mapping：视图 = 快照原值
    assert raw["wallet_addr"] == "0x000000000000000000000000000000000000dEaD"
    # 传 mapping：与 import 写入新库的取值一致（wallet_addr / idp_subject 都被改写）
    assert mapped["wallet_addr"] == "eip155:1:0x8ba1f109551bd432803012663ec136d6262235f4"
    assert mapped["idp_subject"].startswith("wallet|")
    assert mapped["email"] == raw["email"]        # 未声明映射的列原样保留
    # 脚本侧确实把 SNAP_VIEW（而非 raw/users.jsonl）喂给抽样，且 --mapping 进参数表
    sh = open(os.path.join(SCRIPTS, "verify_migration.sh"), encoding="utf-8").read()
    assert 'python3 - "${SNAP_VIEW:-$SNAPSHOT_DIR/raw/users.jsonl}" "$SAMPLE"' in sh
    assert "--mapping) MAPPING=\"$2\"; shift 2 ;;" in sh
