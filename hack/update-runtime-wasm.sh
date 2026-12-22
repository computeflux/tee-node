#!/usr/bin/env bash
# hack/update-runtime-wasm.sh — 升级本地 v2 测试链（cache/node{0,1,2}）的 runtime wasm。
#
# 自带完整流程（编译 ext/runtimeupgrade 工具 →
# 编译 WASM → 校验 → 经 GQL 提交 gov.RuntimeUpgrade → 等终态）。默认 GQL 指向本地 node0
# （http://localhost:30152，cache 节点无 SSL 走 http）。升级经共识传播到全部三节点，
# 无需逐节点操作、无需重启容器。
#
# 用法:
#   ./hack/update-runtime-wasm.sh [--no-build] [--gql URL] [--version-src PATH]
#                                  [--wasm PATH] [--desc TEXT] [--no-wait]
#
#   ./hack/update-runtime-wasm.sh              # 编译 WASM 并升级到 node0
#   ./hack/update-runtime-wasm.sh --no-build   # 跳过编译，用现有 runtime.wasm.gz
#   ./hack/update-runtime-wasm.sh --gql URL    # 指定其它 GQL 端点
#   ./hack/update-runtime-wasm.sh --wasm PATH  # 指定 wasm（旁边有 .gz 会自动改用 gz）
#   SUDO_MNEMONIC="w1 ... w12" ./hack/update-runtime-wasm.sh
#
# 默认上传 runtime.wasm.gz（链端 engine.go:decompressWasm 按 magic 自动解压），比 .wasm
# 体积约小一半，绕开 CometBFT 默认 max_tx_bytes=1MB 限制。
# version 从 tee-chain/runtime/module/call.go 的 const NativeVersion 读。
#
# 代码指纹（与 pkg/util/contractver.go 钉扎同一套 sha256）：
#   - 上传前：工具校验工作区与 module/contract_version_pin.json 一致
#     （NativeVersion + 源码指纹），不一致直接拒绝，防止“代码改了但版本/钉扎
#     没更新”的产物上链；
#   - 上传时：源码指纹写入升级交易 CodeHash 字段（链上 runtime_meta_<v>），
#     所传 wasm 字节的 sha256 追加到 desc；
#   - 成功后：回读链上 runtime_meta 比对 CodeHash，不一致非零退出。
#
# ⚠️ SUDO_MNEMONIC 是 sudo 账户私钥种子，拥有全链 sudo 权限；只放 cache/.env（chmod 600，
#    模板见 cache/.env.example）。本脚本**不读取 hack/.env**——那是主链配置，
#    曾因回退加载把升级交易误提交到主链（invalid version）。
# ⚠️ 提交走 GQL /gql（不是 CometBFT RPC），所以 --gql 必须有值（默认 cache node0 http://localhost:30152）。

set -euo pipefail

# ── 加载 .env ─────────────────────────────────────────────
_SAVED_SUDO_MNEMONIC="${SUDO_MNEMONIC:-}"
_SAVED_TEE_NODE_GQL="${TEE_NODE_GQL:-}"
_SAVED_SKIP_TX_SIZE_CHECK="${SKIP_TX_SIZE_CHECK:-}"

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"          # hack/
PROJECT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"          # 项目根
CACHE_DIR="$PROJECT_DIR/cache"                       # 本地 v2 节点数据/配置

load_env_file() {
    local env_file="${ENV_FILE:-}"
    if [[ -z "$env_file" ]]; then
        # 只认 cache/.env：本脚本专用于本地 v2 测试链，绝不回退到 hack/.env（主链配置）。
        env_file="$CACHE_DIR/.env"
    fi
    if [[ -n "$env_file" && -f "$env_file" ]]; then
        set -a
        # shellcheck disable=SC1090
        . "$env_file"
        set +a
        echo "loaded env: $env_file (chmod 600 required)"
    else
        echo "NOTE: $env_file 不存在，使用默认值（GQL=http://localhost:30152），SUDO_MNEMONIC 需另行提供"
    fi
}

load_env_file

