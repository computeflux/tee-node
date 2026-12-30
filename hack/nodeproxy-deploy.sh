#!/usr/bin/env bash
set -euo pipefail

# nodeproxy-deploy.sh — 部署 nodeproxy L7 转发（test / main 双环境并存）
#
# 入口:
#   NP_ENV=test（默认，兼容原 computefluxtest）: ./hack/nodeproxy-deploy-to-test.sh <command>
#   NP_ENV=main（computeflux）:              ./hack/nodeproxy-deploy-to-main.sh <command>
#   也可直接: ./hack/nodeproxy-deploy.sh <command>（NP_ENV 环境变量选择 profile）
#
# 架构:
#   客户端(HTTPS/HTTP) → VPS(proxy-server:8443, L7 反代, 可选 TLS 终结)
#     → yamux 隧道(:7000, mTLS, TCP 多路复用) → 节点机(proxy-agent)
#     → 127.0.0.1:30152 (明文 HTTP 回源, 连接池复用)
#
# 说明:
#   - 本脚本自动处理 mTLS 隧道证书（server↔agent 内部通信）的生成与分发。
#   - 业务口 TLS 终结（客户端→VPS 段）：默认复用内部 CA 的 server.pem/server.key
#     （SAN 含 NP_PUBLIC_DOMAIN，客户端需信任该 CA）；可用 NP_PUBLIC_TLS_CERT/KEY
#     指定公网证书（如 Let's Encrypt，脚本负责分发）；NP_PUBLIC_TLS_DISABLED=1
#     则业务口服务明文 HTTP（客户端用 http://）。脚本不签发公网证书。
#   - 回源目标（NP_LOCAL_TARGET）必须是明文 HTTP（30152 已改为 http）。
#
# 用法:
#   ./hack/nodeproxy-deploy-to-test.sh <command>
#
# Commands:
#   build         构建 proxy-server / proxy-agent 二进制
#   ca            生成 mTLS 内部 CA + server/agent 证书（幂等，已存在则复用）
#   deploy        build + ca + 部署 server 到 VPS + 部署 agent 到节点机
#   deploy-server 仅部署 proxy-server 到 VPS（含证书分发）
#   deploy-agent  仅部署 proxy-agent 到节点机（含证书分发）
#   status        查看远程服务状态
#   logs          跟随远程日志
#   restart       重启远程服务
#   stop          停止远程服务
#
# 环境变量（覆盖默认值）:
#   NP_ENV            环境 profile: test（默认）| main；test=computefluxtest，
#                    main=computeflux，两者证书目录/系统服务/配置目录互相独立，可并存
#   NP_VPS_HOST        VPS SSH 地址（test 默认: computefluxtest；main 默认: computeflux）
#   NP_AGENT_HOST      节点机 SSH 地址（当前脚本 agent 部署在本机，不走 SSH，保留兼容）
#   NP_NODE_ID         节点 ID，须与证书 CN 及 server.yaml nodes[].id 一致（默认: node-01）
#   NP_BUSINESS_PORT   公网业务口（默认: 8443）
#   NP_TUNNEL_PORT     agent 隧道口（默认: 7000）
#   NP_LOCAL_TARGET    节点本地转发目标（默认: 127.0.0.1:30152）
#   NP_LOCAL_TUNNEL_PORT   公网 19000/tcp 转发监听端口（默认: 19000）
#   NP_LOCAL_TUNNEL_TARGET 节点本机 local_tunnel 目标（默认: 127.0.0.1:19000）
#   NP_FORWARD_TARGETS agent 允许的 raw 转发目标白名单（默认: 等于 NP_LOCAL_TUNNEL_TARGET，即 127.0.0.1:19000）
#   NP_STUN_PORT       UDP STUN-lite 监听端口（默认: 19001）
#   NP_PUBLIC_ADDR     公开入口地址（默认: <NP_PUBLIC_DOMAIN>:<NP_BUSINESS_PORT>）
#   NP_PUBLIC_DOMAIN   公开域名（默认: api.computeflux.ai）
#   NP_PUBLIC_TLS_CERT/KEY  业务口 TLS 终结用的公网证书（可选；未设时默认用
#                           cache/node0/.../ssl_back 的 Let's Encrypt 证书，
#                           再回退内部 CA server.pem，SAN 含 NP_PUBLIC_DOMAIN）
#   NP_PUBLIC_TLS_DISABLED  1 = 业务口不终结 TLS，服务明文 HTTP（客户端用 http://）
#   NP_DIR             远程证书/配置目录（默认: /etc/nodeproxy）
#   NP_GEOIP_MODE      geoip 模式: cidr | geoip2（默认: cidr）
#   NP_BUILD_DIR       本地构建输出目录（默认: <repo>/hack/build/proxy）

