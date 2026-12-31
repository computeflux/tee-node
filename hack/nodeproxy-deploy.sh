#!/usr/bin/env bash
set -euo pipefail

# nodeproxy-deploy.sh — 部署 nodeproxy L7 转发（main 环境；默认开启双域名合并转发）
#
# 入口:
#   ./hack/nodeproxy-deploy.sh <command>（NP_ENV 默认 main；原包装入口
#   nodeproxy-deploy-to-main.sh 已删除——它只是设同一默认值后 exec 本脚本）
#
# 原 test 环境（computefluxtest / NP_ENV=test）已下线：test-api.computeflux.ai
# 合并到 main VPS，默认双域名转发（:8443=api.computeflux.ai，:443=test-api.computeflux.ai）。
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
#   - 隧道信道可切换：server 默认同时监听 TCP(yamux) + QUIC(UDP) 双信道
#     （tunnel_udp_listen，与 tunnel_listen 同端口号；NP_TUNNEL_UDP=0 关）；
#     agent 用 NP_TUNNEL_TRANSPORT 选择偏好顺序：默认 quic = UDP 为主、TCP 兜底
#     （"quic://host:port,host:port"），tcp = 纯 TCP（旧行为），quic-only = 仅 QUIC。
#     两信道帧协议完全一致，旧 TCP agent 不受影响；详见 tools/proxy/design.md §14。
#
# 用法:
#   ./hack/nodeproxy-deploy.sh <command>
#
# Commands（每个组件独立部署，deploy-server 不会连带部署任何 agent；无链式 full-deploy）:
#   build         构建 proxy-server / proxy-agent 二进制
#   ca            生成 mTLS 内部 CA + server/agent 证书（幂等，已存在则复用）
#   deploy-server     仅部署 proxy-server 到 VPS（证书分发 + server.yaml + 服务）
#   deploy-main-agent 仅部署主 agent 到本机（node=$NP_NODE_ID；配置 $NP_DIR、二进制 /usr/local/bin/proxy-agent）
#   deploy-test-agent 仅部署第二 agent 到本机（双域名合并；node=$NP_TEST_NODE_ID 服务 $NP_TEST_DOMAIN；
#                   配置 $NP_TEST_AGENT_DIR、二进制 $NP_TEST_AGENT_BIN_INSTALL，与主 agent 完全独立）
#   status        查看服务状态（VPS server + 本机 agents）
#   logs          跟随日志
#   restart       重启已安装的服务
#   stop          停止已安装的服务
#
# 本地暂存布局（$NP_BUILD_DIR = hack/build/proxy-main，整树 gitignored）:
#   certs/        证书母本 — ca-init.sh 幂等生成；ca.key 只在这里，绝不分发外传
#   server/       ① proxy-server 部署包: binary + server.yaml.rendered + certs/{ca,server}.* → VPS /etc/nodeproxy-main
#   agent-main/   ② 主 agent 部署包: proxy-agent + certs/{ca,agent-node-01}.* → 本机 /etc/nodeproxy-main（api.computeflux.ai）
#   agent-test/   ③ 第二 agent 部署包: proxy-agent（同主 agent 同源）+ certs/{ca,agent-test-node-01}.* → 本机 /etc/nodeproxy-test（test-api.computeflux.ai）
# 各 deploy-* 命令只从自己的组件目录取件安装；cmd_build/cmd_ca 更新母本后自动
# 拆分同步（cp -f 覆盖，不会漂移），并在根目录生成 README 说明布局。
#
# 环境变量（覆盖默认值）:
#   NP_ENV            环境 profile: 仅支持 main（默认）。原 test 环境（computefluxtest）
#                    已下线，test-api.computeflux.ai 并入 main 双域名转发
#   NP_VPS_HOST        VPS SSH 地址（默认: computeflux）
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
#   NP_TEST_DOMAIN      合并进 main 转发的第二域名（默认: test-api.computeflux.ai；
#                           显式设空串 = 关闭合并回到单域名）。开启时以下项自动内置默认：
#                           NP_LISTEN_EXTRA=":443"、NP_TEST_NODE_ID=test-node-01、
#                           NP_VHOSTS="主域名→NP_NODE_ID;第二域名→NP_TEST_NODE_ID"（两域
#                           名各自专属 agent）、NP_PUBLIC_TLS_TEST_CERT/KEY=hack/ssl/test/<域名>-{fullchain,privkey}.pem
#   NP_TEST_NODE_ID     第二个 agent 的节点 ID（默认 test-node-01；须与证书 CN 及 server.yaml nodes[].id 一致）
#   NP_TEST_AGENT_SERVICE  第二个 agent 的 systemd 服务名（默认: nodeproxy-agent-test.service）
#   NP_TEST_AGENT_DIR   第二个 agent 的本机配置目录（默认: /etc/nodeproxy-test）
#   NP_TEST_AGENT_BIN_INSTALL 第二个 agent 的二进制安装路径（默认: /usr/local/bin/proxy-agent-test；
#                           与主 agent 的 /usr/local/bin/proxy-agent 独立，互不影响）
#   NP_TEST_LOCAL_TARGET  第二个 agent 回源目标（默认同 NP_LOCAL_TARGET；可指向不同 tee-node）
#   NP_PUBLIC_TLS_TEST_CERT/KEY  第二个域名的业务口证书对（business_tls 以 certs 池
#                           形式生成，proxy-server 按 SNI 自动选证书；默认取 hack/ssl/test/）
#   NP_LISTEN_EXTRA        额外业务口监听（逗号分隔，如 ":443"）：多域名共用同一
#                           L7 路由/vhosts/证书池（server.yaml listen_extra；默认 ":443"）
#   NP_VHOSTS              按域名拆分节点池："域名1=node1[,node2];域名2=node3"
#                           （节点 ID 目前仅支持 NP_NODE_ID；未列出的域名走 GeoIP 全局
#                           路由；默认 "主域名→NP_NODE_ID;第二域名→NP_TEST_NODE_ID"）
#   NP_DIR             远程证书/配置目录（main profile 默认: /etc/nodeproxy-main）
#   NP_GEOIP_MODE      geoip 模式: cidr | geoip2（默认: cidr）
#   NP_BUILD_DIR       本地构建输出目录（main profile 默认: <repo>/hack/build/proxy-main）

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

