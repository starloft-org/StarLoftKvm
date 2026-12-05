#!/usr/bin/env bash
set -Eeuo pipefail
[[ $EUID -eq 0 ]] || { echo '请使用 root 执行' >&2; exit 1; }
# 只卸载 Agent，不删除虚拟机、镜像、磁盘或宿主网络配置。
systemctl disable --now starloft-server-agent 2>/dev/null || true
rm -f /etc/systemd/system/starloft-server-agent.service
systemctl daemon-reload
rm -f /usr/local/bin/starloft-server-agent
printf '%s\n' 'Agent 已卸载。配置、实例、母镜像及网桥均保留。'
