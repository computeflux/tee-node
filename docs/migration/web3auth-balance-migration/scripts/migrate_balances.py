#!/usr/bin/env python3
"""migrate_balances.py — 余额迁移对账脚本（旧库 vs 链上 vs 新库，逐条比对）。

三方数据源（JSONL / JSON，由 export_snapshot.sh 与链上抓取任务产出）：
  --old   旧库余额快照   {"scope","owner_id","balance","reserved"?}
  --new   新库余额快照   同上
  --ledger积分流水 tx_logs {"id","actor_type","actor_id","type","amount","balance_after"}
  --chain 链上余额       {"<address_lower>": wei} 或 JSONL {"address","balance"}
  --users users 快照（wallet_addr → 链上地址映射）

行引用 = "<scope>:<owner_id>"（scope ∈ merchant/escrow/buyer/commission，与 c2c KV
mbal/ebal/bbal/comm 命名空间一一对应）。链上比对只对 merchant/escrow 生效。

退出码：0 = 零差异；1 = 有差异（diff 报告见 stdout + --out JSON）。

测试环境跑法（不连库，喂三方 JSONL）：
  python3 apps/tee-node/docs/migration/web3auth-balance-migration/scripts/migrate_balances.py \
    --old tests/fixtures/old_balances.jsonl --new tests/fixtures/new_balances.jsonl \
    --ledger tests/fixtures/ledger.jsonl --chain tests/fixtures/chain.json \
    --users tests/fixtures/users.jsonl --out /tmp/recon.json
"""
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from migrate_core import main  # noqa: E402

if __name__ == "__main__":
    sys.exit(main(["reconcile"] + sys.argv[1:]))