# 节点 ID 是否在本次部署可引用的节点集合内（主节点 + 合并开启时的第二节点）
np_node_known() {
    [[ "$1" == "$NP_NODE_ID" ]] && return 0
    if [[ -n "${NP_TEST_DOMAIN:-}" && "$1" == "${NP_TEST_NODE_ID:-}" ]]; then
        return 0
    fi
    return 1
}

# 本机 systemd unit 是否已安装（管理命令用守卫，避免 restart/stop 不存在的单元报错）
np_unit_installed() { systemctl cat "$1" >/dev/null 2>&1; }

# -------------------------------------------------
# Configuration
# -------------------------------------------------
PROXY_SRC="$REPO_ROOT/tools/proxy"

# ── 环境 profile：仅支持 main（computeflux）。原 test 环境（computefluxtest）已下线，──
# test-api.computeflux.ai 并入 main VPS 双域名转发（见下方「双域名合并」默认值）。
NP_ENV="${NP_ENV:-main}"
case "$NP_ENV" in
    main)
        NP_VPS_HOST="${NP_VPS_HOST:-computeflux}"
        NP_PUBLIC_DOMAIN="${NP_PUBLIC_DOMAIN:-api.computeflux.ai}"
        NP_DIR="${NP_DIR:-/etc/nodeproxy-main}"
        NP_BUILD_DIR="${NP_BUILD_DIR:-$REPO_ROOT/hack/build/proxy-main}"
        NP_SERVER_SERVICE="${NP_SERVER_SERVICE:-nodeproxy-server-main.service}"
        NP_AGENT_SERVICE="${NP_AGENT_SERVICE:-nodeproxy-agent-main.service}"
        ;;
    test)
        err "test profile 已移除：computefluxtest 下线，test-api.computeflux.ai 并入 main 双域名转发（历史配置见 git 历史）"
        ;;
    *)
        err "unknown NP_ENV: $NP_ENV (only main supported)"
        ;;
esac

# agent 部署在本机（运行 tee-node 的机器），不走 SSH
# NP_SERVER_URL: agent 连接 VPS 的地址（须是 VPS 真实 IP 或可解析域名，不能用 SSH 别名）
NP_SERVER_URL="${NP_SERVER_URL:-}"
NP_NODE_ID="${NP_NODE_ID:-node-01}"
NP_BUSINESS_PORT="${NP_BUSINESS_PORT:-8443}"
NP_TUNNEL_PORT="${NP_TUNNEL_PORT:-7000}"
NP_LOCAL_TARGET="${NP_LOCAL_TARGET:-127.0.0.1:30152}"
# 隧道信道：server 侧 UDP(QUIC) 监听开关（默认开，与 TCP 同端口号）；
# agent 侧信道偏好（组装 agent.env 的 NP_SERVER_URLS 偏好顺序列表，校验在
# NP_SERVER_URL 解析后进行）：quic（默认）= UDP 为主 TCP 兜底；tcp = 纯 TCP+yamux
# （旧行为）；quic-only = 仅 QUIC 无兜底（A/B 实验用）。
NP_TUNNEL_UDP="${NP_TUNNEL_UDP:-1}"
NP_TUNNEL_TRANSPORT="${NP_TUNNEL_TRANSPORT:-quic}"
case "$NP_TUNNEL_TRANSPORT" in
    tcp|quic|quic-only) ;;
    *) err "NP_TUNNEL_TRANSPORT 必须是 tcp|quic|quic-only（当前: $NP_TUNNEL_TRANSPORT）" ;;
esac
# 旧环境变量名迁移检查（2026-12-31 第二 agent 命名 extra→test）：NP_EXTRA_* / NP_PUBLIC_TLS_EXTRA_* 已停用，
# 静默忽略会导致配置不生效（如 NP_EXTRA_DOMAIN="" 以为关了双域名实际没有），故直接报错提示新名。
for _legacy_env in NP_EXTRA_DOMAIN NP_EXTRA_NODE_ID NP_EXTRA_AGENT_SERVICE NP_EXTRA_AGENT_DIR \
                   NP_EXTRA_AGENT_BIN_INSTALL NP_EXTRA_LOCAL_TARGET \
                   NP_PUBLIC_TLS_EXTRA_CERT NP_PUBLIC_TLS_EXTRA_KEY; do
    if [[ -n "${!_legacy_env+x}" ]]; then
        err "环境变量 $_legacy_env 已改名：请使用 ${_legacy_env/EXTRA_/TEST_}（旧名不再兼容）"
    fi
done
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
# 第二个域名的业务口证书对（多域名合并到同一台 VPS；成对设置，生成 certs 池）
NP_PUBLIC_TLS_TEST_CERT="${NP_PUBLIC_TLS_TEST_CERT:-}"
NP_PUBLIC_TLS_TEST_KEY="${NP_PUBLIC_TLS_TEST_KEY:-}"
# 额外业务口监听（逗号分隔，如 ":443"）；空 = 仅 listen 单口
NP_LISTEN_EXTRA="${NP_LISTEN_EXTRA:-}"
# 按域名拆分："域名1=node1;域名2=node2"（节点 ID 目前仅支持 NP_NODE_ID）
NP_VHOSTS="${NP_VHOSTS:-}"

