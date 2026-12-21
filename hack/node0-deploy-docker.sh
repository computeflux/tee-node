#!/bin/sh
# 以预构建的 wetee/tee-provider 镜像部署 node0 Docker 实例
# （默认 wetee/tee-provider:2026-11-17-08_27），不再在本地编译/签名新二进制，
# 替代 hack/node0-run.sh 的 systemd 原生流程。
#
# 配置与 node0-run.sh + tee-node0.service(+drop-in) 的有效配置对齐：
#   - 数据目录 /srv/token_node0/token_chain_data 挂载到容器内 /token_chain_data
#     （镜像 WORKDIR=/，节点按相对路径 token_chain_data/... 解析，无需宿主机符号链接）
#   - 端口 30116(P2P) / 30117(RPC) / 30118(GraphQL)
#   - CHAIN_ENV=test；OE_SIMULATION=1（容器无 SGX 设备，ego run 以模拟模式运行，
#     与原 systemd 单元一致，原 sealed 私钥可正常解封）
#   - SGX_VERIFY_SERVICE_URL / LOG_API_TOKEN / NOTIFY_* / RELAY_FROM_BLOCK_84532
#     同 node0-run.sh 的 drop-in
#
# 用法:
#   bash hack/node0-deploy-docker.sh              # 停旧服务 + 启动容器
#   TAIL=1 bash hack/node0-deploy-docker.sh       # 启动后跟随容器日志
#   IMAGE=wetee/tee-provider:<tag> bash hack/node0-deploy-docker.sh   # 换用其它镜像
#
# 回退方式: docker rm -f tee-provider-0 && sudo systemctl enable --now tee-node0.service
# （注意：旧 systemd 流程编译的新二进制当前是崩溃循环状态，回退仅应急用）