[[ -n "$_SAVED_SUDO_MNEMONIC"      ]] && SUDO_MNEMONIC="$_SAVED_SUDO_MNEMONIC"
[[ -n "$_SAVED_TEE_NODE_GQL"       ]] && TEE_NODE_GQL="$_SAVED_TEE_NODE_GQL"
[[ -n "$_SAVED_SKIP_TX_SIZE_CHECK" ]] && SKIP_TX_SIZE_CHECK="$_SAVED_SKIP_TX_SIZE_CHECK"
unset _SAVED_SUDO_MNEMONIC _SAVED_TEE_NODE_GQL _SAVED_SKIP_TX_SIZE_CHECK

WASM_DIR="$PROJECT_DIR/tee-chain/runtime/wasm/runtime"
MODULE_DIR="$PROJECT_DIR/tee-chain/runtime/module"

# ── 必填校验（趁早） ─────────────────────────────────────
if [[ -z "${SUDO_MNEMONIC:-}" ]]; then
    cat >&2 <<EOF
ERROR: SUDO_MNEMONIC not set.

  配置方式（任选其一）:
    a) cache/.env        (推荐，chmod 600，模板见 cache/.env.example)
       TEE_NODE_GQL=http://localhost:30152
       SUDO_MNEMONIC="word1 word2 ... word12"

    b) 当前 shell export:
       export SUDO_MNEMONIC="word1 word2 ... word12"

    c) 单次运行:
       SUDO_MNEMONIC="..." ./hack/update-runtime-wasm.sh
EOF
    exit 1
fi

# ── 参数解析 ──────────────────────────────────────────
BUILD=true  # 默认编译 WASM；传 --no-build 跳过
WASM_PATH=""
VERSION_SRC="$PROJECT_DIR/tee-chain/runtime/module/call.go"
GQL_URL="${TEE_NODE_GQL:-http://localhost:30152}"   # cache node0 GQL（无 SSL → http）
DESC=""
WAIT=true

while [[ $# -gt 0 ]]; do
    case "$1" in
        --no-build)    BUILD=false; shift ;;
        --wasm)        WASM_PATH="$2"; shift 2 ;;
        --version-src) VERSION_SRC="$2"; shift 2 ;;
        --gql)         GQL_URL="$2"; shift 2 ;;
        --desc)        DESC="$2"; shift 2 ;;
        --no-wait)     WAIT=false; shift ;;
        -h|--help)
            sed -n '2,26p' "$0"
            exit 0
            ;;
        *)
            echo "Unknown arg: $1" >&2
            exit 1
            ;;
    esac
done

# ── 防误提交：GQL 必须指向本地 cache 链 ───────────────────
# 本脚本只应升级本地 v2 测试链（node0 GQL :30152，http）。非本地地址（如主链
# https://xiaobai.asyou.me:30118）需显式确认，防止再次把交易提交到错误的链。
case "$GQL_URL" in
    http://localhost*|http://127.0.0.1*) ;;
    *)
        echo ""
        echo "WARN: GQL $GQL_URL 不是本地 cache 链（默认 http://localhost:30152）" >&2
        echo "      确认这是 v2 测试链再继续（其它地址请改 cache/.env 或 --gql）" >&2
        read -r -p "继续提交? [y/N] " ans
        [[ "$ans" =~ ^[Yy]$ ]] || { echo "aborted"; exit 2; }
        ;;
esac

# ── 1. 先编译（Go 工具）── fail-fast ───────────────────────
echo "=========================================="
echo " 1/4 编译 ext/runtimeupgrade Go 工具 ..."
echo "=========================================="
TOOL_BIN="$(mktemp -t runtimeupgrade.XXXXXX)"
trap 'rm -f "$TOOL_BIN"' EXIT
( cd "$PROJECT_DIR" && go build -o "$TOOL_BIN" ./ext/runtimeupgrade/ )
echo "→ $TOOL_BIN ($(stat -c%s "$TOOL_BIN") bytes)"

