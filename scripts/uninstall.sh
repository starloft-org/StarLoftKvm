#!/usr/bin/env bash
set -Eeuo pipefail

# 只卸载 Agent，不删除虚拟机、镜像、磁盘或宿主网络配置。
# 自定义安装目录时用 INSTALL_PREFIX 覆盖（与 install.sh 保持一致）。
# STARLOFT_INSTALL_TESTING=1 仅供隔离测试（跳过 root 检查），生产不要设置。
[[ "${STARLOFT_INSTALL_TESTING:-0}" == "1" ]] || [[ $EUID -eq 0 ]] || { echo '请使用 root 执行' >&2; exit 1; }
INSTALL_PREFIX="${INSTALL_PREFIX:-/home/agent}"
SYSTEMD_DIR="${STARLOFT_SYSTEMD_DIR:-/etc/systemd/system}"

systemctl disable --now starloft-server-agent 2>/dev/null || true
rm -f "${SYSTEMD_DIR}/starloft-server-agent.service"
systemctl daemon-reload
rm -f "${INSTALL_PREFIX}/starloft-server-agent"
printf '%s\n' 'Agent 已卸载。配置、实例、母镜像及网桥均保留。'
