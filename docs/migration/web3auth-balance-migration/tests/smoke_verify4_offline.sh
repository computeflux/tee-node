#!/usr/bin/env bash
# 手工冒烟（非 CI）：verify [4] 离线 balance 对账路径——显式传齐 --old-bal/--new-bal 时
# 无库可跑：零差异 → PASS；注入 1 分差异 → FAIL。key_subset 数据集无库必 FAIL（不允许 SKIP）。
set -uo pipefail
DOC_DIR="$(cd "$(dirname "$0")/.." && pwd)"
FIX="$DOC_DIR/tests/fixtures"
d=$(mktemp -d)
mkdir -p "$d/raw"
cp "$FIX/old_balances.jsonl" "$d/raw/balances.jsonl"
cp "$FIX/old_balances.jsonl" "$d/new_bal.jsonl"
for n in users user_roles refresh_tokens token_blacklist roles permissions role_permissions points_ledger auth_audit_logs; do : > "$d/raw/$n.jsonl"; done
python3 -c "
import json; json.dump({'run_id':'R-X','cutoff':'2026-11-12 03:00:00','datasets':[],'sha256':{}}, open('$d/snapshot.meta.json','w'))"
echo "--- offline zero-diff ---"
bash "$DOC_DIR/scripts/verify_migration.sh" --snapshot-dir "$d" \
  --old-bal "$d/raw/balances.jsonl" --new-bal "$d/new_bal.jsonl" 2>&1 | grep "\[4\]"
echo "--- offline with diff (+1 on first row) ---"
python3 -c "
import json
rows=[json.loads(l) for l in open('$d/new_bal.jsonl')]
rows[0]['balance'] = rows[0]['balance'] + 1
open('$d/new_bal2.jsonl','w').write(''.join(json.dumps(r)+'\n' for r in rows))"
bash "$DOC_DIR/scripts/verify_migration.sh" --snapshot-dir "$d" \
  --old-bal "$d/raw/balances.jsonl" --new-bal "$d/new_bal2.jsonl" 2>&1 | grep "\[4\]"
rm -rf "$d"
