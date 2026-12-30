#!/usr/bin/env bash
set -euo pipefail

# 新入口：部署 nodeproxy 到主网环境 computeflux（NP_ENV=main）。
#
# 与测试环境并存：main 使用独立的
#   - 配置目录 /etc/nodeproxy-main
#   - 证书构建目录 hack/build/proxy-main/certs
#   - systemd 服务 nodeproxy-server-main.service / nodeproxy-agent-main.service
# 因此 computefluxtest（test）与 computeflux（main）可同时在线，互不影响。
SCRIPT_DIR="$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export NP_ENV="${NP_ENV:-main}"
exec bash "$SCRIPT_DIR/nodeproxy-deploy.sh" "$@"