# get shell path
SOURCE="$0"
while [ -h "$SOURCE" ]; do
    DIR="$( cd -P "$( dirname "$SOURCE" )" && pwd )"
    SOURCE="$(readlink "$SOURCE")"
    case "$SOURCE" in
        /*) ;;
        *) SOURCE="$DIR/$SOURCE" ;;
    esac
done
DIR="$( cd -P "$( dirname "$SOURCE"  )" && pwd  )"
cd "$DIR/../"

IMAGE="${IMAGE:-wetee/tee-provider:2026-11-17-08_27}"
NAME=tee-provider-0
DSECRET_DIR=/srv/token_node0/token_chain_data

SIDE_CHAIN_PORT=30116
SIDE_CHAIN_RPC_PORT=30117
GQL_PORT=30118
CHAIN_ENV=test

# sgx-verify-service 统一用本地服务器的公网地址（宿主机 systemd 服务监听 0.0.0.0:8004，
# 见 hack/sgx-verify-service-deploy.sh）；如需指向其它地址可用 SVS_HOST 覆盖。
SVS_HOST="${SVS_HOST:-xiaobai.asyou.me}"

# /logs 日志查询端点 token：沿用原 systemd drop-in 里已配置的值
# （tee-node-monitor 用同一 token 拉取日志）；如需更换用 LOG_API_TOKEN=xxx 覆盖。
LOG_API_TOKEN="${LOG_API_TOKEN:-ee70108792d79f80b88670a75e1b819a}"

# 通知推送（actives 服务地址 + 推送密钥，所有节点统一值，同 node2-deploy-docker.sh）
NOTIFY_PUSH_SECRET="${NOTIFY_PUSH_SECRET:-4a56b7a0d5eb5af09a5ec9ed00fa1518861219ef5a22d2d8eac329068c83aa6c}"
NOTIFY_ACTIVES_URL="${NOTIFY_ACTIVES_URL:-http://xiaobai.asyou.me:9100}"

ensure_dir() {
    local dir="$1"
    if mkdir -p "$dir" 2>/dev/null; then
        return 0
    fi
    if command -v sudo >/dev/null 2>&1; then
        echo "Info: need sudo to create '$dir'."
        ensure_sudo || return 1
        sudo mkdir -p "$dir"
        return $?
    fi
    echo "ERROR: cannot create directory '$dir' (no permission, and sudo not available)." 1>&2
    return 1
}

ensure_sudo() {
    # If credentials are already cached, don't prompt.
    if sudo -n true 2>/dev/null; then
        return 0
    fi

    # If we have a TTY, let sudo prompt normally.
    if [ -t 0 ]; then
        sudo -v
        return $?
    fi

    # No TTY (e.g. non-interactive run). Prompt ourselves and feed sudo via stdin.
    printf "sudo password: " 1>&2
    stty -echo 2>/dev/null || true
    IFS= read -r SUDO_PW
    stty echo 2>/dev/null || true
    printf "\n" 1>&2

    if [ -z "$SUDO_PW" ]; then
        echo "ERROR: empty sudo password." 1>&2
        return 1
    fi

    printf "%s\n" "$SUDO_PW" | sudo -S -v >/dev/null
}

# ── 1. 镜像必须本地已存在：本流程不再编译二进制/构建镜像，缺失直接报错 ──
if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
    echo "ERROR: image '$IMAGE' not found locally." 1>&2
    echo "本部署不编译新二进制；请先 docker pull 该镜像，或用 IMAGE=xxx 指定已存在的镜像。" 1>&2
    exit 1
fi

# ── 2. 数据目录 ──
ensure_dir "$DSECRET_DIR" || exit 1

# ── 3. 停止并禁用旧 systemd 实例 ──
# 旧 tee-node0.service（原生二进制 + systemd）与容器不能同时运行：
# 端口 30116-30118 与数据目录 wetee/LOCK 都会冲突；且其开机自启会在重启后
# 抢占端口，导致容器反复绑定失败。
if systemctl list-unit-files 2>/dev/null | grep -q '^tee-node0\.service'; then
    if systemctl is-active --quiet tee-node0.service || systemctl is-enabled --quiet tee-node0.service; then
        echo "Stopping & disabling legacy tee-node0.service ..."
        ensure_sudo || { echo "ERROR: sudo required to stop/disable tee-node0.service." 1>&2; exit 1; }
        sudo systemctl disable --now tee-node0.service || { echo "ERROR: failed to disable tee-node0.service." 1>&2; exit 1; }
    fi
fi

# ── 4. 幂等移除旧容器 ──
docker rm -f "$NAME" 2>/dev/null || true

# ── 5. 启动容器 ──
# Base Testnet relay（积分充值/提现同步）：RPC/合约地址写死在 config/test.go（防注入）；
# 扫描起点默认 Token 部署块（CodeAt 二分自动探测），可用 RELAY_FROM_BLOCK_<chainID> 覆盖。
docker run -d \
    --name "$NAME" \
    --restart unless-stopped \
    -v "$DSECRET_DIR:/token_chain_data" \
    -p "$SIDE_CHAIN_PORT:$SIDE_CHAIN_PORT" \
    -p "$SIDE_CHAIN_RPC_PORT:$SIDE_CHAIN_RPC_PORT" \
    -p "$GQL_PORT:$GQL_PORT" \
    -e "SIDE_CHAIN_PORT=$SIDE_CHAIN_PORT" \
    -e "SIDE_CHAIN_RPC_PORT=$SIDE_CHAIN_RPC_PORT" \
    -e "GQL_PORT=$GQL_PORT" \
    -e "CHAIN_ENV=$CHAIN_ENV" \
    -e "OE_SIMULATION=1" \
    -e "SGX_VERIFY_SERVICE_URL=http://$SVS_HOST:8004" \
    -e "LOG_API_TOKEN=$LOG_API_TOKEN" \
    -e "RELAY_FROM_BLOCK_84532=${RELAY_FROM_BLOCK_84532:-58640908}" \
    -e "NOTIFY_PUSH_SECRET=$NOTIFY_PUSH_SECRET" \
    -e "NOTIFY_ACTIVES_URL=$NOTIFY_ACTIVES_URL" \
    -e "LOCAL_TUNNEL_P2P_STUN=${LOCAL_TUNNEL_P2P_STUN-test-api.computeflux.ai:19001}" \
    "$IMAGE" || { echo "ERROR: docker run failed." 1>&2; exit 1; }

docker ps --filter "name=$NAME"

# ── 6. 启动检查 ──
sleep 3
if [ -n "$(docker ps -q --filter "name=$NAME" --filter status=running)" ]; then
    echo "Container '$NAME' started (image: $IMAGE). Recent logs:"
    docker logs --tail 30 "$NAME" 2>&1
    if [ "${TAIL:-0}" = "1" ]; then
        echo "Tailing logs (Ctrl+C to stop watching, container keeps running):"
        docker logs -f "$NAME"
    fi
else
    echo "ERROR: container '$NAME' failed to stay running. Recent logs:" 1>&2
    docker logs --tail 50 "$NAME" 2>&1
    exit 1
fi