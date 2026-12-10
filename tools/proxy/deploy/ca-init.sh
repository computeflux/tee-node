#!/usr/bin/env bash
# 生成 nodeproxy mTLS 材料：内部 CA + proxy-server 证书 + 每节点 agent 客户端证书。
#
# 用法:
#   ./ca-init.sh --server-san "DNS:api.example.com,IP:203.0.113.10" \
#                --node-ids "node-cn-01,node-us-01" [--dir /etc/nodeproxy] [--days 730]
#
# 产物（写入 --dir，默认 /etc/nodeproxy）:
#   ca.pem / ca.key                    内部 CA（ca.key 仅 CA 签发机保留）
#   server.pem / server.key            proxy-server 证书（SAN 必须覆盖客户端访问的域名/IP）
#   agent-<id>.pem / agent-<id>.key    每节点客户端证书（CN=<id>，必须与 server.yaml nodes[].id 一致）
#
# 分发:
#   公网 VPS:  server.pem server.key ca.pem (+ GeoLite2 mmdb)
#   节点机:    agent-<id>.pem agent-<id>.key ca.pem（私钥 0600）
set -euo pipefail

DIR=/etc/nodeproxy
SERVER_SAN=""
NODE_IDS=""
DAYS_CA=3650
DAYS_LEAF=730

usage() {
  sed -n '2,14p' "$0" | sed 's/^# \{0,1\}//'
  exit 1
}

trim() {
  local s="$1"
  s="${s#"${s%%[![:space:]]*}"}"
  s="${s%"${s##*[![:space:]]}"}"
  printf '%s' "$s"
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --dir) DIR="$2"; shift 2 ;;
    --server-san) SERVER_SAN="$2"; shift 2 ;;
    --node-ids) NODE_IDS="$2"; shift 2 ;;
    --days) DAYS_LEAF="$2"; shift 2 ;;
    -h|--help) usage ;;
    *) echo "unknown arg: $1" >&2; usage ;;
  esac
done

command -v openssl >/dev/null 2>&1 || { echo "need openssl" >&2; exit 1; }
[[ -n "$SERVER_SAN" ]] || { echo "--server-san required (e.g. DNS:api.example.com,IP:1.2.3.4)" >&2; exit 1; }
[[ -n "$NODE_IDS" ]] || { echo "--node-ids required (comma separated)" >&2; exit 1; }

mkdir -p "$DIR"
cd "$DIR"

# ── 1. 内部 CA（幂等：已存在则复用）──
if [[ ! -f ca.key || ! -f ca.pem ]]; then
  openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out ca.key
  chmod 600 ca.key
  openssl req -x509 -new -key ca.key -sha256 -days "$DAYS_CA" \
    -subj "/CN=nodeproxy-ca" -out ca.pem
  chmod 644 ca.pem
  echo "generated: ca.pem / ca.key"
else
  echo "reuse existing: ca.pem / ca.key"
fi

# ── 2. proxy-server 证书（SAN 覆盖公开域名/IP；已存在则跳过，避免静默轮转）──
SAN_CFG="$(mktemp)"
AGENT_CFG="$(mktemp)"
trap 'rm -f "$SAN_CFG" "$AGENT_CFG"' EXIT

cat > "$SAN_CFG" <<EOF
basicConstraints = CA:FALSE
keyUsage = digitalSignature
extendedKeyUsage = serverAuth
subjectAltName = $SERVER_SAN
EOF

if [[ -f server.key && -f server.pem ]]; then
  echo "reuse existing: server.pem / server.key（如需重签请先删除，注意 SAN: $SERVER_SAN）"
else
  openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out server.key
  chmod 600 server.key
  openssl req -new -key server.key -subj "/CN=proxy-server" -out server.csr
  openssl x509 -req -in server.csr -CA ca.pem -CAkey ca.key -CAcreateserial \
    -days "$DAYS_LEAF" -sha256 -extfile "$SAN_CFG" -out server.pem
  rm -f server.csr
  chmod 644 server.pem
  echo "generated: server.pem / server.key (SAN: $SERVER_SAN)"
fi

# ── 3. 每节点 agent 客户端证书（CN = nodeID）──
cat > "$AGENT_CFG" <<EOF
basicConstraints = CA:FALSE
keyUsage = digitalSignature
extendedKeyUsage = clientAuth
EOF

IFS=',' read -ra IDS <<< "$NODE_IDS"
for raw in "${IDS[@]}"; do
  id="$(trim "$raw")"
  [[ -n "$id" ]] || continue
  if [[ -f "agent-$id.key" && -f "agent-$id.pem" ]]; then
    echo "reuse existing: agent-$id.pem / agent-$id.key (CN=$id)"
    continue
  fi
  openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "agent-$id.key"
  chmod 600 "agent-$id.key"
  openssl req -new -key "agent-$id.key" -subj "/CN=$id" -out "agent-$id.csr"
  openssl x509 -req -in "agent-$id.csr" -CA ca.pem -CAkey ca.key -CAcreateserial \
    -days "$DAYS_LEAF" -sha256 -extfile "$AGENT_CFG" -out "agent-$id.pem"
  rm -f "agent-$id.csr"
  chmod 644 "agent-$id.pem"
  echo "generated: agent-$id.pem / agent-$id.key (CN=$id)"
done

echo
echo "done → $DIR"
echo "提醒: 节点机上的 agent-*.key / ca.key 权限保持 0600；ca.key 只留在 CA 签发机。"