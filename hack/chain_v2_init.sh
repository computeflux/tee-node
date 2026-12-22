#!/bin/bash
# v2 测试链创世初始化：在 apps/tee-node/cache/node0/token_chain_data 生成创世文件
# （genesis.json、node_key.json、priv_validator_key.json、data/priv_validator_state.json）。
#
# v2 版本：产物直接写进 cache/node0 的节点数据目录，
# 不再落 `_chain_init/` 临时目录，生成后可直接被 hack/node-v2-deploy-docker.sh 挂载使用。
# node1/node2 用 hack/chain_v2_gen_node.sh 共享同一份 genesis。
#
# ⚠️ 覆盖 cache/node0/token_chain_data/config/{genesis,node_key,priv_validator_key}.json 与
#    data/priv_validator_state.json（不动已密封的 p2p_node_key.sealed / validator_dkg_key.sealed）。
#    如需全量重置，用 ./hack/node-v2-deploy-docker.sh all --fresh。
#
# 后续创世步骤（见 docs/init_chain.md）：把 runtime.wasm / sudo / validators 写进这份 genesis：
#   ./hack/update-genesis-wasm.sh "$PWD/cache/node0"
#   ./hack/update-genesis-eth.sh --nodes "$PWD/cache/node0" <ETH地址>
#   ./hack/update-genesis-validator.sh --nodes "$PWD/cache/node0" <ADDRESS> <PUBKEY>

set -e

# 获取脚本所在目录（不依赖调用时的 cwd）
SOURCE="$0"
while [ -h "$SOURCE" ]; do
    DIR="$(cd -P "$(dirname "$SOURCE")" && pwd)"
    SOURCE="$(readlink "$SOURCE")"
    [[ $SOURCE != /* ]] && SOURCE="$DIR/$SOURCE"
done
SCRIPT_DIR="$(cd -P "$(dirname "$SOURCE")" && pwd)"   # hack/
PROJECT_DIR="$(cd -P "${SCRIPT_DIR}/.." && pwd)"
CACHE_DIR="${PROJECT_DIR}/cache"

CHAIN_DATA="${CACHE_DIR}/node0/token_chain_data"

# 查找 cometbft (PATH、go/bin、常见安装路径)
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
    echo "错误: 未找到 cometbft 命令，请先安装 CometBFT"
    echo "  go install github.com/cometbft/cometbft/cmd/cometbft@latest"
    exit 1
fi

echo "=== CometBFT 区块链创世初始化 (v2 node0) ==="
echo ""

mkdir -p "$CHAIN_DATA"

echo "生成创世区块和节点密钥..."
"$COMETBFT" init --home "$CHAIN_DATA"

echo ""
echo "=== 初始化完成 ==="
echo "已生成 ${CHAIN_DATA}/config/{genesis.json,node_key.json,priv_validator_key.json}"
echo "       ${CHAIN_DATA}/data/priv_validator_state.json"
echo ""
echo "chain_id: $(python3 -c "import json;print(json.load(open('${CHAIN_DATA}/config/genesis.json'))['chain_id'])" 2>/dev/null || echo '见 genesis.json')"
echo ""
echo "下一步：给 genesis 填 runtime.wasm / sudo / validators（hack/update-genesis-*.sh、docs/init_chain.md），"
echo "       再为 node1/node2 生成共享创世的节点配置："
echo "         ./hack/chain_v2_gen_node.sh 1"
echo "         ./hack/chain_v2_gen_node.sh 2"
