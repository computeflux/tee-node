#!/bin/bash
# v2 测试链追加节点：基于 cache/node0/token_chain_data/config/genesis.json 生成 node1/node2 配置。
# v2 版本：节点编号取参数，产物直接写进 cache/node<N>/token_chain_data，
# 共享同一创世块，node_key / priv_validator_key 各自独立生成。
#
# ⚠️ 覆盖 cache/node<N>/token_chain_data/config/{genesis,node_key,priv_validator_key}.json 与
#    data/priv_validator_state.json（不动已密封的 p2p_node_key.sealed / validator_dkg_key.sealed）。
#    如需全量重置，用 ./hack/node-v2-deploy-docker.sh all --fresh。
#
# 用法: ./hack/chain_v2_gen_node.sh <N>     # N = 1..9（node0 请用 hack/chain_v2_init.sh）

set -e

SOURCE="$0"
while [ -h "$SOURCE" ]; do
    DIR="$(cd -P "$(dirname "$SOURCE")" && pwd)"
    SOURCE="$(readlink "$SOURCE")"
    [[ $SOURCE != /* ]] && SOURCE="$DIR/$SOURCE"
done
SCRIPT_DIR="$(cd -P "$(dirname "$SOURCE")" && pwd)"
PROJECT_DIR="$(cd -P "${SCRIPT_DIR}/.." && pwd)"
CACHE_DIR="${PROJECT_DIR}/cache"

NODE_N="${1:-}"
if [ -z "$NODE_N" ]; then
    echo "错误: 需要节点编号，例: ./hack/chain_v2_gen_node.sh 1"
    exit 1
fi
case "$NODE_N" in
    ''|*[!0-9]*) echo "错误: 节点编号必须是数字（例: 1 / 2）"; exit 1 ;;
esac
if [ "$NODE_N" -eq 0 ]; then
    echo "错误: node0 是创世种子节点，请用 ./hack/chain_v2_init.sh 初始化"
    exit 1
fi

SEED_DATA="${CACHE_DIR}/node0/token_chain_data"
GENESIS_SRC="${SEED_DATA}/config/genesis.json"
NODE_OUTPUT="${CACHE_DIR}/node${NODE_N}/token_chain_data"

# 查找 cometbft
COMETBFT=""
if cand=$(command -v cometbft 2>/dev/null) && [ -x "$cand" ]; then
    COMETBFT="$cand"
elif [ -x "$HOME/go/bin/cometbft" ]; then
    COMETBFT="$HOME/go/bin/cometbft"
elif [ -x "/usr/local/bin/cometbft" ]; then
    COMETBFT="/usr/local/bin/cometbft"
elif [ -x "/usr/bin/cometbft" ]; then
    COMETBFT="/usr/bin/cometbft"
fi
if [ -z "$COMETBFT" ]; then
    echo "错误: 未找到 cometbft 命令"
    exit 1
fi

if [ ! -f "$GENESIS_SRC" ]; then
    echo "错误: 未找到创世配置 ${GENESIS_SRC}"
    echo "请先运行 ./hack/chain_v2_init.sh 初始化 node0"
    exit 1
fi

echo "=== 生成新节点配置 (v2 node${NODE_N}) ==="
echo "创世区块: ${GENESIS_SRC}"
echo "输出目录: ${NODE_OUTPUT}"
echo ""

# 初始化新节点（生成 node_key、priv_validator_key 等）
echo "生成节点密钥..."
mkdir -p "$NODE_OUTPUT"
"$COMETBFT" init --home "$NODE_OUTPUT"

# 用 node0 的 genesis.json 覆盖（cometbft init 会写自己的 genesis，必须后置覆盖）
echo "应用创世区块..."
cp -f "$GENESIS_SRC" "${NODE_OUTPUT}/config/genesis.json"

echo ""
echo "=== 完成 ==="
echo "已生成 ${NODE_OUTPUT}/"
echo "  config/genesis.json     (来自 node0)"
echo "  config/node_key.json"
echo "  config/priv_validator_key.json"
echo "  data/priv_validator_state.json"
echo ""
echo "提示：多 validator 组网需把各节点 priv_validator_key.json 的 pub_key 收齐写进"
echo "      node0 genesis 的 validators（./hack/update-genesis-validator.sh --nodes <node0/1/2 目录> ...），"
echo "      再同步给其余节点并重启链。"
