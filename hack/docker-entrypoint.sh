#!/bin/sh
# docker-entrypoint.sh — tee-node 容器入口：先注入 PCCS 地址，再启动节点。
#
# 背景：Intel DCAP QCNL 只认固定配置文件 /etc/sgx_default_qcnl.conf（无环境变量
# 覆盖机制），而 ego 基础镜像在构建期烘焙的 pccs_url 指向 k8s 集群内部地址
# （sgx-pccs.worker-addon.svc.cluster.local），普通宿主/compose 环境无法解析。
# 这里在启动前按 PCCS_URL 环境变量重写该文件：
#   - docker compose 栈（tee-node-loader）：默认 http://pccs:8081/sgx/certification/v4/
#     （compose 内部网络别名，见 loader docker-compose.yml 的 PCCS_NODE_URL）
#   - 宿主已有 / 外部 PCCS：PCCS_URL=<容器内可达地址>
#   - 未设置：保持镜像烘焙配置原样（与旧版镜像行为一致）
# 可选 PCCS_USE_SECURE_CERT=true|false 控制 use_secure_cert（https PCCS 用）。
#
# 裸机（非容器）多节点共享一个 PCCS 的场景不走本脚本，用同级 pccs-host-config.sh
# 直接改宿主 /etc/sgx_default_qcnl.conf。
set -eu

CONF=/etc/sgx_default_qcnl.conf

if [ -n "${PCCS_URL:-}" ]; then
    case "$PCCS_URL" in
        http://*|https://*) ;;
        *) echo "[entrypoint] ERROR: PCCS_URL 必须以 http:// 或 https:// 开头（got: $PCCS_URL）" >&2; exit 1 ;;
    esac
    # 拒绝会破坏 sed 替换/配置解析的字符（真实 URL 不会包含）
    case "$PCCS_URL" in
        *[!a-zA-Z0-9./:_=-]*)
            echo "[entrypoint] ERROR: PCCS_URL 含非法字符: $PCCS_URL" >&2; exit 1 ;;
    esac

    if [ ! -f "$CONF" ]; then
        echo "[entrypoint] WARN: $CONF 不存在，跳过 PCCS 重写" >&2
    else
        sed -i "s#\([[:space:],]*\"pccs_url\"[[:space:]]*:[[:space:]]*\"\)[^\"]*#\1${PCCS_URL}#" "$CONF"
        case "${PCCS_USE_SECURE_CERT:-}" in
            true|false)
                sed -i "s#\([[:space:],]*\"use_secure_cert\"[[:space:]]*:[[:space:]]*\)[a-z]*#\1${PCCS_USE_SECURE_CERT}#" "$CONF"
                ;;
        esac
        if grep -q "$PCCS_URL" "$CONF"; then
            echo "[entrypoint] PCCS 已注入: $(grep -n '"pccs_url"' "$CONF")"
        else
            echo "[entrypoint] WARN: pccs_url 重写后未在 $CONF 中找到目标值（配置格式可能变化），请人工检查" >&2
        fi
    fi
fi

exec ego run dsecret