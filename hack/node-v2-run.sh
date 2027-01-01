#!/usr/bin/env bash
# v2 单节点「重新编译 + 重启 + 打印日志」（Docker，硬件 SGX）。
#
# 与 hack/build.sh 相同的编译链（ego-go build + ego sign + docker build/push），
# 与 hack/node-v2-deploy-docker.sh 完全一致的容器参数（镜像取 hack/.version、端口、环境变量、挂载）。
# 端口：node0 p2p 30150 rpc 30151 gql 30152 local_tunnel 19000（仅 node0 发布到宿主）
# 用途：源码里加完日志后一键「编译 → 签名 → 构建镜像 → 重启该节点容器 → 跟随日志」。Ctrl-C 只退出日志跟随，容器继续运行。
#
# 用法（脚本在 hack/ 下）:
#   ./hack/node-v2-run.sh              # 编译并重启 node0，跟随日志
#   ./hack/node-v2-run.sh 1            # 编译并重启 node1
#   ./hack/node-v2-run.sh 2 --no-build # 跳过编译，用当前 hack/.version 镜像重启 node2 并跟随日志
#   ./hack/node-v2-run.sh all          # 编译一次，重启全部三个节点，跟随 node0 日志
set -e
SOURCE="$0"
while [ -h "$SOURCE" ]; do
    DIR="$( cd -P "$( dirname "$SOURCE" )" && pwd )"
    SOURCE="$(readlink "$SOURCE")"
    [[ $SOURCE != /* ]] && SOURCE="$DIR/$SOURCE"
done
ROOT="$( cd "$( dirname "$SOURCE" )/.." && pwd )"   # 项目根（脚本位于 hack/）
CACHE_DIR="$ROOT/cache"                             # v2 节点数据目录
cd "$ROOT"

BASE_P2P_PORT=${BASE_P2P_PORT:-30150}   # nodeN p2p = BASE+3N, rpc = p2p+1, gql = p2p+2
LOCAL_TUNNEL_PORT=${LOCAL_TUNNEL_PORT:-19000} # node0 local_tunnel 宿主端口（nodeproxy :19000 转发目标）
SVS_HOST="${SVS_HOST:-xiaobai.asyou.me}"
# 可选：容器内可见的 PCCS 地址（镜像入口启动时重写 /etc/sgx_default_qcnl.conf）；留空 = 用镜像烘焙配置。
PCCS_URL=${PCCS_URL-}

NODES=()
BUILD=1
for arg in "$@"; do
    case "$arg" in
        all)        NODES=(0 1 2) ;;
        --no-build) BUILD=0 ;;
        *)          NODES+=("$arg") ;;
    esac
done
[ ${#NODES[@]} -eq 0 ] && NODES=(0)

if [ "$BUILD" -eq 1 ]; then
    echo ">>> build (ego-go build + ego sign + docker build/push, hack/build.sh)"
    bash ./hack/build.sh
fi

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
        -e PCCS_URL=${PCCS_URL:-} \
        "$img"

    if [ "$n" = "0" ]; then
        echo ">>> $name started (image $img): p2p=$p2p_port rpc=$rpc_port gql=$gql_port local_tunnel=$LOCAL_TUNNEL_PORT data=$data_dir"
    else
        echo ">>> $name started (image $img): p2p=$p2p_port rpc=$rpc_port gql=$gql_port data=$data_dir"
    fi
}

for n in "${NODES[@]}"; do
    deploy_node "$n"
done

docker ps --filter name=tee-provider-v2

echo ">>> tailing logs of tee-provider-v2-${NODES[0]} (Ctrl-C 退出日志，容器继续运行)"
exec docker logs -f --tail 200 "tee-provider-v2-${NODES[0]}"
