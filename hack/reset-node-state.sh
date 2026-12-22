#!/usr/bin/env bash
# 重置 v2 本地链节点数据（单节点重同步，保留节点本地数据）。
#
# 与 clean-token-chain-data.sh 的区别：那个脚本除 config/ 外全删（连 DKG 状态
# 一起丢）；本脚本只重建共识状态，保留节点自己的数据：
#   - config/（genesis、node_key、priv_validator_key、*.sealed 私钥）
#   - wetee/ 里的节点本地数据：DKG 密钥份额（DKG_ 命名空间）、random_shares、
#     web3auth 缓存、G_* 簿记、PersistChan 等
#
# 行为:
#   1. 停止 tee-provider-v2-N（可用 --no-stop 跳过；数据属主为 root 时用 sudo）
#   2. 删除 BFT/（区块存储）与 data/（cs.wal + 验证者状态），重建
#      data/priv_validator_state.json 为 height=0
#   3. 用 tools/reset-node-state 选择性清除 wetee/ 中的共识状态：
#      _contract_*（共识状态作用域）+ _trie_v1_*（trie 节点存储）+ _appstate
#      —— 这三者由区块回放确定性重建，必须一起清（残留 _appstate 会让启动时
#      trie 校验失败）
#   4. 重启后节点重新 InitChain，从高度 1 block sync 并回放全部区块重建合约
#      状态（cometbft 无块裁剪，peer 保有全部历史块）
#
# 用法:
#   bash hack/reset-node-state.sh              # 清理 node0/1/2，交互确认
#   bash hack/reset-node-state.sh --yes        # 不询问
#   bash hack/reset-node-state.sh --dry-run    # 只打印将执行的操作
#   bash hack/reset-node-state.sh --no-stop    # 不自动 stop tee-provider-v2-*
#   bash hack/reset-node-state.sh 0 1          # 只处理指定节点
#
# 注意:
#   - 节点必须先停止（pebble 锁会阻止并发打开；脚本默认自动停容器）。
#   - 若节点停机期间链上完成了 DKG epoch 轮换，保留的份额属于旧 epoch，
#     节点要等下一次轮换（reConsensus）才能重新参与签名；出块/投票不受影响
#     （用 config/ 里的 validator 密钥）。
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
TOOL_SRC="$REPO_DIR/tools/reset-node-state/main.go"
TOOL_BIN="$REPO_DIR/hack/build/reset-node-state"

YES=0
DRY=0
STOP=1
NODES=()
for arg in "$@"; do
    case "$arg" in
        --yes|-y) YES=1 ;;
        --dry-run) DRY=1 ;;
        --no-stop) STOP=0 ;;
        -h|--help) sed -n '2,40p' "$0"; exit 0 ;;
        -*) echo "unknown option: $arg" >&2; exit 2 ;;
        0|1|2) NODES+=("$arg") ;;
        *) echo "unknown node: $arg (only 0/1/2)" >&2; exit 2 ;;
    esac
done
[ ${#NODES[@]} -eq 0 ] && NODES=(0 1 2)

TARGETS=()
for n in "${NODES[@]}"; do
    TARGETS+=("$CACHE_DIR/node$n/token_chain_data")
done

# 删除前校验：目录结构必须是 token_chain_data（有 config/ 与 wetee/）。
for d in "${TARGETS[@]}"; do
    if [ ! -d "$d" ]; then
        echo "skip: $d (not a directory)" >&2
        continue
    fi
    if [ ! -d "$d/config" ] || [ ! -d "$d/wetee" ]; then
        echo "refuse: $d 缺少 config/ 或 wetee/（不是 token_chain_data 目录）" >&2
        exit 1
    fi
done

# 构建工具（缺失或源码更新时重新编译；宿主机工具，普通 go 即可）。
if [ ! -x "$TOOL_BIN" ] || [ "$TOOL_SRC" -nt "$TOOL_BIN" ]; then
    command -v go >/dev/null 2>&1 || { echo "refuse: 需要 go 编译 tools/reset-node-state" >&2; exit 1; }
    echo ">>> building tools/reset-node-state"
    (cd "$REPO_DIR" && go build -o "$TOOL_BIN" ./tools/reset-node-state)
fi

if [ "$DRY" -eq 1 ]; then
    echo ">>> dry-run: 将对以下目录执行（不会修改任何数据）："
    for n_str in "${NODES[@]}"; do
        d="$CACHE_DIR/node$n_str/token_chain_data"
        [ -d "$d" ] || continue
        echo "  - $d"
        echo "      rm -rf BFT/ data/"
        echo "      重建 data/priv_validator_state.json (height=0 round=0 step=0)"
        echo "      wetee/: 仅清除 _contract_* / _trie_v1_* / _appstate"
        echo "      保留: config/、DKG 份额、random_shares、web3auth、G_*、PersistChan、日志"
        # 容器已停（DB 未被锁）时顺带跑工具 --dry-run，看实际键数。
        if ! docker ps --format '{{.Names}}' 2>/dev/null | grep -qx "tee-provider-v2-$n_str"; then
            "$TOOL_BIN" -db "$d/wetee" --dry-run || echo "      （DB 被占用或打不开，跳过工具 dry-run）"
        fi
    done
    exit 0
fi

if [ "$STOP" -eq 1 ] && command -v docker >/dev/null 2>&1; then
    for n in "${NODES[@]}"; do
        name="tee-provider-v2-$n"
        if docker ps --format '{{.Names}}' | grep -qx "$name"; then
            echo ">>> stopping $name"
            docker stop -t 2 "$name" >/dev/null 2>&1 || true
        fi
    done
fi

if [ "$(id -u)" -ne 0 ]; then
    if command -v sudo >/dev/null 2>&1; then
        SUDO=(sudo)
    else
        echo "需要 root 删除/写入节点数据（docker 容器以 root 运行）；请用 sudo 运行本脚本" >&2
        exit 1
    fi
else
    SUDO=()
fi

echo ">>> 将重置以下节点（保留 config/ 与节点本地数据，含 DKG 份额）："
for d in "${TARGETS[@]}"; do
    [ -d "$d" ] || continue
    echo "  - $d"
done

if [ "$YES" -ne 1 ]; then
    read -r -p "确认重置？输入 yes 继续: " ans
    [ "$ans" = "yes" ] || { echo "已取消"; exit 1; }
fi

STATE_JSON='{
  "height": "0",
  "round": 0,
  "step": 0
}'

for d in "${TARGETS[@]}"; do
    [ -d "$d" ] || continue
    echo ">>> resetting $d"
    "${SUDO[@]}" rm -rf -- "$d/BFT"
    "${SUDO[@]}" rm -rf -- "$d/data"
    "${SUDO[@]}" mkdir -p "$d/data"
    printf '%s\n' "$STATE_JSON" | "${SUDO[@]}" tee "$d/data/priv_validator_state.json" >/dev/null
    "${SUDO[@]}" chmod 600 "$d/data/priv_validator_state.json"
    echo "    BFT/ 已删除，data/priv_validator_state.json 重置为 height=0"

    "${SUDO[@]}" "$TOOL_BIN" -db "$d/wetee"
done

echo ""
echo ">>> done. 重启节点开始同步："
echo "    bash hack/node-v2-deploy-docker.sh ${NODES[*]}"
echo "    观察日志：InitChain → genesis root → block sync 回放 → AppHash 与网络一致"