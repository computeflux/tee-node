#!/usr/bin/env bash
# build-agent-image.sh — 构建 proxy-agent 镜像（alpine 小静态二进制，几十 MB 级）。
#
# 用法:
#   ./build-agent-image.sh              # tag wetee/proxy-agent:<YYYY-MM-DD-HH_MM> + latest
#   ./build-agent-image.sh --push       # 构建后推送两个 tag 到 registry
#   TAG=my-tag ./build-agent-image.sh   # 自定义 tag
#
# 构建完成后：tee-node-loader 的 .env 设 AGENT_IMAGE=wetee/proxy-agent:<tag>，
# Agent 页（或 COMPOSE_PROFILES=agent）启动容器即可。NP_STATS_ADDR 由 compose
# 注入（:9601），宿主侧仅以 127.0.0.1 发布（AGENT_STATS_PORT）。
set -euo pipefail
SOURCE="$0"
while [ -h "$SOURCE" ]; do
    DIR="$( cd -P "$( dirname "$SOURCE" )" && pwd )"
    SOURCE="$(readlink "$SOURCE")"
    [[ $SOURCE != /* ]] && SOURCE="$DIR/$SOURCE"
done
DIR="$( cd -P "$( dirname "$SOURCE" )" && pwd )"   # tools/proxy

IMG="wetee/proxy-agent"
TAG="${TAG:-$(date +%Y-%m-%d-%H_%M)}"
PUSH=0
[ "${1:-}" = "--push" ] && PUSH=1

echo ">>> docker build $IMG:$TAG (VERSION=$TAG)"
docker build -f "$DIR/Dockerfile" \
    --build-arg VERSION="$TAG" \
    -t "$IMG:$TAG" -t "$IMG:latest" \
    "$DIR"

echo ">>> image sizes:"
docker images "$IMG" --format '  {{.Tag}}\t{{.Size}}' | head -4

if [ "$PUSH" = "1" ]; then
    echo ">>> pushing $IMG:$TAG / $IMG:latest"
    docker push "$IMG:$TAG"
    docker push "$IMG:latest"
fi

echo ""
echo "done → $IMG:$TAG (+latest)"
echo "hint: tee-node-loader .env 设 AGENT_IMAGE=$IMG:$TAG，Agent 页一键启动"