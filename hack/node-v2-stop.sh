#!/usr/bin/env bash
# 停止 v2 本地节点容器（只 stop，不删除容器，也不动 token_chain_data 数据）。
#
# 用法:
#   ./hack/node-v2-stop.sh          # 停止全部 tee-provider-v2-*
#   ./hack/node-v2-stop.sh 0 1      # 只停止 node0 / node1
set -euo pipefail

NODES=()
for arg in "$@"; do
    case "$arg" in
        -h|--help) sed -n '2,8p' "$0"; exit 0 ;;
        0|1|2) NODES+=("tee-provider-v2-$arg") ;;
        *) echo "usage: $0 [0|1|2 ...]" >&2; exit 2 ;;
    esac
done

if [ ${#NODES[@]} -eq 0 ]; then
    while IFS= read -r name; do
        NODES+=("$name")
    done < <(docker ps --format '{{.Names}}' --filter 'name=tee-provider-v2-')
fi

if [ ${#NODES[@]} -eq 0 ]; then
    echo "no running tee-provider-v2-* container"
    exit 0
fi

echo ">>> stopping ${NODES[*]}"
docker stop -t 2 "${NODES[@]}"

echo ">>> status"
docker ps -a --format '{{.Names}}\t{{.Status}}' | grep '^tee-provider-v2-' || true
