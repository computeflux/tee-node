#!/usr/bin/env bash
set -euo pipefail

# 兼容入口：部署 nodeproxy 到测试环境 computefluxtest（NP_ENV=test）。
# 逻辑全部在 nodeproxy-deploy.sh，本文件只负责选 profile 并转交。
SCRIPT_DIR="$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export NP_ENV="${NP_ENV:-test}"
exec bash "$SCRIPT_DIR/nodeproxy-deploy.sh" "$@"