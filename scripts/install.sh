#!/usr/bin/env bash
set -Eeuo pipefail

# 以 root 在 KVM 宿主机执行。不会配置 NAT；Ubuntu/netplan 下网桥不存在时会调用 setup-bridge.py 创建网桥。
# 用法：sudo ./scripts/install.sh /path/to/config.json /path/to/starloft-server-agent [images.json]
# 不传 images.json 时只安装 agent；母镜像由后台镜像服务器上传并下发到宿主机。

ROOT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
CONFIG_SOURCE="${1:-${ROOT_DIR}/config.example.json}"
BINARY_SOURCE="${2:-${ROOT_DIR}/starloft-server-agent}"
MANIFEST="${3:-}"
INSTALL_PREFIX="${INSTALL_PREFIX:-/usr/local/bin}"
IMAGE_DIR="${IMAGE_DIR:-/var/lib/starloft-server/images}"
GITHUB_TOKEN="${GITHUB_TOKEN:-}"

[[ $EUID -eq 0 ]] || { echo '请使用 root 或 sudo 执行' >&2; exit 1; }
[[ -f "$CONFIG_SOURCE" ]] || { echo "配置文件不存在: $CONFIG_SOURCE" >&2; exit 1; }
[[ -x "$BINARY_SOURCE" ]] || { echo "Linux amd64 被控端不存在: $BINARY_SOURCE（先 make build）" >&2; exit 1; }
if [[ -n "$MANIFEST" ]]; then
    [[ -f "$MANIFEST" ]] || { echo "镜像清单不存在: $MANIFEST" >&2; exit 1; }
fi
for command in curl python3 sha256sum qemu-img systemctl install; do
    command -v "$command" >/dev/null || { echo "缺少安装依赖: $command" >&2; exit 1; }
done

if [[ -r /etc/os-release ]]; then . /etc/os-release; else echo '无法识别操作系统' >&2; exit 1; fi
case "${ID:-}" in
    ubuntu|debian)
        export DEBIAN_FRONTEND=noninteractive
        apt-get update
        apt-get install -y qemu-system-x86 qemu-utils libvirt-daemon-system libvirt-clients virtinst cloud-image-utils arping curl python3
        systemctl enable --now libvirtd
        ;;
    centos|rhel|rocky|almalinux)
        dnf install -y qemu-kvm qemu-img libvirt libvirt-daemon-kvm virt-install cloud-utils arping curl python3
        systemctl enable --now libvirtd
        ;;
    *) echo "暂不支持 ${ID:-unknown}，请使用 Ubuntu/Debian/Rocky/AlmaLinux" >&2; exit 1 ;;
esac
[[ -e /dev/kvm ]] || { echo '/dev/kvm 不存在：请开启 CPU 虚拟化并加载 KVM 模块' >&2; exit 1; }
[[ -w /dev/kvm ]] || { echo '/dev/kvm 不可写，请检查设备权限' >&2; exit 1; }