# -------------------------------------------------
# Resolve script directory → repo root
# -------------------------------------------------
SOURCE="$0"
while [ -h "$SOURCE" ]; do
    DIR="$(cd -P "$(dirname "$SOURCE")" && pwd)"
    SOURCE="$(readlink "$SOURCE")"
    [[ $SOURCE != /* ]] && SOURCE="$DIR/$SOURCE"
done
SCRIPT_DIR="$(cd -P "$(dirname "$SOURCE")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

# 不要用 sudo 运行整个脚本：sudo 会重置 PATH，导致找不到用户安装的 go/openssl 等工具。
# 脚本只在需要 root 的步骤（本机安装 agent / systemctl 等）内部调用 sudo。
if [[ "${EUID:-$(id -u)}" -eq 0 && -n "${SUDO_USER:-}" ]]; then
    echo "ERROR: 请以普通用户运行本脚本，不要 sudo 整个脚本（脚本仅在需要 root 的步骤内部调用 sudo）。" >&2
    exit 1
fi

# -------------------------------------------------
# Helpers
# -------------------------------------------------
log() { echo "[nodeproxy] $*"; }
err() { echo "[nodeproxy] ERROR: $*" >&2; exit 1; }

# -------------------------------------------------
# Configuration
# -------------------------------------------------
PROXY_SRC="$REPO_ROOT/tools/proxy"

# ── 环境 profile：test（默认，兼容原 computefluxtest）/ main（computeflux 双活） ──
# test 与 main 使用独立的配置目录、证书目录和 systemd 服务名，
# 因此可以在同一台 VPS / 同一台节点机上同时部署两套，互不影响。
NP_ENV="${NP_ENV:-test}"
case "$NP_ENV" in
    test)
        NP_VPS_HOST="${NP_VPS_HOST:-computefluxtest}"
        NP_PUBLIC_DOMAIN="${NP_PUBLIC_DOMAIN:-api.computeflux.ai}"
        NP_DIR="${NP_DIR:-/etc/nodeproxy}"
        NP_BUILD_DIR="${NP_BUILD_DIR:-$REPO_ROOT/hack/build/proxy}"
        NP_SERVER_SERVICE="${NP_SERVER_SERVICE:-nodeproxy-server.service}"
        NP_AGENT_SERVICE="${NP_AGENT_SERVICE:-nodeproxy-agent.service}"
        ;;
    main)
        NP_VPS_HOST="${NP_VPS_HOST:-computeflux}"
        NP_PUBLIC_DOMAIN="${NP_PUBLIC_DOMAIN:-api.computeflux.ai}"
        NP_DIR="${NP_DIR:-/etc/nodeproxy-main}"
        NP_BUILD_DIR="${NP_BUILD_DIR:-$REPO_ROOT/hack/build/proxy-main}"
        NP_SERVER_SERVICE="${NP_SERVER_SERVICE:-nodeproxy-server-main.service}"
        NP_AGENT_SERVICE="${NP_AGENT_SERVICE:-nodeproxy-agent-main.service}"
        ;;
    *)
        err "unknown NP_ENV: $NP_ENV (expect test|main)"
        ;;
esac

# agent 部署在本机（运行 tee-node 的机器），不走 SSH
# NP_SERVER_URL: agent 连接 VPS 的地址（须是 VPS 真实 IP 或可解析域名，不能用 SSH 别名）
NP_SERVER_URL="${NP_SERVER_URL:-}"
NP_NODE_ID="${NP_NODE_ID:-node-01}"
NP_BUSINESS_PORT="${NP_BUSINESS_PORT:-8443}"
NP_TUNNEL_PORT="${NP_TUNNEL_PORT:-7000}"
NP_LOCAL_TARGET="${NP_LOCAL_TARGET:-127.0.0.1:30152}"
NP_LOCAL_TUNNEL_PORT="${NP_LOCAL_TUNNEL_PORT:-19000}"
NP_LOCAL_TUNNEL_TARGET="${NP_LOCAL_TUNNEL_TARGET:-127.0.0.1:19000}"
NP_STUN_PORT="${NP_STUN_PORT:-19001}"
NP_FORWARD_TARGETS="${NP_FORWARD_TARGETS:-}"
NP_PUBLIC_ADDR="${NP_PUBLIC_ADDR:-${NP_PUBLIC_DOMAIN}:${NP_BUSINESS_PORT}}"
# 业务口 TLS 终结（客户端→VPS 段）：
#   默认复用内部 CA 的 server.pem/server.key（SAN 含 NP_PUBLIC_DOMAIN）；
#   NP_PUBLIC_TLS_CERT/KEY 指定公网证书时优先（脚本会分发到 VPS）；
#   NP_PUBLIC_TLS_DISABLED=1 则业务口明文 HTTP。
NP_PUBLIC_TLS_DISABLED="${NP_PUBLIC_TLS_DISABLED:-0}"
NP_PUBLIC_TLS_CERT="${NP_PUBLIC_TLS_CERT:-}"
NP_PUBLIC_TLS_KEY="${NP_PUBLIC_TLS_KEY:-}"
NP_GEOIP_MODE="${NP_GEOIP_MODE:-cidr}"
# agent 连接 server 的地址：若未设置，通过 VPS 公网出口 IP 探测
if [[ -z "$NP_SERVER_URL" ]]; then
    _vps_ip=$(ssh -o ConnectTimeout=5 "$NP_VPS_HOST" "curl -fsS --max-time 5 https://api.ipify.org 2>/dev/null || curl -fsS --max-time 5 ifconfig.me 2>/dev/null || true" 2>/dev/null || true)
    if [[ -z "$_vps_ip" ]]; then
        # 回退 1：SSH 配置里的真实 HostName（通常是公网 IP/域名）
        _ssh_host=$(ssh -G "$NP_VPS_HOST" 2>/dev/null | awk '$1=="hostname"{print $2; exit}' || true)
        if [[ -n "$_ssh_host" && "$_ssh_host" != "$NP_VPS_HOST" ]]; then
            _vps_ip="$_ssh_host"
        fi
    fi
    if [[ -z "$_vps_ip" ]]; then
        # 回退 2：公开域名解析的 IP
        _vps_ip=$(getent ahostsv4 "$NP_PUBLIC_DOMAIN" 2>/dev/null | awk 'NR==1{print $1}' || true)
    fi
    if [[ -n "$_vps_ip" ]]; then
        NP_SERVER_URL="$_vps_ip:$NP_TUNNEL_PORT"
    else
        # 回退 3：用 VPS 内网 IP（仅同机/同网段部署有效）
        _vps_ip=$(ssh -o ConnectTimeout=5 "$NP_VPS_HOST" "hostname -I 2>/dev/null | awk '{print \$1}'" 2>/dev/null || true)
        NP_SERVER_URL="${_vps_ip:-127.0.0.1}:$NP_TUNNEL_PORT"
        log "WARN: 无法获取 VPS 公网 IP，NP_SERVER_URL 回退到 $NP_SERVER_URL"
    fi
fi

NP_CERT_DIR_LOCAL="$NP_BUILD_DIR/certs"
NP_SERVER_BIN="$NP_BUILD_DIR/proxy-server"
NP_AGENT_BIN="$NP_BUILD_DIR/proxy-agent"

remote_exec() {
    local host="$1"; shift
    ssh "$host" "$@"
}

# -------------------------------------------------
# Build
# -------------------------------------------------
cmd_build() {
    log "Building proxy binaries..."
    mkdir -p "$NP_BUILD_DIR"
    (
        cd "$PROXY_SRC"
        go build -o "$NP_SERVER_BIN" ./cmd/proxy-server
        go build -o "$NP_AGENT_BIN"  ./cmd/proxy-agent
    )
    log "Built: $NP_SERVER_BIN, $NP_AGENT_BIN"
}

# -------------------------------------------------
# Generate mTLS certificates (internal CA + server + agent)
# -------------------------------------------------
cmd_ca() {
    log "Generating mTLS certificates in $NP_CERT_DIR_LOCAL ..."
    mkdir -p "$NP_CERT_DIR_LOCAL"

    # SAN: DNS name + VPS IP (if resolvable)
    local san="DNS:$NP_PUBLIC_DOMAIN"
    local vps_ip
    vps_ip=$(ssh -o ConnectTimeout=5 "$NP_VPS_HOST" "hostname -I 2>/dev/null | awk '{print \$1}'" 2>/dev/null || true)
    if [[ -n "$vps_ip" ]]; then
        san="$san,IP:$vps_ip"
        log "  Server SAN: $san"
    else
        log "  Server SAN: $san (VPS IP not resolved, DNS only)"
    fi

    bash "$PROXY_SRC/deploy/ca-init.sh" \
        --dir "$NP_CERT_DIR_LOCAL" \
        --server-san "$san" \
        --node-ids "$NP_NODE_ID"

    log "mTLS certificates ready."
}

# -------------------------------------------------
# Distribute certs to a remote host
# -------------------------------------------------
distribute_certs() {
    local host="$1"; shift
    local files=("$@")

    remote_exec "$host" "sudo mkdir -p $NP_DIR"

    # Stage files locally then rsync
    local staging="/tmp/nodeproxy-cert-stage-$$"
    mkdir -p "$staging"
    cp "${files[@]}" "$staging/"

    rsync -avz -e ssh "$staging/" "$host:/tmp/nodeproxy-cert-stage/"
    rm -rf "$staging"

    remote_exec "$host" bash -s <<REMOTE_EOF
set -euo pipefail
for f in /tmp/nodeproxy-cert-stage/*; do
    sudo mv "\$f" $NP_DIR/
    chmod 644 "$NP_DIR/\$(basename \$f)"
done
# Tighten private keys
for f in $NP_DIR/*.key; do
    [[ -f "\$f" ]] && sudo chmod 600 "\$f"
done
sudo chown root:root $NP_DIR/*.pem $NP_DIR/*.key 2>/dev/null || true
rm -rf /tmp/nodeproxy-cert-stage
REMOTE_EOF

    log "Certs distributed to $host:$NP_DIR"
}

# -------------------------------------------------
# Deploy proxy-server to VPS
# -------------------------------------------------
cmd_deploy_server() {
    cmd_build
    cmd_ca

    log "Deploying proxy-server to $NP_VPS_HOST ..."

    # Distribute server-side certs
    distribute_certs "$NP_VPS_HOST" \
        "$NP_CERT_DIR_LOCAL/ca.pem" \
        "$NP_CERT_DIR_LOCAL/server.pem" \
        "$NP_CERT_DIR_LOCAL/server.key"

    # Sync binary
    rsync -avz -e ssh "$NP_SERVER_BIN" "$NP_VPS_HOST:/tmp/nodeproxy-server"
    remote_exec "$NP_VPS_HOST" "sudo mv /tmp/nodeproxy-server /usr/local/bin/proxy-server && sudo chmod 755 /usr/local/bin/proxy-server"

    # Generate server.yaml
    local geoip_line
    if [[ "$NP_GEOIP_MODE" == "cidr" ]]; then
        geoip_line="  cidr_list: $NP_DIR/cn.cidrs"
        remote_exec "$NP_VPS_HOST" "test -f $NP_DIR/cn.cidrs" || {
            rsync -avz -e ssh "$PROXY_SRC/configs/cn.cidrs.example" "$NP_VPS_HOST:/tmp/cn.cidrs"
            remote_exec "$NP_VPS_HOST" "sudo mv /tmp/cn.cidrs $NP_DIR/cn.cidrs && sudo chmod 644 $NP_DIR/cn.cidrs"
        }
    else
        geoip_line="  db: $NP_DIR/GeoLite2-Country.mmdb"
    fi

    # 业务口 TLS 终结配置（可选）
    local business_tls_block=""
    local scheme="http"
    if [[ "$NP_PUBLIC_TLS_DISABLED" != "1" ]]; then
        scheme="https"
        # 证书优先级：NP_PUBLIC_TLS_CERT/KEY > 本地 ssl_back 公网证书（Let's Encrypt，
        # 客户端直接信任）> 内部 CA server.pem（客户端需信任该 CA）
        local ssl_back="$REPO_ROOT/cache/node0/token_chain_data/ssl_back"
        if [[ -z "$NP_PUBLIC_TLS_CERT" && -f "$ssl_back/ser.pem" && -f "$ssl_back/ser.key" ]]; then
            NP_PUBLIC_TLS_CERT="$ssl_back/ser.pem"
            NP_PUBLIC_TLS_KEY="$ssl_back/ser.key"
            log "  业务口证书: ssl_back 公网证书 (Let's Encrypt)"
        fi
        local biz_cert biz_key
        if [[ -n "$NP_PUBLIC_TLS_CERT" ]]; then
            # 公网证书：分发到 VPS 后引用
            [[ -f "$NP_PUBLIC_TLS_CERT" && -f "$NP_PUBLIC_TLS_KEY" ]] || err "NP_PUBLIC_TLS_CERT/KEY 文件不存在"
            rsync -avz -e ssh "$NP_PUBLIC_TLS_CERT" "$NP_VPS_HOST:/tmp/nodeproxy-public.pem"
            remote_exec "$NP_VPS_HOST" "sudo mv /tmp/nodeproxy-public.pem $NP_DIR/public.pem && sudo chmod 644 $NP_DIR/public.pem"
            rsync -avz -e ssh "$NP_PUBLIC_TLS_KEY" "$NP_VPS_HOST:/tmp/nodeproxy-public.key"
            remote_exec "$NP_VPS_HOST" "sudo mv /tmp/nodeproxy-public.key $NP_DIR/public.key && sudo chmod 600 $NP_DIR/public.key"
            biz_cert="$NP_DIR/public.pem"
            biz_key="$NP_DIR/public.key"
        else
            biz_cert="$NP_DIR/server.pem"
            biz_key="$NP_DIR/server.key"
        fi
        business_tls_block="
# 业务口 TLS 终结（客户端→VPS 段加密；TLS 握手只在客户端↔VPS 完成）
business_tls:
  cert: $biz_cert
  key:  $biz_key"
    fi

    remote_exec "$NP_VPS_HOST" "sudo tee $NP_DIR/server.yaml > /dev/null" <<YAML_EOF
# nodeproxy server config — generated by nodeproxy-deploy.sh (env=$NP_ENV)
listen: ":$NP_BUSINESS_PORT"
tunnel_listen: ":$NP_TUNNEL_PORT"
public_addr: "$NP_PUBLIC_ADDR"$business_tls_block

geoip:
  mode: $NP_GEOIP_MODE
$geoip_line
  cn_region: cn
  default_region: other

policy:
  fallback: cross
  affinity_ttl: 0

limits:
  max_conns_per_ip: 64            # per-IP 并发请求上限（L7 按在途请求计）
  new_conns_per_ip_per_sec: 50    # per-IP 新建请求速率上限（L7 按请求计，非 TCP 连接）
  max_conns_total: 10000
  idle_timeout: 10m               # 业务口 keep-alive 空闲回收

nodes:
  - { id: $NP_NODE_ID, region: cn }

port_forwards:
  - name: local-tunnel
    listen: ":$NP_LOCAL_TUNNEL_PORT"
    protocol: tcp
    node: "$NP_NODE_ID"
    local: "$NP_LOCAL_TUNNEL_TARGET"
  - name: stun
    listen: ":$NP_STUN_PORT"
    protocol: udp
    mode: stun

tls:
  ca:   $NP_DIR/ca.pem
  cert: $NP_DIR/server.pem
  key:  $NP_DIR/server.key

timeouts:
  register_timeout: 10s
  heartbeat_timeout: 45s
  stream_dial_timeout: 5s
  watchdog_interval: 10s
YAML_EOF

    # Install systemd service
    remote_exec "$NP_VPS_HOST" "sudo tee /etc/systemd/system/$NP_SERVER_SERVICE > /dev/null" <<SERVICE_EOF
[Unit]
Description=nodeproxy public forwarder [$NP_ENV] (L7 geo split, business :$NP_BUSINESS_PORT)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/local/bin/proxy-server -config $NP_DIR/server.yaml
Restart=always
RestartSec=3
LimitNOFILE=65535
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
SERVICE_EOF

    remote_exec "$NP_VPS_HOST" "sudo systemctl daemon-reload && sudo systemctl enable $NP_SERVER_SERVICE && sudo systemctl restart $NP_SERVER_SERVICE"
    log "proxy-server deployed on $NP_VPS_HOST (business :$NP_BUSINESS_PORT, tunnel :$NP_TUNNEL_PORT)"
}

# -------------------------------------------------
# Deploy proxy-agent to LOCAL machine (where tee-node runs)
# -------------------------------------------------
cmd_deploy_agent() {
    cmd_build
    # Ensure certs exist locally (generated by cmd_ca in deploy-server, or standalone)
    [[ -f "$NP_CERT_DIR_LOCAL/agent-$NP_NODE_ID.pem" ]] || cmd_ca

    log "Deploying proxy-agent locally (→ $NP_LOCAL_TARGET via VPS $NP_SERVER_URL) ..."

    # Install binary locally: 旧进程可能还在运行，直接 cp 会报
    # ETXTBSY (Text file busy)；先写临时文件再 mv（原子替换目录项，
    # 运行中的旧进程不受影响，restart 后新进程用新二进制）
    sudo mkdir -p "$NP_DIR"
    sudo cp "$NP_AGENT_BIN" /usr/local/bin/proxy-agent.new
    sudo chmod 755 /usr/local/bin/proxy-agent.new
    sudo mv -f /usr/local/bin/proxy-agent.new /usr/local/bin/proxy-agent

    # Install certs locally
    sudo cp "$NP_CERT_DIR_LOCAL/ca.pem" "$NP_DIR/ca.pem"
    sudo cp "$NP_CERT_DIR_LOCAL/agent-$NP_NODE_ID.pem" "$NP_DIR/agent-$NP_NODE_ID.pem"
    sudo cp "$NP_CERT_DIR_LOCAL/agent-$NP_NODE_ID.key" "$NP_DIR/agent-$NP_NODE_ID.key"
    sudo chmod 644 "$NP_DIR/ca.pem" "$NP_DIR/agent-$NP_NODE_ID.pem"
    sudo chmod 600 "$NP_DIR/agent-$NP_NODE_ID.key"
    sudo chown root:root "$NP_DIR/ca.pem" "$NP_DIR/agent-$NP_NODE_ID.pem" "$NP_DIR/agent-$NP_NODE_ID.key"

    # Generate agent.env locally
    # NP_FORWARD_TARGETS 默认与 local_tunnel 目标一致（默认 127.0.0.1:19000）；
    # 用于非回环目标（如容器 IP）的显式白名单。
    local forward_targets="${NP_FORWARD_TARGETS:-$NP_LOCAL_TUNNEL_TARGET}"
    sudo tee "$NP_DIR/agent.env" > /dev/null <<ENV_EOF
# nodeproxy agent config — generated by nodeproxy-deploy.sh (env=$NP_ENV)
NP_SERVER_URLS=$NP_SERVER_URL
NP_NODE_ID=$NP_NODE_ID
NP_LOCAL_TARGET=$NP_LOCAL_TARGET
NP_FORWARD_TARGETS=$forward_targets
NP_CERT=$NP_DIR/agent-$NP_NODE_ID.pem
NP_KEY=$NP_DIR/agent-$NP_NODE_ID.key
NP_CA=$NP_DIR/ca.pem
NP_HEARTBEAT=15s
NP_IDLE_TIMEOUT=10m
NP_LOG_LEVEL=info
ENV_EOF
    sudo chmod 600 "$NP_DIR/agent.env"

    # Install systemd service locally
    sudo tee /etc/systemd/system/$NP_AGENT_SERVICE > /dev/null <<SERVICE_EOF
[Unit]
Description=nodeproxy agent [$NP_ENV] (tee-node sidecar → $NP_LOCAL_TARGET)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
EnvironmentFile=$NP_DIR/agent.env
ExecStart=/usr/local/bin/proxy-agent
Restart=always
RestartSec=3
LimitNOFILE=65535
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
SERVICE_EOF

    sudo systemctl daemon-reload
    sudo systemctl enable $NP_AGENT_SERVICE
    sudo systemctl restart $NP_AGENT_SERVICE
    log "proxy-agent deployed locally (→ $NP_LOCAL_TARGET, server: $NP_SERVER_URL)"
}

# -------------------------------------------------
# Full deploy
# -------------------------------------------------
cmd_deploy() {
    cmd_deploy_server
    cmd_deploy_agent
    local scheme="http"
    [[ "$NP_PUBLIC_TLS_DISABLED" != "1" ]] && scheme="https"
    log ""
    log "Full deploy complete."
    log "  Public entry: $scheme://$NP_PUBLIC_ADDR/v1"
    log "  Flow: client → VPS:$NP_BUSINESS_PORT (L7, TLS 终结) → yamux 隧道(TCP 多路复用) → agent → $NP_LOCAL_TARGET (明文 HTTP 回源)"
    log "  Port forwards: VPS:$NP_LOCAL_TUNNEL_PORT/tcp → agent → $NP_LOCAL_TUNNEL_TARGET (local_tunnel)"
    log "                 VPS:$NP_STUN_PORT/udp STUN-lite（P2P 打洞地址反射）"
    log "  P2P 直连(可选): 节点 tee-node 设置 LOCAL_TUNNEL_P2P_STUN=<VPS公网IP>:$NP_STUN_PORT 后重启启用（未设置则仅走 relay）"
    log ""
    log "  Note: mTLS certs are for the internal server↔agent tunnel only."
    log "  Origin ($NP_LOCAL_TARGET) is plain HTTP; business-port TLS is terminated at the VPS."
    if [[ "$NP_PUBLIC_TLS_DISABLED" != "1" && -z "$NP_PUBLIC_TLS_CERT" ]]; then
        log "  业务口证书 = 内部 CA 的 server.pem（SAN: $NP_PUBLIC_DOMAIN）；"
        log "  客户端需信任该 CA，否则设 NP_PUBLIC_TLS_DISABLED=1 用 http:// 或提供公网证书。"
    fi
}

# -------------------------------------------------
# Management
# -------------------------------------------------
cmd_status() {
    echo "=== VPS ($NP_VPS_HOST) — $NP_SERVER_SERVICE ==="
    remote_exec "$NP_VPS_HOST" "sudo systemctl status $NP_SERVER_SERVICE --no-pager" 2>/dev/null || echo "(unreachable or not installed)"
    echo ""
    echo "=== Agent (local) — $NP_AGENT_SERVICE ==="
    sudo systemctl status $NP_AGENT_SERVICE --no-pager 2>/dev/null || echo "(not installed)"
}

cmd_logs() {
    echo "=== VPS logs ($NP_SERVER_SERVICE) ==="
    remote_exec "$NP_VPS_HOST" "sudo journalctl -u $NP_SERVER_SERVICE -f -o cat --no-hostname --since '2 minutes ago'" &
    local server_pid=$!
    echo "=== Agent logs (local, $NP_AGENT_SERVICE) ==="
    sudo journalctl -u $NP_AGENT_SERVICE -f -o cat --no-hostname --since '2 minutes ago'
    kill $server_pid 2>/dev/null || true
}

cmd_restart() {
    log "Restarting server on $NP_VPS_HOST ..."
    remote_exec "$NP_VPS_HOST" "sudo systemctl restart $NP_SERVER_SERVICE"
    log "Restarting agent (local) ..."
    sudo systemctl restart $NP_AGENT_SERVICE
    log "Done."
}

cmd_stop() {
    log "Stopping server on $NP_VPS_HOST ..."
    remote_exec "$NP_VPS_HOST" "sudo systemctl stop $NP_SERVER_SERVICE"
    log "Stopping agent (local) ..."
    sudo systemctl stop $NP_AGENT_SERVICE
    log "Done."
}

# -------------------------------------------------
# Usage
# -------------------------------------------------
show_usage() {
    cat <<EOF
Usage: $0 <command>

Commands:
  build         Build proxy-server / proxy-agent binaries
  ca            Generate mTLS certificates (internal CA + server + agent)
  deploy        Full deploy: build + ca + certs + server(VPS) + agent(node)
  deploy-server Deploy proxy-server to VPS (incl. cert generation & distribution)
  deploy-agent  Deploy proxy-agent locally (this machine, incl. cert install)
  status        Check service status (VPS remote + agent local)
  logs          Tail logs (VPS server remote + agent local)
  restart       Restart services
  stop          Stop services

Note:
  This script handles mTLS certs for the internal server↔agent tunnel.
  Business port (8443) is L7: TLS terminated at the VPS (default: internal
  CA server cert, SAN covers NP_PUBLIC_DOMAIN); origin (30152) is plain HTTP.

Environment overrides:
  NP_ENV=$NP_ENV (test|main；main 默认 VPS=computeflux、服务名 nodeproxy-*-main.service)
  NP_VPS_HOST=$NP_VPS_HOST
  NP_SERVER_URL=$NP_SERVER_URL (auto-detected from VPS IP if unset)
  NP_NODE_ID=$NP_NODE_ID
  NP_BUSINESS_PORT=$NP_BUSINESS_PORT
  NP_TUNNEL_PORT=$NP_TUNNEL_PORT
  NP_LOCAL_TARGET=$NP_LOCAL_TARGET
  NP_LOCAL_TUNNEL_PORT=$NP_LOCAL_TUNNEL_PORT
  NP_LOCAL_TUNNEL_TARGET=$NP_LOCAL_TUNNEL_TARGET
  NP_STUN_PORT=$NP_STUN_PORT
  NP_FORWARD_TARGETS=$NP_FORWARD_TARGETS
  NP_PUBLIC_DOMAIN=$NP_PUBLIC_DOMAIN
  NP_PUBLIC_TLS_DISABLED=$NP_PUBLIC_TLS_DISABLED
  NP_PUBLIC_TLS_CERT=$NP_PUBLIC_TLS_CERT
  NP_PUBLIC_TLS_KEY=$NP_PUBLIC_TLS_KEY
  NP_GEOIP_MODE=$NP_GEOIP_MODE
  NP_DIR=$NP_DIR
  NP_SERVER_SERVICE=$NP_SERVER_SERVICE
  NP_AGENT_SERVICE=$NP_AGENT_SERVICE
  NP_BUILD_DIR=$NP_BUILD_DIR
EOF
}

# -------------------------------------------------
# Dispatch
# -------------------------------------------------
CMD="${1:-help}"
case "$CMD" in
    build)         cmd_build ;;
    ca)            cmd_ca ;;
    deploy)        cmd_deploy ;;
    deploy-server) cmd_deploy_server ;;
    deploy-agent)  cmd_deploy_agent ;;
    status)        cmd_status ;;
    logs)          cmd_logs ;;
    restart)       cmd_restart ;;
    stop)          cmd_stop ;;
    help|--help|-h) show_usage ;;
    *)             show_usage; exit 1 ;;
esac