# ── 2. 编译 WASM（默认；--no-build 跳过） ──────────────────
if $BUILD; then
    echo ""
    echo "=========================================="
    echo " 2/4 编译 runtime.wasm (TinyGo) ..."
    echo "=========================================="
    if [[ ! -d "$WASM_DIR" ]]; then
        echo "ERROR: WASM source dir not found: $WASM_DIR" >&2
        exit 1
    fi
    ( cd "$WASM_DIR" && bash build.sh )
else
    echo " 2/4 跳过 WASM 编译（用现有 .wasm；删 --no-build 触发重编）"
fi

# ── 3. 校验 ──────────────────────────────────────────────
echo ""
echo "=========================================="
echo " 3/4 校验参数与 WASM ..."
echo "=========================================="

# 默认 WASM 路径：build.sh 已同时产出 runtime.wasm 和 runtime.wasm.gz (gzip -9)。
# 链端 gov.RuntimeUpgrade 直接存原字节、engine.go:decompressWasm 按 magic 自动解压，
# 所以传 .gz 上去 tx 体积直接减半，不影响链上加载。
if [[ -z "$WASM_PATH" ]]; then
    WASM_PATH="$WASM_DIR/runtime.wasm.gz"
fi
if [[ ! -f "$WASM_PATH" ]]; then
    echo "ERROR: wasm not found: $WASM_PATH (用 --no-build 跳过编译，或 --wasm <path>)" >&2
    exit 1
fi

# 用户显式传了 foo.wasm，但旁边有 foo.wasm.gz → 自动改用 gz 版本（半体积）。
if [[ "$WASM_PATH" == *.wasm && -f "$WASM_PATH.gz" ]]; then
    echo "auto: 发现 $WASM_PATH.gz，改用 gzip 版本（链端 engine.go:decompressWasm 自动解压）"
    WASM_PATH="$WASM_PATH.gz"
fi

WASM_SIZE=$(stat -c%s "$WASM_PATH")
echo "wasm: $WASM_PATH ($WASM_SIZE bytes)"

# tx 大小预警：链上 mempool 可能拒收大 tx（CometBFT 默认 max_tx_bytes=1MB）。
if (( WASM_SIZE > 900000 )); then
    echo ""
    echo "WARN: wasm is $WASM_SIZE bytes, encoded tx will be >1MB" >&2
    echo "      tee-chain CometBFT default max_tx_bytes=1MB → tx 可能被 mempool 拒收" >&2
    echo "      fix: tee-chain/mod.go rpcConf.MaxBodyBytes / consensusConf.MaxBlockSize" >&2
    echo ""
    if [[ "${SKIP_TX_SIZE_CHECK:-}" != "1" ]]; then
        read -r -p "继续提交? [y/N] " ans
        [[ "$ans" =~ ^[Yy]$ ]] || { echo "aborted"; exit 2; }
    fi
fi

if [[ -z "$DESC" ]]; then
    DESC="runtime upgrade (read NativeVersion from $VERSION_SRC)"
fi
echo "version-src: $VERSION_SRC  desc: $DESC  gql: $GQL_URL  wait: $WAIT"

# ── 4. 上传（签名 + GQL contractCall） ────────────────────
echo ""
echo "=========================================="
echo " 4/4 上传 RuntimeUpgrade 交易 (via GQL) ..."
echo "=========================================="

TOOL_ARGS=(
    --wasm        "$WASM_PATH"
    --desc        "$DESC"
    --version-src "$VERSION_SRC"
    --module-dir  "$MODULE_DIR"
    --gql         "$GQL_URL"
    --mnemonic    "$SUDO_MNEMONIC"
)
$WAIT || TOOL_ARGS+=(--no-wait)

SUDO_MNEMONIC="$SUDO_MNEMONIC" "$TOOL_BIN" "${TOOL_ARGS[@]}"

echo ""
echo "Done. 交易执行状态可在以下方式查询："
echo "  - GQL:  query { tx_detail(hash: \"<tx-hash>\") { success code } }"
echo "  - 日志: docker logs tee-provider-v2-0 2>&1 | grep -E 'RuntimeUpgrade|runtime_upgrade'"