# ── 双域名合并转发（main 环境默认开启，零环境变量） ──
# computefluxtest 已下线，第二域名（默认 test-api.computeflux.ai）由 main VPS 继续服务：
#   :8443 → NP_PUBLIC_DOMAIN（api），:443 → NP_TEST_DOMAIN；两个 agent 各自建立
#   独立隧道连接同一台 server（NP_NODE_ID / NP_TEST_NODE_ID，证书同由主 CA 签发，
#   CN 即节点 ID），vhosts 把每个域名路由到各自的专属节点；业务口 certs 池按 SNI
#   自动选证书。第二域名证书取 certbot 产物 hack/ssl/test/<domain>-fullchain.pem /
#   -privkey.pem（gitignored 不入库，新机器需自备）。
# 临时关闭合并回单域名：NP_TEST_DOMAIN=""（显式空值）。
NP_TEST_DOMAIN="${NP_TEST_DOMAIN-test-api.computeflux.ai}"
NP_TEST_NODE_ID="${NP_TEST_NODE_ID:-}"
if [[ -n "$NP_TEST_DOMAIN" ]]; then
    NP_LISTEN_EXTRA="${NP_LISTEN_EXTRA:-:443}"
    NP_TEST_NODE_ID="${NP_TEST_NODE_ID:-test-node-01}"
    NP_VHOSTS="${NP_VHOSTS:-${NP_PUBLIC_DOMAIN}=${NP_NODE_ID};${NP_TEST_DOMAIN}=${NP_TEST_NODE_ID}}"
    NP_PUBLIC_TLS_TEST_CERT="${NP_PUBLIC_TLS_TEST_CERT:-$REPO_ROOT/hack/ssl/test/${NP_TEST_DOMAIN}-fullchain.pem}"
    NP_PUBLIC_TLS_TEST_KEY="${NP_PUBLIC_TLS_TEST_KEY:-$REPO_ROOT/hack/ssl/test/${NP_TEST_DOMAIN}-privkey.pem}"
fi
# 第二个 agent（仅合并开启时有意义）：独立服务/配置目录/二进制/回源，连接同一台 server
NP_TEST_AGENT_SERVICE="${NP_TEST_AGENT_SERVICE:-nodeproxy-agent-test.service}"
NP_TEST_AGENT_DIR="${NP_TEST_AGENT_DIR:-/etc/nodeproxy-test}"
NP_TEST_AGENT_BIN_INSTALL="${NP_TEST_AGENT_BIN_INSTALL:-/usr/local/bin/proxy-agent-test}"
NP_TEST_LOCAL_TARGET="${NP_TEST_LOCAL_TARGET:-$NP_LOCAL_TARGET}"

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

# 本地暂存：证书母本 + 三个组件目录（详见头部注释「本地暂存布局」）
# 写入 agent.env 的隧道 URL：按 NP_TUNNEL_TRANSPORT 组装偏好顺序列表
# （排前面的优先建会话、失败自动落下一个；裸 host:port = TCP，quic:// = QUIC over UDP）
case "$NP_TUNNEL_TRANSPORT" in
    tcp)       NP_AGENT_SERVER_URLS="$NP_SERVER_URL" ;;
    quic)      NP_AGENT_SERVER_URLS="quic://$NP_SERVER_URL,$NP_SERVER_URL" ;;
    quic-only) NP_AGENT_SERVER_URLS="quic://$NP_SERVER_URL" ;;
    *)         err "NP_TUNNEL_TRANSPORT 必须是 tcp|quic|quic-only（当前: $NP_TUNNEL_TRANSPORT）" ;;
esac

NP_CERT_DIR_LOCAL="$NP_BUILD_DIR/certs"               # 证书母本（ca.key 只在这里，不外发）
NP_SERVER_BUILD_DIR="$NP_BUILD_DIR/server"            # ① proxy-server 部署包 → VPS
NP_AGENT_BUILD_DIR="$NP_BUILD_DIR/agent-main"         # ② 主 agent 部署包 → 本机（node-01 / api 域名）
NP_TEST_AGENT_BUILD_DIR="$NP_BUILD_DIR/agent-test"   # ③ 第二 agent 部署包 → 本机（test-node-01 / test-api 域名）
NP_SERVER_BIN="$NP_SERVER_BUILD_DIR/proxy-server"
NP_AGENT_BIN="$NP_AGENT_BUILD_DIR/proxy-agent"

remote_exec() {
    local host="$1"; shift
    ssh "$host" "$@"
}

# -------------------------------------------------
# Build
# -------------------------------------------------
cmd_build() {
    log "Building proxy binaries..."
    mkdir -p "$NP_SERVER_BUILD_DIR" "$NP_AGENT_BUILD_DIR" "$NP_TEST_AGENT_BUILD_DIR"
    (
        cd "$PROXY_SRC"
        go build -o "$NP_SERVER_BIN" ./cmd/proxy-server
        go build -o "$NP_AGENT_BIN"  ./cmd/proxy-agent
    )
    # 第二 agent 用同一份源码二进制，复制到自己的组件目录（三个部署包互不触碰）
    cp -f "$NP_AGENT_BIN" "$NP_TEST_AGENT_BUILD_DIR/proxy-agent"
    log "Built: $NP_SERVER_BIN, $NP_AGENT_BIN (+ copy → $NP_TEST_AGENT_BUILD_DIR/proxy-agent)"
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
    fi

    # agent 实际拨号的地址（NP_SERVER_URL 的 host，通常是 VPS 公网 IP）也必须在 SAN 里：
    # agent 用该 host 做 TLS ServerName，缺失会导致 x509: certificate is valid for ..., not <host>
    local server_host="${NP_SERVER_URL%%:*}"
    if [[ -n "$server_host" ]]; then
        local entry
        if [[ "$server_host" =~ ^[0-9]+(\.[0-9]+){3}$ ]]; then
            entry="IP:$server_host"
        else
            entry="DNS:$server_host"
        fi
        # 按逗号分隔整项去重（避免 IP 子串误判已存在）
        if [[ ",$san," != *"$entry,"* ]]; then
            san="$san,$entry"
        fi
    fi
    log "  Server SAN: $san"

    bash "$PROXY_SRC/deploy/ca-init.sh" \
        --dir "$NP_CERT_DIR_LOCAL" \
        --server-san "$san" \
        --node-ids "$NP_NODE_ID${NP_TEST_NODE_ID:+,$NP_TEST_NODE_ID}"

    np_sync_certs
    log "mTLS certificates ready（母本 → $NP_CERT_DIR_LOCAL；已拆分到 server/ agent-main/ agent-test/ 部署包）."
}

