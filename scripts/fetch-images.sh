#!/usr/bin/env bash
set -Eeuo pipefail
# 独立拉取/更新 GitHub 镜像；不停止 Agent，不触碰实例磁盘。
[[ $EUID -eq 0 ]] || { echo '请使用 root 执行' >&2; exit 1; }
ROOT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
CONFIG="${1:-/etc/starloft-server-agent/config.json}"
MANIFEST="${2:-/etc/starloft-server-agent/images.json}"
[[ -f "$CONFIG" && -f "$MANIFEST" ]] || { echo '缺少已安装的配置或镜像清单' >&2; exit 1; }
IMAGE_DIR="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["image_dir"])' "$CONFIG")"
export IMAGE_DIR
# 复用安装器的下载和 SHA256 校验，不重复实现下载安全逻辑。
export INSTALL_ONLY_IMAGES=1
exec "${ROOT_DIR}/scripts/install.sh" "$CONFIG" /usr/local/bin/starloft-server-agent "$MANIFEST"
