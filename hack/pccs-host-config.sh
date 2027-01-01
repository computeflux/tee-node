#!/usr/bin/env bash
# pccs-host-config.sh — 把宿主 /etc/sgx_default_qcnl.conf 指向指定 PCCS（场景①：裸机多节点共享）。
#
# 适用：多个区块链节点直接跑在本机（非 docker compose），共享一个 PCCS——
# 用一个本机可解析的域名指过去（/etc/hosts 条目、局域网 DNS 等），写进宿主的
# QCNL 配置后同机所有 ego 节点进程都生效。
#
# docker compose 内的节点不需要本脚本：tee-node 镜像入口（hack/docker-entrypoint.sh）
# 会按 PCCS_URL 环境变量在启动时重写容器内的同一文件（compose 内部网络默认
# http://pccs:8081/sgx/certification/v4/，见 tee-node-loader）。
#
# 用法（需 root）:
#   sudo ./hack/pccs-host-config.sh http://pccs.my.lan:8081/sgx/certification/v4/
#   sudo ./hack/pccs-host-config.sh --show       # 查看当前 pccs_url / use_secure_cert
#   sudo ./hack/pccs-host-config.sh --restore    # 恢复最近一次 .bak 备份
set -euo pipefail

CONF=/etc/sgx_default_qcnl.conf

usage() {
    sed -n '2,16p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
}

[ "$(id -u)" = "0" ] || { echo "ERROR: 需要 root（sudo $0 ...）" >&2; exit 1; }
[ -f "$CONF" ] || { echo "ERROR: $CONF 不存在（非 SGX DCAP 环境？）" >&2; exit 1; }

case "${1:-}" in
    --show)
        grep -n '"pccs_url"\|"use_secure_cert"' "$CONF" || echo "（未找到 pccs_url / use_secure_cert）"
        exit 0
        ;;
    --restore)
        bak="$(ls -1t "${CONF}".bak.* 2>/dev/null | head -n 1 || true)"
        [ -n "$bak" ] || { echo "ERROR: 未找到 ${CONF}.bak.* 备份" >&2; exit 1; }
        cp -f "$bak" "$CONF"
        echo "已恢复: $bak -> $CONF"
        grep -n 'pccs_url' "$CONF" || true
        exit 0
        ;;
    -h|--help)
        usage
        exit 0
        ;;
    "")
        usage >&2
        exit 1
        ;;
esac

URL="$1"
case "$URL" in
    http://*|https://*) ;;
    *) echo "ERROR: URL 必须以 http:// 或 https:// 开头（got: $URL）" >&2; exit 1 ;;
esac
# 拒绝会破坏 sed 替换的字符（真实 URL 不会包含）
case "$URL" in
    *[!a-zA-Z0-9./:_=-]*) echo "ERROR: URL 含非法字符: $URL" >&2; exit 1 ;;
esac

BAK="${CONF}.bak.$(date +%Y%m%d-%H%M%S)"
cp -f "$CONF" "$BAK"
sed -i "s#\([[:space:],]*\"pccs_url\"[[:space:]]*:[[:space:]]*\"\)[^\"]*#\1${URL}#" "$CONF"

if grep -q "$URL" "$CONF"; then
    echo "已更新（备份: $BAK），当前配置:"
    grep -n '"pccs_url"\|"use_secure_cert"' "$CONF"
else
    mv -f "$BAK" "$CONF"   # sed 未命中 → 回滚，避免留下半改状态
    echo "ERROR: $CONF 中未找到 pccs_url 键（已回滚），请人工检查配置格式" >&2
    exit 1
fi

echo "提示: use_secure_cert 保持原值（默认 false，http 与自签 https 均可用）；"
echo "      修改后对之后新启动的节点进程生效（已在运行的进程需重启）。"