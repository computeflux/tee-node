#!/usr/bin/env bash
set -euo pipefail

# 入口：部署 nodeproxy 到主网环境 computeflux（NP_ENV=main，唯一保留的 profile）。
#
# 默认开启双域名合并转发（零环境变量）：
#   - :8443 → api.computeflux.ai（node-01），:443 → test-api.computeflux.ai（test-node-01），一域名一专属 agent
#   - 第二域名证书取 hack/ssl/test/<域名>-{fullchain,privkey}.pem；NP_EXTRA_DOMAIN="" 可关
# 各组件独立部署（无链式 deploy，deploy-server 不连带装 agent）：
#   - deploy-server      → VPS：/etc/nodeproxy-main，nodeproxy-server-main.service
#   - deploy-agent       → 本机：/etc/nodeproxy-main + /usr/local/bin/proxy-agent，nodeproxy-agent-main.service
#   - deploy-agent-extra → 本机：/etc/nodeproxy-extra + /usr/local/bin/proxy-agent-extra，nodeproxy-agent-extra.service
# 本地暂存 hack/build/proxy-main/ 按组件拆目录：certs/ 证书母本（ca.key 只在这里）+
# server/ agent-main/ agent-test/ 各组件部署包（binary+certs），详见 nodeproxy-deploy.sh 头注释。
# 原 test 环境（computefluxtest）已下线，deploy-to-test 入口已移除。
SCRIPT_DIR="$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export NP_ENV="${NP_ENV:-main}"
exec bash "$SCRIPT_DIR/nodeproxy-deploy.sh" "$@"