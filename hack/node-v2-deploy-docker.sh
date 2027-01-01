#!/usr/bin/env bash
# v2 本地三节点（Docker，硬件 SGX）——数据目录 cache/node{0,1,2}/token_chain_data。
#
# 镜像由 hack/build.sh 本地构建（ego-go build + ego sign + docker），
# 容器 CMD 为 `ego run dsecret`（默认硬件 SGX）；模拟时用 `-e OE_SIMULATION=1`。workdir /，节点根固定 /token_chain_data（挂载点）。
#
# 用法（脚本在 hack/ 下）:
#   ./hack/node-v2-deploy-docker.sh              # 部署 node0+node1+node2（镜像取 hack/.version）
#   ./hack/node-v2-deploy-docker.sh 0 1          # 只部署指定节点
#   ./hack/node-v2-deploy-docker.sh all --fresh  # ⚠️ 先清空 cache/node{0,1,2} 的链数据与密钥 seal，再调用
#                                                 #   hack/chain_v2_init.sh + hack/chain_v2_gen_node.sh 重新初始化
#   ./hack/node-v2-deploy-docker.sh 1 --logs     # 跟随指定节点日志（不部署）
#
# 端口（宿主=容器，桥接网络内节点间用容器 IP 亦可互通；30141 宿主已占用，默认避开）:
#   node0 p2p 30150 rpc 30151 gql 30152 local_tunnel 19000（仅 node0 发布到宿主）
#   node1 p2p 30153 rpc 30154 gql 30155
#   node2 p2p 30156 rpc 30157 gql 30158
#
# P2P 发现说明：boot peers 来自主链 Subnet 合约 GetBootNodes（CHAIN_ENV=test → Paseo），本机三节点
# 若未在主链注册则互相发现不了。本脚本把「已初始化且能算出 node id」的节点的 node_key.json
# （cometbft init 产物，与 p2p_node_key.sealed 种子不同源！）不作为 peer 来源——node id 必须由
# sealed key 派生，只有 enclave 内可解。组网方式二选一：
#   a) 主链注册 boot nodes（生产路径，配置 TEE_URL 后由主链合约返回 boot peers）；
#   b) 运行期从任一节点日志/`net_info`（rpc :30151）拿到 node id 后，手工写进三个 config.toml
#      的 persistent_peers 并重启容器。
set -e
SOURCE="$0"
while [ -h "$SOURCE" ]; do
    DIR="$( cd -P "$( dirname "$SOURCE" )" && pwd )"
    SOURCE="$(readlink "$SOURCE")"
    [[ $SOURCE != /* ]] && SOURCE="$DIR/$SOURCE"
done
ROOT="$( cd "$( dirname "$SOURCE" )/.." && pwd )"   # 项目根（脚本位于 hack/）
SCRIPT_DIR="$( cd "$( dirname "$SOURCE" )" && pwd )"
CACHE_DIR="$ROOT/cache"                             # v2 节点数据目录
cd "$ROOT"

BASE_P2P_PORT=${BASE_P2P_PORT:-30150}   # nodeN p2p = BASE+3N, rpc = p2p+1, gql = p2p+2
LOCAL_TUNNEL_PORT=${LOCAL_TUNNEL_PORT:-19000} # node0 local_tunnel 宿主端口（nodeproxy :19000 转发目标）
# local_tunnel P2P 直连：STUN 地址（VPS STUN-lite 19001/udp）；显式置空可禁用，仅走 relay。
# 当前测试环境 UDP 19001 被云安全组拦截，默认禁用（纯 TCP relay）；
# UDP 可用后设置 LOCAL_TUNNEL_P2P_STUN=test-api.computeflux.ai:19001 再部署。
LOCAL_TUNNEL_P2P_STUN=${LOCAL_TUNNEL_P2P_STUN-}
SVS_HOST="${SVS_HOST:-xiaobai.asyou.me}"
# 可选：容器内可见的 PCCS 地址（镜像入口启动时重写 /etc/sgx_default_qcnl.conf，
# 如 http://pccs.my.lan:8081/sgx/certification/v4/）；留空 = 用镜像烘焙配置。
PCCS_URL=${PCCS_URL-}

NODES=()
FRESH=0
LOGS=""
for arg in "$@"; do
    case "$arg" in
        --fresh) FRESH=1 ;;
        --logs)  LOGS=1 ;;
        all)     ;;
        *)       NODES+=("$arg") ;;
    esac
done
[ ${#NODES[@]} -eq 0 ] && NODES=(0 1 2)

if [ -n "$LOGS" ]; then
    exec docker logs -f --tail 100 "tee-provider-v2-${NODES[0]}"
fi

init_fresh() {
    for n in 0 1 2; do
        local d="$CACHE_DIR/node$n/token_chain_data"
        mkdir -p "$d"
        rm -rf "$d/BFT" "$d/data" "$d/wetee"
        rm -f "$d/config/p2p_node_key.sealed" "$d/config/validator_dkg_key.sealed" \
            "$d/config/node_key.json" "$d/config/priv_validator_key.json" \
            "$d/data/priv_validator_state.json"
    done

    # 初始化逻辑不在本脚本重复实现：直接走同级的 chain_v2_init.sh（node0 创世）
    # 与 chain_v2_gen_node.sh（node1/2 共享同一 genesis、独立密钥）。
    "$SCRIPT_DIR/chain_v2_init.sh"
    "$SCRIPT_DIR/chain_v2_gen_node.sh" 1
    "$SCRIPT_DIR/chain_v2_gen_node.sh" 2

    echo ">>> ⚠️ node0 genesis 需已按创世流程填好 runtime.wasm / sudo / validators（hack/update-genesis-*.sh、docs/init_chain.md）"
    echo ">>> ⚠️ 三节点共识以 genesis.validators 为准：每个节点的 validator DKG 私钥在首启时于 enclave 内生成并密封到"
    echo ">>>    config/validator_dkg_key.sealed；多 validator 组网需先把各节点 pub_key 收齐写进 genesis（update-genesis-validator.sh）"
}

deploy_node() {
    local n=$1
    local p2p_port=$((BASE_P2P_PORT + n * 3))
    local rpc_port=$((p2p_port + 1))
    local gql_port=$((p2p_port + 2))
    local name="tee-provider-v2-$n"
    local data_dir="$CACHE_DIR/node$n/token_chain_data"

    mkdir -p "$data_dir"

    # 幂等：先移除旧容器
    docker rm -f "$name" 2>/dev/null || true

    local img
    img=$(cat ./hack/.version)

    local port_args=(-p "$p2p_port:$p2p_port" -p "$rpc_port:$rpc_port" -p "$gql_port:$gql_port")
    if [ "$n" = "0" ]; then
        # node0 是 nodeproxy node-01 后端：发布 local_tunnel :19000 到宿主机，
        # 让 proxy-agent 能用默认 127.0.0.1:19000 目标（不需要 NP_FORWARD_TARGETS）。
        port_args+=(-p "${LOCAL_TUNNEL_PORT}:19000")
    fi

    # 硬件 SGX：透传 enclave/provision 设备
    docker run -d \
        --name "$name" \
        --restart unless-stopped \
        -v "$data_dir":/token_chain_data \
        "${port_args[@]}" \
        --device /dev/sgx_enclave \
        --device /dev/sgx_provision \
        -e SIDE_CHAIN_PORT=$p2p_port \
        -e GQL_PORT=$gql_port \
        -e CHAIN_ENV=test \
        -e RELAY_FROM_BLOCK_84532=${RELAY_FROM_BLOCK_84532:-58640908} \
        -e SGX_VERIFY_SERVICE_URL=http://$SVS_HOST:8004 \
        -e NOTIFY_PUSH_SECRET=4a56b7a0d5eb5af09a5ec9ed00fa1518861219ef5a22d2d8eac329068c83aa6c \
        -e NOTIFY_ACTIVES_URL=http://xiaobai.asyou.me:9100 \
        -e GATEWAY_DEBUG_INBOUND=${GATEWAY_DEBUG_INBOUND:-} \
        -e LOCAL_TUNNEL_P2P_STUN=${LOCAL_TUNNEL_P2P_STUN} \
        -e PCCS_URL=${PCCS_URL:-} \
        "$img"

    echo ">>> $name started: p2p=$p2p_port rpc=$rpc_port gql=$gql_port data=$data_dir"
}

[ $FRESH -eq 1 ] && init_fresh

for n in "${NODES[@]}"; do
    deploy_node "$n"
done

docker ps --filter name=tee-provider-v2