# 把证书母本（certs/）拆分到三个组件部署包：cp -f 覆盖同步，组件目录永远与母本一致。
# ca.key 不复制不分发——每个组件目录只有 ca.pem + 该组件自己的证书对。
np_sync_certs() {
    [[ -f "$NP_CERT_DIR_LOCAL/ca.pem" ]] || err "证书母本缺失：$NP_CERT_DIR_LOCAL（先执行 ca 命令）"
    mkdir -p "$NP_SERVER_BUILD_DIR/certs" "$NP_AGENT_BUILD_DIR/certs"
    cp -f "$NP_CERT_DIR_LOCAL/ca.pem" "$NP_SERVER_BUILD_DIR/certs/"
    cp -f "$NP_CERT_DIR_LOCAL/ca.pem" "$NP_AGENT_BUILD_DIR/certs/"
    if [[ -f "$NP_CERT_DIR_LOCAL/server.pem" && -f "$NP_CERT_DIR_LOCAL/server.key" ]]; then
        cp -f "$NP_CERT_DIR_LOCAL/server.pem" "$NP_CERT_DIR_LOCAL/server.key" "$NP_SERVER_BUILD_DIR/certs/"
    fi
    if [[ -f "$NP_CERT_DIR_LOCAL/agent-$NP_NODE_ID.pem" ]]; then
        cp -f "$NP_CERT_DIR_LOCAL/agent-$NP_NODE_ID.pem" "$NP_CERT_DIR_LOCAL/agent-$NP_NODE_ID.key" \
            "$NP_AGENT_BUILD_DIR/certs/"
    fi
    if [[ -n "$NP_TEST_NODE_ID" && -f "$NP_CERT_DIR_LOCAL/agent-$NP_TEST_NODE_ID.pem" ]]; then
        mkdir -p "$NP_TEST_AGENT_BUILD_DIR/certs"
        cp -f "$NP_CERT_DIR_LOCAL/ca.pem" \
            "$NP_CERT_DIR_LOCAL/agent-$NP_TEST_NODE_ID.pem" "$NP_CERT_DIR_LOCAL/agent-$NP_TEST_NODE_ID.key" \
            "$NP_TEST_AGENT_BUILD_DIR/certs/"
    fi
    cat > "$NP_BUILD_DIR/README" <<'README_EOF'
nodeproxy 本地暂存目录（由 hack/nodeproxy-deploy.sh 自动生成；整树 gitignored，严禁提交）
  certs/       证书母本 — ca-init.sh 幂等生成；ca.key 只在这里，绝不分发外传
  server/      ① proxy-server 部署包 → VPS:/etc/nodeproxy-main（deploy-server 从这里取件安装）
  agent-main/  ② 主 agent（node-01，api.computeflux.ai）部署包 → 本机:/etc/nodeproxy-main（deploy-main-agent 从这里取件安装）
  agent-test/  ③ 第二 agent（test-node-01，test-api.computeflux.ai）部署包 → 本机:/etc/nodeproxy-test（deploy-test-agent 从这里取件安装）
组件目录在每次 build/ca 时自动从 certs/ 母本拆分同步，请勿手改。
README_EOF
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

    # Distribute server-side certs（从 server/ 部署包取件安装）
    np_sync_certs
    distribute_certs "$NP_VPS_HOST" \
        "$NP_SERVER_BUILD_DIR/certs/ca.pem" \
        "$NP_SERVER_BUILD_DIR/certs/server.pem" \
        "$NP_SERVER_BUILD_DIR/certs/server.key"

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
        if [[ -n "$NP_PUBLIC_TLS_TEST_CERT" || -n "$NP_PUBLIC_TLS_TEST_KEY" ]]; then
            # 多域名合并：业务口用 certs 池（一域名一对，按 SNI 自动选择）
            if [[ -z "$NP_PUBLIC_TLS_TEST_CERT" || -z "$NP_PUBLIC_TLS_TEST_KEY" ]]; then
                err "NP_PUBLIC_TLS_TEST_CERT/KEY 必须成对设置"
            fi
            if [[ ! -f "$NP_PUBLIC_TLS_TEST_CERT" || ! -f "$NP_PUBLIC_TLS_TEST_KEY" ]]; then
                err "NP_PUBLIC_TLS_TEST_CERT/KEY 文件不存在"
            fi
            rsync -avz -e ssh "$NP_PUBLIC_TLS_TEST_CERT" "$NP_VPS_HOST:/tmp/nodeproxy-public-test.pem"
            remote_exec "$NP_VPS_HOST" "sudo mv /tmp/nodeproxy-public-test.pem $NP_DIR/public-test.pem && sudo chmod 644 $NP_DIR/public-test.pem"
            rsync -avz -e ssh "$NP_PUBLIC_TLS_TEST_KEY" "$NP_VPS_HOST:/tmp/nodeproxy-public-test.key"
            remote_exec "$NP_VPS_HOST" "sudo mv /tmp/nodeproxy-public-test.key $NP_DIR/public-test.key && sudo chmod 600 $NP_DIR/public-test.key"
            business_tls_block="
# 业务口 TLS 终结 —— 多证书池（一域名一对；proxy-server 按 SNI 自动选择，未命中用第一对）
business_tls:
  certs:
    - { cert: $biz_cert, key: $biz_key }
    - { cert: $NP_DIR/public-test.pem, key: $NP_DIR/public-test.key }"
        else
            business_tls_block="
# 业务口 TLS 终结（客户端→VPS 段加密；TLS 握手只在客户端↔VPS 完成）
business_tls:
  cert: $biz_cert
  key:  $biz_key"
        fi
    fi

    # 可选配置块：listen_extra（额外业务口）/ vhosts（按域名拆分节点池）
    local listen_extra_block=""
    if [[ -n "$NP_LISTEN_EXTRA" ]]; then
        listen_extra_block="listen_extra:"
        local _extras=() _e
        IFS=',' read -ra _extras <<< "$NP_LISTEN_EXTRA"
        for _e in "${_extras[@]}"; do
            _e="${_e#"${_e%%[![:space:]]*}"}"
            _e="${_e%"${_e##*[![:space:]]}"}"
            if [[ -n "$_e" ]]; then
                listen_extra_block="$listen_extra_block
  - \"$_e\""
            fi
        done
    fi

    local vhosts_block=""
    if [[ -n "$NP_VHOSTS" ]]; then
        local _entries=() _entry _dom _nodes_part _nodelist=() _n _has_nodes _joined
        IFS=';' read -ra _entries <<< "$NP_VHOSTS"
        for _entry in "${_entries[@]}"; do
            _entry="${_entry//[[:space:]]/}"
            if [[ -z "$_entry" ]]; then
                continue
            fi
            _dom="${_entry%%=*}"
            _nodes_part="${_entry#*=}"
            if [[ -z "$_dom" || "$_dom" == "$_entry" ]]; then
                err "NP_VHOSTS 格式错误（应为 域名=node1[,node2];...）: $_entry"
            fi
            IFS=',' read -ra _nodelist <<< "$_nodes_part"
            _has_nodes=0
            _joined=""
            for _n in "${_nodelist[@]}"; do
                _n="${_n//[[:space:]]/}"
                if [[ -z "$_n" ]]; then
                    continue
                fi
                if ! np_node_known "$_n"; then
                    err "NP_VHOSTS 域名 $_dom 引用了未知节点 $_n（可用：$NP_NODE_ID${NP_TEST_NODE_ID:+, $NP_TEST_NODE_ID}）"
                fi
                if [[ -n "$_joined" ]]; then
                    _joined="$_joined, "
                fi
                _joined="$_joined$_n"
                _has_nodes=1
            done
            if [[ "$_has_nodes" -ne 1 ]]; then
                err "NP_VHOSTS 域名 $_dom 未指定任何节点"
            fi
            vhosts_block="$vhosts_block
  - domain: $_dom
    nodes: [$_joined]"
        done
        # 非空时加顶级键头（vhost 条目必须挂在独立的 vhosts: 下，不能混进 nodes 列表）
        if [[ -n "$vhosts_block" ]]; then
            vhosts_block="vhosts:$vhosts_block"
        fi
    fi

    # QUIC(UDP) 隧道口（默认开；与 TCP tunnel_listen 同端口号，TCP/UDP 是独立 socket）
    local tunnel_udp_line=""
    if [[ "$NP_TUNNEL_UDP" != "0" ]]; then
        tunnel_udp_line="tunnel_udp_listen: \":$NP_TUNNEL_PORT\""
    fi

    # nodes 块：合并开启时追加第二节点条目（第二个 agent 以该 ID 注册）
    local nodes_block="nodes:
  - { id: $NP_NODE_ID, region: cn }"
    if [[ -n "$NP_TEST_NODE_ID" ]]; then
        nodes_block="$nodes_block
  - { id: $NP_TEST_NODE_ID, region: cn }"
    fi

    # 本地渲染 + YAML 语法自检（防坏配置上生产），再写入 VPS
    mkdir -p "$NP_SERVER_BUILD_DIR"
    local rendered="$NP_SERVER_BUILD_DIR/server.yaml.rendered"
    cat > "$rendered" <<YAML_EOF
# nodeproxy server config — generated by nodeproxy-deploy.sh (env=$NP_ENV)
listen: ":$NP_BUSINESS_PORT"
$listen_extra_block
tunnel_listen: ":$NP_TUNNEL_PORT"
$tunnel_udp_line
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

$nodes_block

$vhosts_block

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
    if command -v python3 >/dev/null 2>&1 && python3 -c "import yaml" 2>/dev/null; then
        if ! python3 -c "import sys, yaml; yaml.safe_load(open(sys.argv[1]))" "$rendered"; then
            err "渲染出的 server.yaml 未通过 YAML 语法检查：$rendered"
        fi
    else
        log "WARN: 本机无 python3+PyYAML，跳过 server.yaml 本地语法检查"
    fi
    remote_exec "$NP_VPS_HOST" "sudo mkdir -p $NP_DIR && sudo tee $NP_DIR/server.yaml > /dev/null" < "$rendered"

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
    # 清理旧名遗留（2026-12-31 extra→test 改名）：旧 server.yaml 曾引用 public-extra.{pem,key}，
    # 现渲染已改用 public-test.*；服务已按新配置运行，删除遗留文件不影响运行中进程。
    remote_exec "$NP_VPS_HOST" "sudo rm -f $NP_DIR/public-extra.pem $NP_DIR/public-extra.key" || true
    log ""
    if [[ "$NP_TUNNEL_UDP" != "0" ]]; then
        log "  隧道信道: TCP :$NP_TUNNEL_PORT (yamux) + UDP :$NP_TUNNEL_PORT (QUIC) 双监听；"
        log "  ⚠️ VPS 安全组需放行 UDP $NP_TUNNEL_PORT（QUIC agent 才能接入；TCP agent 不受影响）"
    fi
    log "  Public entry: $scheme://$NP_PUBLIC_ADDR/v1"
    if [[ -n "$NP_TEST_DOMAIN" ]]; then
        log "  双域名: $NP_PUBLIC_DOMAIN → node $NP_NODE_ID; $NP_TEST_DOMAIN ($NP_LISTEN_EXTRA) → node $NP_TEST_NODE_ID"
    fi
    log "  Port forwards: VPS:$NP_LOCAL_TUNNEL_PORT/tcp → agent → $NP_LOCAL_TUNNEL_TARGET (local_tunnel);"
    log "                 VPS:$NP_STUN_PORT/udp STUN-lite（P2P 打洞地址反射；节点设 LOCAL_TUNNEL_P2P_STUN=<VPS公网IP>:$NP_STUN_PORT 启用直连）"
    if [[ "$NP_PUBLIC_TLS_DISABLED" != "1" && -z "$NP_PUBLIC_TLS_CERT" ]]; then
        log "  业务口证书 = 内部 CA 的 server.pem（SAN: $NP_PUBLIC_DOMAIN）；"
        log "  客户端需信任该 CA，否则设 NP_PUBLIC_TLS_DISABLED=1 用 http:// 或提供公网证书。"
    fi
    log ""
    log "  agent 不由本命令部署，需要时单独执行："
    log "    deploy-main-agent     (node $NP_NODE_ID → $NP_LOCAL_TARGET)"
    if [[ -n "$NP_TEST_NODE_ID" ]]; then
        log "    deploy-test-agent     (node $NP_TEST_NODE_ID → $NP_TEST_LOCAL_TARGET, serves $NP_TEST_DOMAIN)"
    fi
}

# -------------------------------------------------
# Deploy proxy-agent to LOCAL machine (where tee-node runs)
# -------------------------------------------------
cmd_deploy_main_agent() {
    cmd_build
    # Ensure certs exist locally (generated by cmd_ca in deploy-server, or standalone)，
    # 再拆分同步到 agent-main/ 部署包（安装只从组件目录取件）
    [[ -f "$NP_CERT_DIR_LOCAL/agent-$NP_NODE_ID.pem" ]] || cmd_ca
    np_sync_certs

    log "Deploying proxy-agent locally (→ $NP_LOCAL_TARGET via VPS $NP_SERVER_URL) ..."

    # Install binary locally: 旧进程可能还在运行，直接 cp 会报
    # ETXTBSY (Text file busy)；先写临时文件再 mv（原子替换目录项，
    # 运行中的旧进程不受影响，restart 后新进程用新二进制）
    sudo mkdir -p "$NP_DIR"
    sudo cp "$NP_AGENT_BIN" /usr/local/bin/proxy-agent.new
    sudo chmod 755 /usr/local/bin/proxy-agent.new
    sudo mv -f /usr/local/bin/proxy-agent.new /usr/local/bin/proxy-agent

    # Install certs locally（从 agent-main/ 部署包取件）
    sudo cp "$NP_AGENT_BUILD_DIR/certs/ca.pem" "$NP_DIR/ca.pem"
    sudo cp "$NP_AGENT_BUILD_DIR/certs/agent-$NP_NODE_ID.pem" "$NP_DIR/agent-$NP_NODE_ID.pem"
    sudo cp "$NP_AGENT_BUILD_DIR/certs/agent-$NP_NODE_ID.key" "$NP_DIR/agent-$NP_NODE_ID.key"
    sudo chmod 644 "$NP_DIR/ca.pem" "$NP_DIR/agent-$NP_NODE_ID.pem"
    sudo chmod 600 "$NP_DIR/agent-$NP_NODE_ID.key"
    sudo chown root:root "$NP_DIR/ca.pem" "$NP_DIR/agent-$NP_NODE_ID.pem" "$NP_DIR/agent-$NP_NODE_ID.key"

    # Generate agent.env locally
    # NP_FORWARD_TARGETS 默认与 local_tunnel 目标一致（默认 127.0.0.1:19000）；
    # 用于非回环目标（如容器 IP）的显式白名单。
    local forward_targets="${NP_FORWARD_TARGETS:-$NP_LOCAL_TUNNEL_TARGET}"
    sudo tee "$NP_DIR/agent.env" > /dev/null <<ENV_EOF
# nodeproxy agent config — generated by nodeproxy-deploy.sh (env=$NP_ENV, transport=$NP_TUNNEL_TRANSPORT)
NP_SERVER_URLS=$NP_AGENT_SERVER_URLS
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
    log "proxy-agent deployed locally (→ $NP_LOCAL_TARGET, server: $NP_AGENT_SERVER_URLS [transport=$NP_TUNNEL_TRANSPORT])"
}

# 第二个 agent（双域名合并）：本机独立安装，与主 agent 各自建立一条隧道连接同一台
# proxy-server；服务 NP_TEST_DOMAIN（vhosts 把该域名流量路由到 NP_TEST_NODE_ID）。
# 与主 agent 完全独立：独立服务/配置目录（$NP_TEST_AGENT_DIR）/二进制
# （$NP_TEST_AGENT_BIN_INSTALL，部署/重部署互不影响）；证书由同一主 CA 签发
# （CN=NP_TEST_NODE_ID），server 无需信任第二个 CA；回源默认与主 agent 相同，
# 可用 NP_TEST_LOCAL_TARGET 指向不同 tee-node。旧 test profile 的
# agent（test CA、指向已下线的 computefluxtest）不在本命令范围内，DNS 切换后自行退役。
cmd_deploy_test_agent() {
    if [[ -z "$NP_TEST_NODE_ID" ]]; then
        err "deploy-test-agent 需要双域名合并开启（NP_TEST_DOMAIN 非空且解析出 NP_TEST_NODE_ID）"
    fi
    cmd_build
    [[ -f "$NP_CERT_DIR_LOCAL/agent-$NP_TEST_NODE_ID.pem" ]] || cmd_ca
    np_sync_certs

    # 迁移清理旧安装（2026-12-31 extra→test 改名）：停止并移除旧服务/配置目录/二进制，
    # 避免新旧两个 agent 以同一节点 ID（$NP_TEST_NODE_ID）重复注册。仅当旧名 ≠ 当前
    # 配置名时清理（有人故意用 NP_TEST_AGENT_* 覆盖回旧名时不误删）。
    local legacy_service="nodeproxy-agent-extra.service"
    local legacy_dir="/etc/nodeproxy-extra"
    local legacy_bin="/usr/local/bin/proxy-agent-extra"
    if [[ "$legacy_service" != "$NP_TEST_AGENT_SERVICE" && -e "/etc/systemd/system/$legacy_service" ]]; then
        log "Migrating legacy agent install: stop & remove $legacy_service → $NP_TEST_AGENT_SERVICE"
        sudo systemctl stop "$legacy_service" 2>/dev/null || true
        sudo systemctl disable "$legacy_service" 2>/dev/null || true
        sudo rm -f "/etc/systemd/system/$legacy_service"
        sudo systemctl daemon-reload
    fi
    if [[ "$legacy_dir" != "$NP_TEST_AGENT_DIR" && -d "$legacy_dir" ]]; then
        log "Removing legacy config dir $legacy_dir"
        sudo rm -rf "$legacy_dir"
    fi
    if [[ "$legacy_bin" != "$NP_TEST_AGENT_BIN_INSTALL" && -e "$legacy_bin" ]]; then
        log "Removing legacy binary $legacy_bin"
        sudo rm -f "$legacy_bin"
    fi

    log "Deploying second proxy-agent locally (node=$NP_TEST_NODE_ID → $NP_TEST_LOCAL_TARGET via VPS $NP_SERVER_URL, serves $NP_TEST_DOMAIN) ..."

    # 独立二进制路径（默认 /usr/local/bin/proxy-agent-test）：部署/重部署本 agent 不触碰
    # 主 agent 的可执行文件；原子替换防 ETXTBSY（运行中旧进程不受影响，restart 后用新二进制）
    sudo mkdir -p "$NP_TEST_AGENT_DIR"
    sudo cp "$NP_TEST_AGENT_BUILD_DIR/proxy-agent" "$NP_TEST_AGENT_BIN_INSTALL.new"
    sudo chmod 755 "$NP_TEST_AGENT_BIN_INSTALL.new"
    sudo mv -f "$NP_TEST_AGENT_BIN_INSTALL.new" "$NP_TEST_AGENT_BIN_INSTALL"

    # 安装证书（主 CA + 第二节点客户端证书，从 agent-test/ 部署包取件）
    sudo cp "$NP_TEST_AGENT_BUILD_DIR/certs/ca.pem" "$NP_TEST_AGENT_DIR/ca.pem"
    sudo cp "$NP_TEST_AGENT_BUILD_DIR/certs/agent-$NP_TEST_NODE_ID.pem" "$NP_TEST_AGENT_DIR/agent-$NP_TEST_NODE_ID.pem"
    sudo cp "$NP_TEST_AGENT_BUILD_DIR/certs/agent-$NP_TEST_NODE_ID.key" "$NP_TEST_AGENT_DIR/agent-$NP_TEST_NODE_ID.key"
    sudo chmod 644 "$NP_TEST_AGENT_DIR/ca.pem" "$NP_TEST_AGENT_DIR/agent-$NP_TEST_NODE_ID.pem"
    sudo chmod 600 "$NP_TEST_AGENT_DIR/agent-$NP_TEST_NODE_ID.key"
    sudo chown root:root "$NP_TEST_AGENT_DIR/ca.pem" "$NP_TEST_AGENT_DIR/agent-$NP_TEST_NODE_ID.pem" "$NP_TEST_AGENT_DIR/agent-$NP_TEST_NODE_ID.key"

    local forward_targets="${NP_FORWARD_TARGETS:-$NP_LOCAL_TUNNEL_TARGET}"
    sudo tee "$NP_TEST_AGENT_DIR/agent.env" > /dev/null <<ENV_EOF
# nodeproxy second agent config — generated by nodeproxy-deploy.sh (serves $NP_TEST_DOMAIN, transport=$NP_TUNNEL_TRANSPORT)
NP_SERVER_URLS=$NP_AGENT_SERVER_URLS
NP_NODE_ID=$NP_TEST_NODE_ID
NP_LOCAL_TARGET=$NP_TEST_LOCAL_TARGET
NP_FORWARD_TARGETS=$forward_targets
NP_CERT=$NP_TEST_AGENT_DIR/agent-$NP_TEST_NODE_ID.pem
NP_KEY=$NP_TEST_AGENT_DIR/agent-$NP_TEST_NODE_ID.key
NP_CA=$NP_TEST_AGENT_DIR/ca.pem
NP_HEARTBEAT=15s
NP_IDLE_TIMEOUT=10m
NP_LOG_LEVEL=info
ENV_EOF
    sudo chmod 600 "$NP_TEST_AGENT_DIR/agent.env"

    sudo tee /etc/systemd/system/$NP_TEST_AGENT_SERVICE > /dev/null <<SERVICE_EOF
[Unit]
Description=nodeproxy agent test [$NP_ENV] (serves $NP_TEST_DOMAIN → $NP_TEST_LOCAL_TARGET)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
EnvironmentFile=$NP_TEST_AGENT_DIR/agent.env
ExecStart=$NP_TEST_AGENT_BIN_INSTALL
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
    sudo systemctl enable $NP_TEST_AGENT_SERVICE
    sudo systemctl restart $NP_TEST_AGENT_SERVICE
    log "second proxy-agent deployed locally (node=$NP_TEST_NODE_ID → $NP_TEST_LOCAL_TARGET, server: $NP_AGENT_SERVER_URLS [transport=$NP_TUNNEL_TRANSPORT])"
}

# -------------------------------------------------
# Management（覆盖所有已安装组件：VPS server + 本机主/第二 agent）
# -------------------------------------------------
cmd_status() {
    echo "=== VPS ($NP_VPS_HOST) — $NP_SERVER_SERVICE ==="
    remote_exec "$NP_VPS_HOST" "sudo systemctl status $NP_SERVER_SERVICE --no-pager" 2>/dev/null || echo "(unreachable or not installed)"
    echo ""
    echo "=== Agent (local) — $NP_AGENT_SERVICE ==="
    sudo systemctl status "$NP_AGENT_SERVICE" --no-pager 2>/dev/null || echo "(not installed)"
    if np_unit_installed "$NP_TEST_AGENT_SERVICE"; then
        echo ""
        echo "=== Agent test (local) — $NP_TEST_AGENT_SERVICE (node ${NP_TEST_NODE_ID:-?} → $NP_TEST_LOCAL_TARGET) ==="
        sudo systemctl status "$NP_TEST_AGENT_SERVICE" --no-pager 2>/dev/null || echo "(not running)"
    fi
}

cmd_logs() {
    local pids=()
    echo "=== VPS logs ($NP_SERVER_SERVICE) ==="
    remote_exec "$NP_VPS_HOST" "sudo journalctl -u $NP_SERVER_SERVICE -f -o cat --no-hostname --since '2 minutes ago'" &
    pids+=($!)
    if np_unit_installed "$NP_TEST_AGENT_SERVICE"; then
        echo "=== Agent test logs (local, $NP_TEST_AGENT_SERVICE) ==="
        sudo journalctl -u "$NP_TEST_AGENT_SERVICE" -f -o cat --no-hostname --since '2 minutes ago' &
        pids+=($!)
    fi
    echo "=== Agent logs (local, $NP_AGENT_SERVICE) ==="
    sudo journalctl -u "$NP_AGENT_SERVICE" -f -o cat --no-hostname --since '2 minutes ago'
    kill "${pids[@]}" 2>/dev/null || true
}

cmd_restart() {
    log "Restarting server on $NP_VPS_HOST ..."
    remote_exec "$NP_VPS_HOST" "sudo systemctl restart $NP_SERVER_SERVICE"
    log "Restarting agent (local, $NP_AGENT_SERVICE) ..."
    sudo systemctl restart "$NP_AGENT_SERVICE"
    if np_unit_installed "$NP_TEST_AGENT_SERVICE"; then
        log "Restarting agent test (local, $NP_TEST_AGENT_SERVICE) ..."
        sudo systemctl restart "$NP_TEST_AGENT_SERVICE"
    fi
    log "Done."
}

cmd_stop() {
    log "Stopping server on $NP_VPS_HOST ..."
    remote_exec "$NP_VPS_HOST" "sudo systemctl stop $NP_SERVER_SERVICE"
    log "Stopping agent (local, $NP_AGENT_SERVICE) ..."
    sudo systemctl stop "$NP_AGENT_SERVICE"
    if np_unit_installed "$NP_TEST_AGENT_SERVICE"; then
        log "Stopping agent test (local, $NP_TEST_AGENT_SERVICE) ..."
        sudo systemctl stop "$NP_TEST_AGENT_SERVICE"
    fi
    log "Done."
}

# -------------------------------------------------
# Usage
# -------------------------------------------------
show_usage() {
    cat <<EOF
Usage: $0 <command>

Commands（每个组件独立部署；deploy-server 不会安装任何 agent）:
  build               Build proxy-server / proxy-agent binaries
  ca                  Generate mTLS certificates (internal CA + server + both agent certs)
  deploy-server       Deploy proxy-server to VPS only (certs + server.yaml + service)
  deploy-main-agent   Deploy the primary agent locally only: node $NP_NODE_ID → $NP_LOCAL_TARGET
                      (config $NP_DIR, binary /usr/local/bin/proxy-agent, service $NP_AGENT_SERVICE)
  deploy-test-agent   Deploy the second agent locally only: node $NP_TEST_NODE_ID → $NP_TEST_LOCAL_TARGET,
                      serves $NP_TEST_DOMAIN (config $NP_TEST_AGENT_DIR,
                      binary $NP_TEST_AGENT_BIN_INSTALL, service $NP_TEST_AGENT_SERVICE)
  status              Check service status (VPS server + local agents)
  logs                Tail logs (VPS server + local agents)
  restart             Restart all installed services
  stop                Stop all installed services

Note:
  This script handles mTLS certs for the internal server↔agent tunnel.
  Business port (8443) is L7: TLS terminated at the VPS (default: internal
  CA server cert, SAN covers NP_PUBLIC_DOMAIN); origin (30152) is plain HTTP.

Environment overrides:
  NP_ENV=$NP_ENV (仅 main；computefluxtest 已下线，双域名合并转发默认开启)
  NP_TEST_DOMAIN=$NP_TEST_DOMAIN (合并进转发的第二域名；空 = 仅单域名)
  NP_TEST_NODE_ID=$NP_TEST_NODE_ID (第二个 agent 节点 ID/证书 CN/nodes[].id；deploy-test-agent 安装)
  NP_VPS_HOST=$NP_VPS_HOST
  NP_SERVER_URL=$NP_SERVER_URL (auto-detected from VPS IP if unset)
  NP_NODE_ID=$NP_NODE_ID
  NP_BUSINESS_PORT=$NP_BUSINESS_PORT
  NP_TUNNEL_PORT=$NP_TUNNEL_PORT
  NP_TUNNEL_UDP=$NP_TUNNEL_UDP (1 = server 同时监听 UDP QUIC 隧道信道 tunnel_udp_listen；0 = 仅 TCP)
  NP_TUNNEL_TRANSPORT=$NP_TUNNEL_TRANSPORT (agent 隧道偏好: quic（默认，UDP 为主 TCP 兜底）/ tcp=纯 yamux / quic-only=仅 QUIC)
  NP_LISTEN_EXTRA=$NP_LISTEN_EXTRA (额外业务口监听，逗号分隔，如 ":443")
  NP_VHOSTS=$NP_VHOSTS (按域名拆分：域名1=node1;域名2=node2)
  NP_TEST_AGENT_SERVICE=$NP_TEST_AGENT_SERVICE (第二 agent 服务名)
  NP_TEST_AGENT_DIR=$NP_TEST_AGENT_DIR (第二 agent 配置目录)
  NP_TEST_AGENT_BIN_INSTALL=$NP_TEST_AGENT_BIN_INSTALL (第二 agent 二进制安装路径，独立于主 agent)
  NP_TEST_LOCAL_TARGET=$NP_TEST_LOCAL_TARGET (第二 agent 回源目标)
  NP_PUBLIC_TLS_TEST_CERT/KEY=第二域名证书对（生成 business_tls.certs 池）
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
    build)              cmd_build ;;
    ca)                 cmd_ca ;;
    deploy-server)      cmd_deploy_server ;;
    deploy-main-agent)  cmd_deploy_main_agent ;;
    deploy-test-agent)  cmd_deploy_test_agent ;;
    status)             cmd_status ;;
    logs)               cmd_logs ;;
    restart)            cmd_restart ;;
    stop)               cmd_stop ;;
    help|--help|-h)     show_usage ;;
    deploy)             err "链式 'deploy' 命令已移除：请独立部署各组件（deploy-server / deploy-main-agent / deploy-test-agent）" ;;
    deploy-agent)       err "'deploy-agent' 已改名：主 agent 用 deploy-main-agent，第二 agent 用 deploy-test-agent" ;;
    deploy-agent-extra) err "'deploy-agent-extra' 已改名：请使用 deploy-test-agent" ;;
    *)                  show_usage; exit 1 ;;
esac