CONFIG_TMP="$(mktemp)"
trap 'rm -f -- "$CONFIG_TMP"' EXIT
install -m 600 "$CONFIG_SOURCE" "$CONFIG_TMP"
# 解析配置，只读取路径/网桥，不在安装时改动宿主机公网配置。
mapfile -t SETTINGS < <(python3 - "$CONFIG_TMP" <<'PY'
import ipaddress, json, sys
with open(sys.argv[1], encoding='utf-8') as f: c = json.load(f)
for key in ('master_url', 'host_code', 'agent_token', 'public_ip', 'bridge', 'disk_dir', 'image_dir', 'state_dir'):
    if not c.get(key): raise SystemExit('配置缺少 ' + key)
ipaddress.IPv4Address(c['public_ip'])
print(c['bridge'])
print(c['disk_dir'])
print(c['image_dir'])
print(c['state_dir'])
PY
)
BRIDGE="${SETTINGS[0]}"
DISK_DIR="${SETTINGS[1]}"
IMAGE_DIR_FROM_CONFIG="${SETTINGS[2]}"
STATE_DIR="${SETTINGS[3]}"
[[ "$IMAGE_DIR_FROM_CONFIG" == "$IMAGE_DIR" ]] || { echo "IMAGE_DIR 与 config.image_dir 不一致: $IMAGE_DIR_FROM_CONFIG" >&2; exit 1; }
for directory in "$DISK_DIR" "$IMAGE_DIR" "$STATE_DIR"; do
    [[ "$directory" == /* && "$directory" != "/" && "$directory" != *'..'* ]] || { echo "实例路径非法: $directory" >&2; exit 1; }
    install -d -m 700 "$directory"
done

if [[ -n "$MANIFEST" ]]; then
mapfile -t IMAGES < <(python3 - "$MANIFEST" <<'PY'
import json, re, sys
from urllib.parse import urlparse
with open(sys.argv[1], encoding='utf-8') as f: doc = json.load(f)
images = doc.get('images')
if not isinstance(images, list) or not images: raise SystemExit('镜像清单 images 不能为空')
for image in images:
    for key in ('id', 'file', 'url', 'sha256'): assert image.get(key), '镜像字段不能为空: ' + key
    assert re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_.-]*', image['file']), '镜像文件名非法'
    assert image['file'].endswith('.qcow2'), '目前只接受 qcow2 镜像'
    parsed = urlparse(image['url'])
    assert parsed.scheme == 'https', '镜像 URL 必须使用 HTTPS'
    assert parsed.hostname == 'github.com' or parsed.hostname == 'raw.githubusercontent.com', '镜像 URL 必须来自 GitHub'
    assert re.fullmatch(r'[0-9a-fA-F]{64}', image['sha256']), 'SHA256 格式无效'
    print('|'.join((image['id'], image['file'], image['url'], image['sha256'].lower())))
PY
)
for record in "${IMAGES[@]}"; do
    IFS='|' read -r image_id filename url expected <<<"$record"
    destination="${IMAGE_DIR}/${filename}"
    if [[ -f "$destination" ]] && [[ "$(sha256sum "$destination" | awk '{print $1}')" == "$expected" ]]; then
        echo "镜像已存在且校验通过: $image_id"
    else
        temporary="$(mktemp "${IMAGE_DIR}/.download.XXXXXX")"
        echo "从 GitHub 拉取镜像: $image_id"
        curl_args=(--fail --location --proto '=https' --retry 3 --connect-timeout 20 --output "$temporary")
        if [[ -n "$GITHUB_TOKEN" ]]; then curl_args+=(--header "Authorization: Bearer ${GITHUB_TOKEN}"); fi
        curl "${curl_args[@]}" "$url"
        actual="$(sha256sum "$temporary" | awk '{print $1}')"
        [[ "$actual" == "$expected" ]] || { rm -f "$temporary"; echo "镜像 SHA256 不匹配: $image_id" >&2; exit 1; }
        qemu-img info --output=json "$temporary" | python3 -c 'import json,sys; x=json.load(sys.stdin); assert x.get("format") == "qcow2", "镜像格式不是 qcow2"'
        chmod 600 "$temporary"
        mv -f "$temporary" "$destination"
        echo "镜像安装完成: $destination"
    fi
done
else
    echo '未提供镜像清单，跳过母镜像下载；安装后可在后台宿主机详情页从镜像服务器拉取镜像。'
fi

if [[ "${INSTALL_ONLY_IMAGES:-0}" == "1" ]]; then
    echo '镜像下载与校验已完成，未改动服务或网络。'
    exit 0
fi

PENDING_FILE=/var/lib/starloft-server/network-backup/pending
if [[ -f "$PENDING_FILE" ]]; then
    PENDING_DIR="$(cat "$PENDING_FILE")"
    echo "存在待确认的网桥配置变更（${PENDING_DIR}）：" >&2
    echo "  确认网络可用: sudo python3 ${PENDING_DIR}/rollback.py --confirm" >&2
    echo "  立即回滚: sudo python3 ${PENDING_DIR}/rollback.py --rollback ${PENDING_DIR}" >&2
    echo "确认或等待自动回滚后再重新运行安装器。" >&2
    exit 1
fi
if [[ ! -d "/sys/class/net/${BRIDGE}/bridge" ]]; then
    if [[ "${STARLOFT_SETUP_BRIDGE:-1}" == "0" ]]; then
        echo "公网网桥 ${BRIDGE} 不存在；请先由运维配置网桥及宿主机独立公网 IP，或去掉 STARLOFT_SETUP_BRIDGE=0 让安装器自动创建" >&2
        exit 1
    fi
    echo "未发现公网网桥 ${BRIDGE}，尝试通过 netplan 自动创建（Ubuntu）"
    python3 "${ROOT_DIR}/scripts/setup-bridge.py" --config "$CONFIG_TMP" --watchdog "${STARLOFT_BRIDGE_WATCHDOG:-600}"
fi
[[ -d "/sys/class/net/${BRIDGE}/bridge" ]] || { echo "公网网桥 ${BRIDGE} 不存在，自动创建未完成" >&2; exit 1; }

install -d -m 700 /etc/starloft-server-agent
install -m 600 "$CONFIG_TMP" /etc/starloft-server-agent/config.json
if [[ -n "$MANIFEST" ]]; then
    install -m 600 "$MANIFEST" /etc/starloft-server-agent/images.json
fi
install -m 755 "$BINARY_SOURCE" "${INSTALL_PREFIX}/starloft-server-agent"
install -m 644 "${ROOT_DIR}/deploy/starloft-server-agent.service" /etc/systemd/system/starloft-server-agent.service
"${INSTALL_PREFIX}/starloft-server-agent" -config /etc/starloft-server-agent/config.json -check
systemctl daemon-reload
systemctl enable --now starloft-server-agent
systemctl restart starloft-server-agent
systemctl --no-pager --full status starloft-server-agent

if [[ -f "$PENDING_FILE" ]]; then
    echo
    echo "网桥 ${BRIDGE} 已创建，但网络配置仍待确认。请新开一个 SSH 会话确认登录正常后执行（超时未确认会自动恢复原网络配置）："
    echo "  sudo python3 $(cat "$PENDING_FILE")/rollback.py --confirm"
fi
