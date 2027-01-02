#!/bin/bash
set -e

# ── 将 Validator 写入创世文件 validators 数组（整体替换，所有节点字节一致）──
# 两种模式（互斥）:
#   单条:   ./hack/update-genesis-validator.sh <ADDRESS> <PUBKEY> [--power 10] [--name node0]
#   批量:   ./hack/update-genesis-validator.sh --from-nodes [--nodes DIR...]
#           从各节点目录的 token_chain_data/config/priv_validator_key.json 自动收集
#           address/pub_key，一次写入全部 validators（name 默认取目录名 nodeN）
#   --nodes/-n 两种模式通用；缺省为 cache/node{0,1,2}。

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PROJECT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

# ── 解析参数 ──
ADDRESS=""
PUBKEY=""
POWER="10"
NAME=""
FROM_NODES=0
NODES=()

while [[ $# -gt 0 ]]; do
    case "$1" in
        --power)
            POWER="$2"; shift 2 ;;
        --name)
            NAME="$2"; shift 2 ;;
        --from-nodes)
            FROM_NODES=1; shift ;;
        --nodes|-n)
            shift
            while [[ $# -gt 0 && ! "$1" =~ ^-- ]]; do
                NODES+=("$1"); shift
            done
            ;;
        --help|-h)
            echo "用法: $0 [选项] <ADDRESS> <PUBKEY>"
            echo "      $0 --from-nodes [选项]"
            echo ""
            echo "选项:"
            echo "  --power N          validator power (默认 10；按现有链惯例以字符串写入)"
            echo "  --name NAME        validator 名称 (默认空；--from-nodes 时默认取目录名 nodeN)"
            echo "  --from-nodes       批量模式：从各节点 priv_validator_key.json 收集并一次写入全部 validators"
            echo "  -n, --nodes DIR... 指定节点目录列表（缺省 cache/node{0,1,2}）"
            echo ""
            echo "示例:"
            echo "  $0 79F5D697DB70EA1C76A5C1ED988A8A3D033535D7 XiBiWNpiWaxoFSGHdXeQIR9uzqK1QNZd0pGhMQJofRw="
            echo "  $0 --from-nodes --nodes /path/node0 /path/node1 /path/node2"
            exit 0
            ;;
        *)
            if [[ -z "$ADDRESS" ]]; then
                ADDRESS="$1"
            elif [[ -z "$PUBKEY" ]]; then
                PUBKEY="$1"
            else
                echo "ERROR: 多余参数: $1"
                exit 1
            fi
            shift
            ;;
    esac
done

# ── 默认节点目录 ──
if [[ ${#NODES[@]} -eq 0 ]]; then
    NODES=("$PROJECT_DIR/cache/node0" "$PROJECT_DIR/cache/node1" "$PROJECT_DIR/cache/node2")
fi

# ── 校验 ──
if [[ "$FROM_NODES" == "1" && ( -n "$ADDRESS" || -n "$PUBKEY" ) ]]; then
    echo "ERROR: --from-nodes 与位置参数 <ADDRESS> <PUBKEY> 互斥"
    exit 1
fi
if [[ "$FROM_NODES" != "1" && ( -z "$ADDRESS" || -z "$PUBKEY" ) ]]; then
    echo "ERROR: 缺少 Address 或 PubKey（或使用 --from-nodes 批量收集）"
    echo "用法: $0 <ADDRESS> <PUBKEY> | $0 --from-nodes"
    exit 1
fi

echo "========================================"
echo " 更新创世文件 validators"
echo "========================================"
if [[ "$FROM_NODES" == "1" ]]; then
    echo "  模式    : --from-nodes（从 priv_validator_key.json 收集，一次写入）"
else
    echo "  Address : $ADDRESS"
    echo "  PubKey  : $PUBKEY"
fi
echo "  Power   : $POWER"
echo "  Name    : ${NAME:-<自动>}"
echo "  节点目录:"
for node in "${NODES[@]}"; do
    echo "    - $node"
done
echo ""

ADDRESS="$ADDRESS" PUBKEY="$PUBKEY" POWER="$POWER" NAME="$NAME" FROM_NODES="$FROM_NODES" \
python3 - "${NODES[@]}" <<'PYEOF'
import json, os, sys

addr = os.environ["ADDRESS"]
pub = os.environ["PUBKEY"]
power = os.environ["POWER"]          # 按现有链惯例以字符串写入
name = os.environ["NAME"]
from_nodes = os.environ["FROM_NODES"] == "1"
nodes = sys.argv[1:]

# ── 构造 validators 数组 ──
entries = []
if from_nodes:
    for n in nodes:
        pk_path = os.path.join(n, "token_chain_data", "config", "priv_validator_key.json")
        if not os.path.isfile(pk_path):
            print(f"  SKIP(无 priv_validator_key): {pk_path}")
            continue
        with open(pk_path) as f:
            pk = json.load(f)
        entries.append({
            "address": pk["address"],
            "pub_key": {"type": pk["pub_key"]["type"], "value": pk["pub_key"]["value"]},
            "power": power,
            "name": name or os.path.basename(os.path.normpath(n)),
        })
else:
    entries = [{
        "address": addr,
        "pub_key": {"type": "tendermint/PubKeyEd25519", "value": pub},
        "power": power,
        "name": name,
    }]

if not entries:
    print("ERROR: 未收集到任何 validator（检查 --nodes 目录）")
    sys.exit(1)

# ── 整体替换写入所有节点（同一份 entries → 各节点 genesis 字节一致）──
for n in nodes:
    genesis = os.path.join(n, "token_chain_data", "config", "genesis.json")
    if not os.path.isfile(genesis):
        print(f"  SKIP: {genesis} 不存在")
        continue
    with open(genesis) as f:
        data = json.load(f)
    data["validators"] = entries
    with open(genesis, "w") as f:
        json.dump(data, f, indent=2)
        f.write("\n")
    print(f"  updated: {genesis} ({len(entries)} validators)")
PYEOF

echo ""
echo "全部完成！"
