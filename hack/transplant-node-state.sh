#!/usr/bin/env bash
# 状态移植（state transplant）：把一个健康节点的共识状态 + BFT 块存储移植到
# 另一个节点，用于修复「无法从创世回放重同步」的节点。
#
# 为什么需要它：本链的 genesis-resync（清数据从高度 1 回放）依赖每个历史运行时
# 版本的 WASM 都能执行对应高度的交易。但 genesis（v1）WASM 是建链时烘焙进
# genesis-v2.json 的，可能比当时提交区块的原生代码旧 → 回放历史块时走 WASM v1
# 路径会报 "unknown method" → CONSENSUS FAILURE。此时只能移植状态、跳过回放。
#
# 移植内容（全部来自 src 节点，只读）：
#   - BFT/            块存储 + 共识状态（height、round、已提交块）
#   - wetee/ 的共识作用域：_contract_* / _trie_v1_* / _appstate
# dst 节点的节点本地数据完全不动：config/（身份密钥）、DKG 份额、random_shares、
# web3auth、G_*、PersistChan 等全部保留。
#
# 用法:
#   bash hack/transplant-node-state.sh <dst> <src>     # 例: 0 1（把 node1 的状态移植给 node0）
#
# 行为:
#   1. 停止 dst 与 src 容器（pebble 锁要求 src 停止才能一致读取）
#   2. 备份 src 的 wetee + BFT 到 cache/node<src>/backup_transplant_<ts>/
#   3. 用 src 的 BFT 替换 dst 的 BFT
#   4. 用 tools/reset-node-state -copy-from 把 src 的共识作用域移植进 dst 的 wetee
#   5. 重建 dst 的 data/（删掉失败回放残留的 cs.wal，priv_validator_state 归零）
#   6. 提示重启命令
#
# 注意:
#   - src 必须与 dst 运行同一镜像（product key 相同，sealed 值才能跨节点解开）。
#   - src 的链高度必须 >= dst 想达到的高度；移植后 dst 从 src 的高度继续同步。
#   - 需要 root（容器数据属 root）；非 root 运行会自动用 sudo。
set -euo pipefail

SOURCE="$0"
while [ -h "$SOURCE" ]; do
    DIR="$(cd -P "$(dirname "$SOURCE")" && pwd)"
    SOURCE="$(readlink "$SOURCE")"
    [[ $SOURCE != /* ]] && SOURCE="$DIR/$SOURCE"
done
SCRIPT_DIR="$(cd -P "$(dirname "$SOURCE")" && pwd)"
REPO_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
CACHE_DIR="$REPO_DIR/cache"
TOOL_BIN="$REPO_DIR/hack/build/reset-node-state"
TOOL_SRC="$REPO_DIR/tools/reset-node-state/main.go"

DST="${1:-}"
SRC="${2:-}"
if [ -z "$DST" ] || [ -z "$SRC" ] || [ "$DST" = "$SRC" ]; then
    echo "usage: bash hack/transplant-node-state.sh <dst 0|1|2> <src 0|1|2>  (dst != src)" >&2
    exit 2
fi
for n in "$DST" "$SRC"; do
    case "$n" in 0|1|2) ;; *) echo "invalid node: $n (only 0/1/2)" >&2; exit 2 ;; esac
done

DST_DIR="$CACHE_DIR/node$DST/token_chain_data"
SRC_DIR="$CACHE_DIR/node$SRC/token_chain_data"
for d in "$DST_DIR" "$SRC_DIR"; do
    [ -d "$d/config" ] && [ -d "$d/wetee" ] || { echo "refuse: $d 不是 token_chain_data 目录" >&2; exit 1; }
done

# root（容器数据属 root）。
if [ "$(id -u)" -ne 0 ]; then
    command -v sudo >/dev/null 2>&1 || { echo "需要 root（容器数据属 root）；请用 sudo 运行" >&2; exit 1; }
    SUDO=(sudo)
else
    SUDO=()
fi

# 构建工具（缺失或源码更新时）。
if [ ! -x "$TOOL_BIN" ] || [ "$TOOL_SRC" -nt "$TOOL_BIN" ]; then
    command -v go >/dev/null 2>&1 || { echo "refuse: 需要 go 编译 tools/reset-node-state" >&2; exit 1; }
    echo ">>> building tools/reset-node-state"
    (cd "$REPO_DIR" && go build -o "$TOOL_BIN" ./tools/reset-node-state)
fi

echo ">>> 移植方案: node$SRC 的共识状态 + BFT  ->  node$DST（保留 node$DST 的密钥与 DKG 份额）"
echo ">>> 停止容器 tee-provider-v2-$DST 与 tee-provider-v2-$SRC ..."
for n in "$DST" "$SRC"; do
    docker stop -t 3 "tee-provider-v2-$n" >/dev/null 2>&1 || true
done

TS="$(date +%Y%m%d_%H%M%S)"
BACKUP="$CACHE_DIR/node$SRC/backup_transplant_$TS"
echo ">>> 备份 node$SRC 的 wetee + BFT 到 $BACKUP"
mkdir -p "$BACKUP"
cp -a "$SRC_DIR/wetee" "$SRC_DIR/BFT" "$BACKUP/"

echo ">>> 用 node$SRC 的 BFT 替换 node$DST 的 BFT"
"${SUDO[@]}" rm -rf -- "$DST_DIR/BFT"
"${SUDO[@]}" cp -a "$SRC_DIR/BFT" "$DST_DIR/BFT"

echo ">>> 移植共识作用域（_contract_* / _trie_v1_* / _appstate）到 node$DST 的 wetee"
"${SUDO[@]}" "$TOOL_BIN" -db "$DST_DIR/wetee" -copy-from "$SRC_DIR/wetee"

echo ">>> 重建 node$DST 的 data/（清掉失败回放残留的 cs.wal，验证者状态归零）"
"${SUDO[@]}" rm -rf -- "$DST_DIR/data"
"${SUDO[@]}" mkdir -p "$DST_DIR/data"
printf '{\n  "height": "0",\n  "round": 0,\n  "step": 0\n}\n' | "${SUDO[@]}" tee "$DST_DIR/data/priv_validator_state.json" >/dev/null
"${SUDO[@]}" chmod 600 "$DST_DIR/data/priv_validator_state.json"

echo ""
echo ">>> 完成。重启 node$DST（以及需要的话 node$SRC）："
echo "    docker start tee-provider-v2-$DST tee-provider-v2-$SRC"
echo "    或: bash hack/node-v2-deploy-docker.sh $DST $SRC"
echo ">>> 观察: node$DST 应从高度 $([ -f "$SRC_DIR/BFT/state.db/LOG" ] && echo '（src 当前高度）') 继续同步并参与出块。"