#!/usr/bin/env bash
# 清理并重置 v2 本地链节点数据：cache/node<N>/token_chain_data。
#
# 行为:
#   1. 保留 config/（sealed keys 等）；config/genesis.json 用 cache/genesis-v2.json 覆盖恢复
#   2. 删除 BFT/、wetee/、data/、日志、runtime.wasm*、ssl/ 等 config 以外的所有内容
#   3. 重建 data/priv_validator_state.json：height=0 round=0 step=0（回到 0 区块）
#
# 用法:
#   bash hack/clean-token-chain-data.sh              # 清理 node0/1/2，交互确认
#   bash hack/clean-token-chain-data.sh --yes        # 不询问
#   bash hack/clean-token-chain-data.sh --dry-run    # 只列出将删除/恢复的内容
#   bash hack/clean-token-chain-data.sh --no-stop    # 不自动 stop tee-provider-v2-*
#   bash hack/clean-token-chain-data.sh 0 1          # 只处理指定节点
#
# 注意:
#   - 默认会先 stop 正在运行的 tee-provider-v2-N，避免删除正在使用的 DB。
#   - cache/genesis-v2.json 的 validators 必须与各节点 config/*.sealed 生成的
#     validator key 对应；删除 config/ 重新生成 sealed key 后，需要重新生成该模板。
#   - 删除 root 所有的容器数据需要 root；非 root 时脚本会用 sudo。
set -euo pipefail

SOURCE="$0"
while [ -h "$SOURCE" ]; do
    DIR="$(cd -P "$(dirname "$SOURCE")" && pwd)"
    SOURCE="$(readlink "$SOURCE")"
    [[ "$SOURCE" != /* ]] && SOURCE="$DIR/$SOURCE"
done
SCRIPT_DIR="$(cd -P "$(dirname "$SOURCE")" && pwd)"
REPO_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
CACHE_DIR="$REPO_DIR/cache"
GENESIS_TEMPLATE="$CACHE_DIR/genesis-v2.json"

YES=0
DRY=0
STOP=1
NODES=()
for arg in "$@"; do
    case "$arg" in
        --yes|-y) YES=1 ;;
        --dry-run) DRY=1 ;;
        --no-stop) STOP=0 ;;
        -h|--help) sed -n '2,26p' "$0"; exit 0 ;;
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

# 先校验模板与目标，任何一项失败都在删除前退出。
if [ ! -f "$GENESIS_TEMPLATE" ]; then
    echo "refuse: 缺少 genesis 模板 $GENESIS_TEMPLATE" >&2
    exit 1
fi
python3 - "$GENESIS_TEMPLATE" <<'PY'
import json, sys

path = sys.argv[1]
with open(path) as f:
    g = json.load(f)
app = g.get("app_state") or {}
wasm = (app.get("runtime") or {}).get("wasm") or ""
sudo = app.get("sudo") or ""
vals = g.get("validators") or []
if not wasm or not sudo or not vals:
    sys.exit(f"refuse: {path} 缺少 app_state.runtime.wasm / app_state.sudo / validators")
print(f">>> genesis 模板: chain_id={g.get('chain_id')} validators={len(vals)}")
PY

for d in "${TARGETS[@]}"; do
    if [ ! -d "$d" ]; then
        echo "skip: $d (not a directory)" >&2
        continue
    fi
    if [ ! -d "$d/config" ]; then
        echo "refuse: $d has no config/ (not a token_chain_data directory)" >&2
        exit 1
    fi
done

if [ "$DRY" -eq 1 ]; then
    echo ">>> dry-run: 以下目录将保留 config/，删除其余内容，并恢复 genesis + data 0 高度："
    for d in "${TARGETS[@]}"; do
        [ -d "$d" ] || continue
        echo "  - $d"
        find "$d" -mindepth 1 -maxdepth 1 ! -name config -printf '      rm %f\n' 2>/dev/null || true
        echo "      restore config/genesis.json <- $GENESIS_TEMPLATE"
        echo "      write data/priv_validator_state.json (height=0 round=0 step=0)"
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
        echo "需要 root 删除 root 所有的 BFT/wetee 数据；请用 sudo 运行本脚本" >&2
        exit 1
    fi
else
    SUDO=()
fi

echo ">>> 将清理以下目录中除 config/ 以外的所有内容，并恢复 genesis + data 0 高度："
for d in "${TARGETS[@]}"; do
    [ -d "$d" ] || continue
    echo "  - $d"
    find "$d" -mindepth 1 -maxdepth 1 ! -name config -printf '      rm %f\n' 2>/dev/null || true
    echo "      restore config/genesis.json <- $GENESIS_TEMPLATE"
done

if [ "$YES" -ne 1 ]; then
    read -r -p "确认删除？输入 yes 继续: " ans
    [ "$ans" = "yes" ] || { echo "已取消"; exit 1; }
fi

STATE_JSON='{
  "height": "0",
  "round": 0,
  "step": 0
}'

for d in "${TARGETS[@]}"; do
    [ -d "$d" ] || continue
    echo ">>> cleaning $d (keep config/, restore genesis)"
    find "$d" -mindepth 1 -maxdepth 1 ! -name config -print0 |
        xargs -0 -r "${SUDO[@]}" rm -rf --
    "${SUDO[@]}" cp "$GENESIS_TEMPLATE" "$d/config/genesis.json"
    "${SUDO[@]}" mkdir -p "$d/data"
    printf '%s\n' "$STATE_JSON" | "${SUDO[@]}" tee "$d/data/priv_validator_state.json" >/dev/null
    "${SUDO[@]}" chmod 600 "$d/data/priv_validator_state.json"
    echo "    restored config/genesis.json + data/priv_validator_state.json (height=0)"
    ls -la "$d"
done

echo ">>> done"
