#!/usr/bin/env bash
set -Eeuo pipefail

# 独立拉取/更新 GitHub 镜像清单中的母镜像；不安装软件包、不改动服务与配置、不触碰实例磁盘。
# 用法：sudo ./scripts/fetch-images.sh [config.json] [images.json]
# 与安装器第三个参数共用同一套下载、校验与“同名不同摘要拒绝覆盖”逻辑（pull-image 行为一致）。

# STARLOFT_INSTALL_TESTING=1 仅供隔离测试（跳过 root 检查），生产不要设置。
[[ "${STARLOFT_INSTALL_TESTING:-0}" == "1" ]] || [[ $EUID -eq 0 ]] || { echo '请使用 root 执行' >&2; exit 1; }
ROOT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
INSTALL_PREFIX="${INSTALL_PREFIX:-/home/agent}"
CONFIG="${1:-${INSTALL_PREFIX}/config.json}"
MANIFEST="${2:-${INSTALL_PREFIX}/images.json}"
[[ -f "$CONFIG" ]] || { echo "缺少已安装配置: ${CONFIG}" >&2; exit 1; }
[[ -f "$MANIFEST" ]] || { echo "缺少镜像清单: ${MANIFEST}" >&2; exit 1; }

# 复用安装器的镜像下载与校验实现；INSTALL_ONLY_IMAGES=1 让安装器提前分支，
# 只检查下载/校验依赖，不装包、不启用或重启服务、不改写配置。
export INSTALL_ONLY_IMAGES=1
exec "${ROOT_DIR}/scripts/install.sh" "$CONFIG" "${INSTALL_PREFIX}/starloft-server-agent" "$MANIFEST"
