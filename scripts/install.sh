#!/usr/bin/env bash
set -Eeuo pipefail

# 以 root 在 KVM 宿主机执行。不会配置 NAT；网桥缺失或不健康时调用 setup-bridge.py。
# 用法：
#   sudo ./scripts/install.sh                      一键安装/升级：已有配置自动沿用；首次安装交互输入参数
#   sudo ./scripts/install.sh --reconfigure        忽略已有配置，重新交互输入参数
#   sudo ./scripts/install.sh config.json [binary] [images.json]   指定配置安装
# 不传 images.json 时只安装 agent；母镜像由后台镜像服务器上传并下发到宿主机。
# 主控地址已锁定为 wss://api.starloft.cn/api/v1/server/agent/ws，交互安装时不询问、也不允许其它域名。
# 仅更新母镜像（fetch-images.sh 调用）：INSTALL_ONLY_IMAGES=1，只下载与校验，不装包、不动服务与配置。
#
# 可覆盖的环境变量：INSTALL_PREFIX（默认 /home/agent）、IMAGE_DIR（仅显式设置时与 config.image_dir 比对）、
# GITHUB_TOKEN、STARLOFT_SETUP_BRIDGE、STARLOFT_BRIDGE_WATCHDOG、STARLOFT_LEGACY_DATA_ROOT、
# STARLOFT_DATA_MIGRATE、STARLOFT_NETWORK_BACKUP_DIR。
# 交互式安装的参数也可用环境变量预先提供（适合无人值守）：
#   STARLOFT_HOST_CODE、STARLOFT_AGENT_TOKEN、STARLOFT_PUBLIC_IP、STARLOFT_BRIDGE、STARLOFT_MAX_INSTANCES、
#   STARLOFT_DISK_DIR、STARLOFT_IMAGE_DIR、STARLOFT_STATE_DIR、STARLOFT_ASSUME_YES=1。
# 以下仅供隔离测试使用，生产不要设置：STARLOFT_INSTALL_TESTING、STARLOFT_SYSTEMD_DIR、
# STARLOFT_OS_RELEASE、STARLOFT_SYS_CLASS_NET、STARLOFT_SETUP_BRIDGE_SCRIPT。

ROOT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
MASTER_URL="wss://api.starloft.cn/api/v1/server/agent/ws"
MASTER_DOMAIN="starloft.cn"
CONFIG_SOURCE="${1:-}"
CONFIG_ARG="${1:-}"
BINARY_SOURCE="${2:-${ROOT_DIR}/starloft-server-agent}"
MANIFEST="${3:-}"
INSTALL_PREFIX="${INSTALL_PREFIX:-/home/agent}"
IMAGE_DIR_OVERRIDE="${IMAGE_DIR:-}"
IMAGE_DIR=""
GITHUB_TOKEN="${GITHUB_TOKEN:-}"
ONLY_IMAGES="${INSTALL_ONLY_IMAGES:-0}"
SYSTEMD_DIR="${STARLOFT_SYSTEMD_DIR:-/etc/systemd/system}"
SERVICE_NAME="starloft-server-agent"
SERVICE_TEMPLATE="${ROOT_DIR}/deploy/${SERVICE_NAME}.service"
LEGACY_DATA_ROOT="${STARLOFT_LEGACY_DATA_ROOT:-/var/lib/starloft-server}"
NETWORK_BACKUP_DIR="${STARLOFT_NETWORK_BACKUP_DIR:-/home/agent/network-backup}"
PENDING_FILE="${NETWORK_BACKUP_DIR}/pending"
TESTING="${STARLOFT_INSTALL_TESTING:-0}"
DISTRO_ID=""
PKG_MANAGER=""

CLEANUP_PATHS=()
cleanup_paths() {
    local path
    for path in ${CLEANUP_PATHS[@]+"${CLEANUP_PATHS[@]}"}; do
        [[ -n "$path" ]] && rm -rf -- "$path"
    done
}
trap cleanup_paths EXIT

die() { printf '%s\n' "$*" >&2; exit 1; }
note() { printf '%s\n' "$*"; }
warn() { printf '%s\n' "$*" >&2; }
is_true() { [[ "${1:-}" == "1" ]]; }

# need <用途> <命令>...：只检查命令是否存在，不做安装。
need() {
    local purpose="$1" command missing=()
    shift
    for command in "$@"; do
        command -v "$command" >/dev/null 2>&1 || missing+=("$command")
    done
    ((${#missing[@]} == 0)) || die "缺少${purpose}: ${missing[*]}"
}

sys_class_net() { printf '%s\n' "${STARLOFT_SYS_CLASS_NET:-/sys/class/net}"; }
setup_bridge_script() { printf '%s\n' "${STARLOFT_SETUP_BRIDGE_SCRIPT:-${ROOT_DIR}/scripts/setup-bridge.py}"; }

has_content() {
    [[ -d "$1" ]] || return 1
    [[ -n "$(ls -A -- "$1" 2>/dev/null | head -n 1)" ]]
}

# install_file <mode> <source> <destination> <说明>：源与目标相同（就地重装）时跳过复制。
install_file() {
    local mode="$1" source="$2" destination="$3" label="$4"
    if [[ "$source" -ef "$destination" ]]; then
        note "已就位，无需复制: ${label}"
        return 0
    fi
    install -m "$mode" "$source" "$destination"
    note "已安装: ${label}"
}

is_absolute_dir() {
    local path="$1"
    [[ "$path" == /* && "$path" != "/" && "$path" != *'..'* ]]
}

# ---------------------------------------------------------------------------
# 依赖：先装、后验证
# ---------------------------------------------------------------------------

detect_distro() {
    local os_release="${STARLOFT_OS_RELEASE:-/etc/os-release}"
    [[ -r "$os_release" ]] || die "无法识别操作系统: ${os_release} 不可读"
    # shellcheck disable=SC1090
    . "$os_release"
    DISTRO_ID="${ID:-}"
    case "$DISTRO_ID" in
        ubuntu|debian) PKG_MANAGER=apt-get ;;
        centos|rhel|rocky|almalinux) PKG_MANAGER=dnf ;;
        *) die "暂不支持 ${DISTRO_ID:-unknown}，请使用 Ubuntu/Debian/Rocky/AlmaLinux" ;;
    esac
}

# 只检查安装器自身启动所需的工具：bash/coreutils 与包管理器。
check_installer_tools() {
    command -v "$PKG_MANAGER" >/dev/null 2>&1 || die "缺少包管理器: ${PKG_MANAGER}"
    need '安装器自身所需的基础工具（coreutils）' mktemp install mv chmod awk cp find sha256sum
}

install_dependencies() {
    case "$DISTRO_ID" in
        ubuntu|debian)
            export DEBIAN_FRONTEND=noninteractive
            apt-get update
            # iputils-arping 提供被控端使用的 iputils 版 arping（-D 冲突检测语义）；不要安装同名 arping 包。
            apt-get install -y qemu-system-x86 qemu-utils libvirt-daemon-system libvirt-clients \
                virtinst cloud-image-utils iputils-arping curl python3
            systemctl enable --now libvirtd
            ;;
        centos|rhel|rocky|almalinux)
            # RHEL 系 arping 由 iputils 提供。
            dnf install -y qemu-kvm qemu-img libvirt libvirt-daemon-kvm virt-install cloud-utils \
                iputils curl python3
            systemctl enable --now libvirtd
            ;;
    esac
}

VERIFY_COMMANDS=(qemu-img virsh virt-install cloud-localds arping python3 curl sha256sum systemctl)

verify_dependencies() {
    local command missing=()
    for command in "${VERIFY_COMMANDS[@]}"; do
        command -v "$command" >/dev/null 2>&1 || missing+=("$command")
    done
    ((${#missing[@]} == 0)) || die "依赖安装后仍缺少命令: ${missing[*]}（请手动安装后重试）"
    note "依赖检查通过: ${VERIFY_COMMANDS[*]}"
}

# 被控端按 iputils 的 -D 语义做地址冲突检测，必须确认 arping 是 iputils 实现。
verify_arping() {
    local binary=""
    if [[ -x /usr/bin/arping ]]; then
        binary=/usr/bin/arping
    elif [[ -x /usr/sbin/arping ]]; then
        binary=/usr/sbin/arping
    else
        binary="$(command -v arping || true)"
    fi
    [[ -n "$binary" ]] || die '未找到 arping；Debian/Ubuntu 请安装 iputils-arping，RHEL 系请安装 iputils'
    local output help_output
    output="$("$binary" -V 2>&1 || true)"
    if [[ "$output" != *iputils* ]]; then
        help_output="$("$binary" -h 2>&1 || "$binary" 2>&1 || true)"
        [[ "$help_output" == *iputils* ]] || die "$(printf 'arping 不是 iputils 实现: %s（%s）。被控端使用 iputils 的 -D 冲突检测（0=空闲、1=已占用、≥2=工具错误），请安装 iputils-arping（Debian/Ubuntu）或 iputils（RHEL 系）并卸载 arping 包' "$binary" "$(printf '%s' "$output" | head -n 1)")"
    fi
    note "arping 自检通过（iputils 实现，支持 -D 冲突检测）: ${binary}"
}

check_kvm_device() {
    is_true "$TESTING" && return 0
    [[ -e /dev/kvm ]] || die '/dev/kvm 不存在：请开启 CPU 虚拟化并加载 KVM 模块'
    [[ -w /dev/kvm ]] || die '/dev/kvm 不可写，请检查设备权限'
}

# ---------------------------------------------------------------------------
# 镜像清单：先完整解析并检查退出码，全部通过后才下载与原子落盘
# ---------------------------------------------------------------------------

# parse_config <config> <输出文件>：解析到临时文件，失败即整批退出。
parse_config() {
    local config="$1" out="$2" err="$3"
    CLEANUP_PATHS+=("$out" "$err")
if ! python3 - "$config" >"$out" 2>"$err" <<'PY'
import ipaddress, json, sys
from urllib.parse import urlparse

with open(sys.argv[1], encoding='utf-8') as f:
    config = json.load(f)
for key in ('master_url', 'host_code', 'agent_token', 'public_ip', 'bridge', 'disk_dir', 'image_dir', 'state_dir'):
    if not config.get(key):
        raise SystemExit('配置缺少 ' + key)
master = urlparse(config['master_url'])
master_host = (master.hostname or '').lower()
if master.scheme != 'wss':
    raise SystemExit('master_url 必须使用 wss://（主控地址已锁定为 starloft.cn）')
if master_host != 'starloft.cn' and not master_host.endswith('.starloft.cn'):
    raise SystemExit('master_url 的主控域名必须属于 starloft.cn（已锁定），当前: ' + (master_host or '无效'))
ipaddress.IPv4Address(config['public_ip'])
for key in ('bridge', 'disk_dir', 'image_dir', 'state_dir'):
    print(config[key])
PY
    then
        local message
        message="$(cat "$err")"
        die "配置解析失败: ${message:-未知错误}"
    fi
}

# parse_manifest <manifest> <输出文件>：任一非法条目整批失败，不输出任何条目。
parse_manifest() {
    local manifest="$1" out="$2" err="$3"
    CLEANUP_PATHS+=("$out" "$err")
    if ! python3 - "$manifest" >"$out" 2>"$err" <<'PY'
import json, re, sys
from urllib.parse import urlparse

with open(sys.argv[1], encoding='utf-8') as f:
    doc = json.load(f)
images = doc.get('images')
if not isinstance(images, list) or not images:
    raise SystemExit('镜像清单 images 不能为空')
seen = set()
records = []
for image in images:
    if not isinstance(image, dict):
        raise SystemExit('镜像条目必须是对象')
    for key in ('id', 'file', 'url', 'sha256'):
        if not image.get(key):
            raise SystemExit('镜像字段不能为空: ' + key)
    filename = image['file']
    if not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_.-]*', filename):
        raise SystemExit('镜像文件名非法: ' + str(filename))
    if not filename.endswith('.qcow2'):
        raise SystemExit('目前只接受 qcow2 镜像: ' + filename)
    if filename in seen:
        raise SystemExit('镜像文件名重复: ' + filename)
    seen.add(filename)
    parsed = urlparse(image['url'])
    if parsed.scheme != 'https':
        raise SystemExit('镜像 URL 必须使用 HTTPS: ' + image['id'])
    if parsed.hostname not in ('github.com', 'raw.githubusercontent.com'):
        raise SystemExit('镜像 URL 必须来自 GitHub: ' + image['id'])
    if not re.fullmatch(r'[0-9a-fA-F]{64}', image['sha256']):
        raise SystemExit('SHA256 格式无效: ' + image['id'])
    size = image.get('size')
    if size is None:
        size = ''
    else:
        if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
            raise SystemExit('镜像 size 必须是正整数: ' + image['id'])
        size = str(size)
    records.append('|'.join((image['id'], filename, image['url'], image['sha256'].lower(), size)))
for line in records:
    print(line)
PY
    then
        local message
        message="$(cat "$err")"
        die "镜像清单解析失败（整批未改动）: ${message:-未知错误}"
    fi
}

# 下载并校验单个镜像到临时文件，成功后返回临时文件路径（不落盘到目标名）。
download_image() {
    local image_id="$1" url="$2" expected="$3" size="$4"
    local temporary actual
    temporary="$(mktemp "${IMAGE_DIR}/.download.XXXXXX")"
    CLEANUP_PATHS+=("$temporary")
    # 进度信息走 stderr，stdout 只返回临时文件路径。
    printf '%s\n' "从 GitHub 拉取镜像: ${image_id}" >&2
    local curl_args=(--fail --location --proto '=https' --retry 3 --connect-timeout 20 --output "$temporary")
    if [[ -n "$GITHUB_TOKEN" ]]; then curl_args+=(--header "Authorization: Bearer ${GITHUB_TOKEN}"); fi
    curl "${curl_args[@]}" "$url" || die "镜像下载失败: ${image_id}"
    actual="$(sha256sum -- "$temporary" | awk '{print $1}')"
    [[ "$actual" == "$expected" ]] || die "镜像 SHA256 不匹配: ${image_id}（期望 ${expected}，实际 ${actual}）"
    if [[ -n "$size" ]]; then
        local written
        written="$(wc -c <"$temporary" | tr -d ' ')"
        [[ "$written" == "$size" ]] || die "镜像大小不匹配: ${image_id}（期望 ${size}，实际 ${written}）"
    fi
    qemu-img info --output=json "$temporary" | python3 -c 'import json,sys; x=json.load(sys.stdin); assert x.get("format") == "qcow2", "镜像格式不是 qcow2"' \
        || die "镜像格式不是 qcow2: ${image_id}"
    chmod 600 "$temporary"
    printf '%s\n' "$temporary"
}

# install_images <manifest>：两条入口（安装器第三个参数、fetch-images.sh）共用。
# 与 pull-image 一致：同名且摘要相同直接复用；同名摘要不同则拒绝覆盖，保留原文件。
install_images() {
    local manifest="$1"
    local parsed err records=()
    parsed="$(mktemp)"
    err="$(mktemp)"
    parse_manifest "$manifest" "$parsed" "$err"
    mapfile -t records <"$parsed"
    ((${#records[@]} > 0)) || die '镜像清单解析后为空'

    # 第一遍：全部条目先校验并检出冲突，任何一项失败都不会动到已有文件。
    local record image_id filename url expected size destination existing_sha
    local -a pending=()
    for record in "${records[@]}"; do
        IFS='|' read -r image_id filename url expected size <<<"$record"
        destination="${IMAGE_DIR}/${filename}"
        if [[ -e "$destination" || -L "$destination" ]]; then
            [[ -f "$destination" && ! -L "$destination" ]] || die "镜像目标已存在但不是普通文件: ${filename}"
            existing_sha="$(sha256sum -- "$destination" | awk '{print $1}')"
            if [[ "$existing_sha" == "$expected" ]]; then
                note "镜像已存在且校验通过: ${image_id}"
                continue
            fi
            die "镜像已存在且 SHA256 不一致，拒绝覆盖: ${filename}（原文件已保留；不同版本请使用独立文件名，避免破坏引用该母镜像的已有差分盘）"
        fi
        pending+=("$record")
    done

    # 第二遍：全部下载并校验到临时文件，任一失败即整批放弃。
    local -a staged=()
    for record in ${pending[@]+"${pending[@]}"}; do
        IFS='|' read -r image_id filename url expected size <<<"$record"
        local temporary
        temporary="$(download_image "$image_id" "$url" "$expected" "$size")"
        staged+=("${temporary}|${IMAGE_DIR}/${filename}")
    done

    # 第三遍：原子落盘（目标名此前均不存在）。
    local item target
    for item in ${staged[@]+"${staged[@]}"}; do
        temporary="${item%%|*}"
        target="${item#*|}"
        mv -f -- "$temporary" "$target"
        note "镜像安装完成: ${target}"
    done
}

# ---------------------------------------------------------------------------
# 旧节点升级：识别旧目录/旧配置，沿用原数据目录或显式迁移并核对
# ---------------------------------------------------------------------------

existing_config_candidates() {
    printf '%s\n' \
        "${INSTALL_PREFIX}/config.json" \
        /home/agent/config.json \
        /etc/starloft-server-agent/config.json \
        /usr/local/bin/config.json
}

find_existing_config() {
    local candidate
    while IFS= read -r candidate; do
        [[ -n "$candidate" && -f "$candidate" ]] || continue
        [[ "$candidate" -ef "$CONFIG_SOURCE" ]] && continue
        printf '%s\n' "$candidate"
        return 0
    done < <(existing_config_candidates)
    return 1
}

# legacy_layout_present：旧版本默认数据在 /var/lib/starloft-server/。
legacy_layout_present() {
    has_content "${LEGACY_DATA_ROOT}/instances" ||
        has_content "${LEGACY_DATA_ROOT}/images" ||
        has_content "${LEGACY_DATA_ROOT}/state"
}

merge_config_data_dirs() {
    local config="$1" values
    values="$(mktemp)"
    CLEANUP_PATHS+=("$values")
    printf '%s\n' "$DISK_DIR" "$IMAGE_DIR" "$STATE_DIR" >"$values"
    python3 - "$config" "$values" <<'PY'
import json, sys

path, values_path = sys.argv[1:3]
with open(values_path, encoding='utf-8') as f:
    disk_dir, image_dir, state_dir = [line.rstrip('\n') for line in f][:3]
with open(path, encoding='utf-8') as f:
    config = json.load(f)
config['disk_dir'] = disk_dir
config['image_dir'] = image_dir
config['state_dir'] = state_dir
with open(path, 'w', encoding='utf-8', newline='\n') as f:
    json.dump(config, f, ensure_ascii=False, indent=2)
    f.write('\n')
PY
}

# 迁移前清单（实例号/磁盘/母镜像/回执），只依赖目录扫描，不写业务文件。
inventory_data_layout() {
    local state_dir="$1" disk_dir="$2" image_dir="$3" out="$4"
    python3 - "$state_dir" "$disk_dir" "$image_dir" "$out" <<'PY'
import json, os, sys

state_dir, disk_dir, image_dir, out = sys.argv[1:5]


def list_files(directory):
    if not os.path.isdir(directory):
        return []
    names = []
    for root, _, files in os.walk(directory):
        for name in files:
            names.append(os.path.relpath(os.path.join(root, name), directory))
    return sorted(names)


instances = []
records = os.path.join(state_dir, 'instances')
if os.path.isdir(records):
    instances = sorted(n[:-5] for n in os.listdir(records) if n.endswith('.json'))

inventory = {
    'state_files': list_files(state_dir),
    'instances': instances,
    'disks': [n for n in list_files(disk_dir)],
    'images': [n for n in list_files(image_dir)],
    'receipts': len([n for n in list_files(os.path.join(state_dir, 'receipts'))]),
    'commands': len([n for n in list_files(os.path.join(state_dir, 'commands'))]),
}
with open(out, 'w', encoding='utf-8', newline='\n') as f:
    json.dump(inventory, f, ensure_ascii=False, indent=2)
print('实例号 %d、系统盘 %d、母镜像 %d、指令回执 %d、历史结果 %d' % (
    len(inventory['instances']), len(inventory['disks']), len(inventory['images']),
    inventory['receipts'], inventory['commands']))
PY
}

move_dir_contents() {
    local source="$1" target="$2" item
    [[ -d "$source" ]] || return 0
    [[ "$source" == "$target" ]] && return 0
    install -d -m 700 "$target"
    while IFS= read -r -d '' item; do
        mv -f -- "$item" "$target/"
    done < <(find "$source" -mindepth 1 -maxdepth 1 -print0)
    rmdir -- "$source" 2>/dev/null || true
}

# 迁移后核对：实例号、磁盘、母镜像引用、回执，并改写实例记录里的绝对磁盘路径。
verify_migrated_layout() {
    local before="$1" state_dir="$2" disk_dir="$3" image_dir="$4" values
    values="$(mktemp)"
    CLEANUP_PATHS+=("$values")
    printf '%s\n' "$EXISTING_DISK" "$DISK_DIR" "$EXISTING_STATE" "$STATE_DIR" >"$values"
    python3 - "$before" "$state_dir" "$disk_dir" "$image_dir" "$values" <<'PY'
import json, os, sys

before_path, state_dir, disk_dir, image_dir, values_path = sys.argv[1:6]
with open(values_path, encoding='utf-8') as f:
    old_disk, new_disk, old_state, new_state = [line.rstrip('\n') for line in f][:4]

with open(before_path, encoding='utf-8') as f:
    before = json.load(f)

problems = []


def list_files(directory):
    if not os.path.isdir(directory):
        return []
    names = []
    for root, _, files in os.walk(directory):
        for name in files:
            names.append(os.path.relpath(os.path.join(root, name), directory))
    return sorted(names)


state_files = list_files(state_dir)
missing = [n for n in before['state_files'] if n not in state_files]
if missing:
    problems.append('元数据缺失: ' + ', '.join(missing))
extra = [n for n in state_files if n not in before['state_files']]
if extra:
    problems.append('元数据多出: ' + ', '.join(extra))

disks = list_files(disk_dir)
missing = [n for n in before['disks'] if n not in disks]
if missing:
    problems.append('系统盘缺失: ' + ', '.join(missing))
images = list_files(image_dir)
missing = [n for n in before['images'] if n not in images]
if missing:
    problems.append('母镜像缺失: ' + ', '.join(missing))

# 实例记录：核对实例号，并把指向旧磁盘目录的绝对路径改写为新目录。
records_dir = os.path.join(state_dir, 'instances')
instances = sorted(n[:-5] for n in os.listdir(records_dir) if n.endswith('.json')) if os.path.isdir(records_dir) else []
if instances != before['instances']:
    problems.append('实例号不一致: 迁移前 %s，迁移后 %s' % (before['instances'], instances))
disk_names = {os.path.basename(n) for n in disks}
image_names = {os.path.basename(n) for n in images}
rewritten = 0
references_missing = []
for instance in instances:
    path = os.path.join(records_dir, instance + '.json')
    with open(path, encoding='utf-8') as f:
        record = json.load(f)
    changed = False
    disk_path = record.get('disk_path') or ''
    if old_disk and disk_path.startswith(old_disk):
        record['disk_path'] = new_disk.rstrip('/') + disk_path[len(old_disk.rstrip('/')):]
        disk_path = record['disk_path']
        changed = True
        rewritten += 1
    image_name = (record.get('params') or {}).get('image_path') or ''
    if image_name and os.path.basename(image_name) not in image_names:
        references_missing.append('%s -> %s' % (instance, image_name))
    if disk_path and os.path.basename(disk_path) not in disk_names:
        references_missing.append('%s -> %s' % (instance, disk_path))
    if changed:
        with open(path, 'w', encoding='utf-8', newline='\n') as f:
            json.dump(record, f, ensure_ascii=False, indent=2)
            f.write('\n')

receipts = len(list_files(os.path.join(state_dir, 'receipts')))
commands = len(list_files(os.path.join(state_dir, 'commands')))
if receipts != before['receipts']:
    problems.append('指令回执数量不一致: 迁移前 %d，迁移后 %d' % (before['receipts'], receipts))
if commands != before['commands']:
    problems.append('历史结果数量不一致: 迁移前 %d，迁移后 %d' % (before['commands'], commands))
if references_missing:
    problems.append('引用缺失: ' + ', '.join(references_missing))

print('迁移核对：')
print('  实例号：迁移前 %d（%s）→ 迁移后 %d（%s）' % (
    len(before['instances']), ', '.join(before['instances']) or '-',
    len(instances), ', '.join(instances) or '-'))
print('  系统盘：迁移前 %d → 迁移后 %d' % (len(before['disks']), len(disks)))
print('  母镜像：迁移前 %d → 迁移后 %d' % (len(before['images']), len(images)))
print('  指令回执：迁移前 %d → 迁移后 %d' % (before['receipts'], receipts))
print('  磁盘路径引用：改写 %d 条，缺失 %d 条' % (rewritten, len(references_missing)))
print('  数据目录：%s → %s' % (old_state, new_state))
if problems:
    for problem in problems:
        print('  [失败] ' + problem, file=sys.stderr)
    raise SystemExit(1)
print('  结论：核对通过')
PY
}

run_data_migration() {
    local backup_dir="${INSTALL_PREFIX}/data-migration/$(date -u +%Y%m%dT%H%M%SZ)"
    install -d -m 700 "$backup_dir" "$DISK_DIR" "$IMAGE_DIR" "$STATE_DIR"
    note "开始迁移旧数据到新目录，备份目录: ${backup_dir}"
    local summary
    summary="$(inventory_data_layout "$EXISTING_STATE" "$EXISTING_DISK" "$EXISTING_IMAGE" "${backup_dir}/before.json")"
    note "迁移前清单：${summary}"
    # 元数据体积小，整份复制保留可回溯副本；磁盘与母镜像按目录平移，避免占用翻倍。
    install -d -m 700 "${backup_dir}/state"
    if [[ -d "$EXISTING_STATE" ]]; then
        cp -a -- "$EXISTING_STATE/." "${backup_dir}/state/"
    fi
    move_dir_contents "$EXISTING_DISK" "$DISK_DIR"
    move_dir_contents "$EXISTING_IMAGE" "$IMAGE_DIR"
    move_dir_contents "$EXISTING_STATE" "$STATE_DIR"
    verify_migrated_layout "${backup_dir}/before.json" "$STATE_DIR" "$DISK_DIR" "$IMAGE_DIR" ||
        die "迁移后核对未通过，已停止安装。原数据保留在备份目录 ${backup_dir}，请人工核对后再重试"
    note "迁移核对通过，继续安装。"
}

# 依请求配置与既有数据决定本次生效的数据目录；不静默切换到空的新目录。
resolve_data_layout() {
    local requested_disk="$1" requested_image="$2" requested_state="$3"
    REUSE_EXISTING_DATA=0
    DATA_MIGRATION=0
    EXISTING_DATA_SOURCE=""
    EXISTING_DISK=""
    EXISTING_IMAGE=""
    EXISTING_STATE=""

    local existing_config=""
    existing_config="$(find_existing_config || true)"
    if [[ -n "$existing_config" ]]; then
        local out err
        out="$(mktemp)"
        err="$(mktemp)"
        parse_config "$existing_config" "$out" "$err"
        local settings=()
        mapfile -t settings <"$out"
        EXISTING_DISK="${settings[1]}"
        EXISTING_IMAGE="${settings[2]}"
        EXISTING_STATE="${settings[3]}"
        EXISTING_DATA_SOURCE="已安装配置 ${existing_config}"
    elif legacy_layout_present; then
        EXISTING_DISK="${LEGACY_DATA_ROOT}/instances"
        EXISTING_IMAGE="${LEGACY_DATA_ROOT}/images"
        EXISTING_STATE="${LEGACY_DATA_ROOT}/state"
        EXISTING_DATA_SOURCE="旧版本数据目录 ${LEGACY_DATA_ROOT}"
    fi

    if [[ -z "$EXISTING_DATA_SOURCE" ]]; then
        DISK_DIR="$requested_disk"
        IMAGE_DIR="$requested_image"
        STATE_DIR="$requested_state"
        return 0
    fi

    if [[ "$requested_disk" == "$EXISTING_DISK" && "$requested_image" == "$EXISTING_IMAGE" && "$requested_state" == "$EXISTING_STATE" ]]; then
        note "数据目录与${EXISTING_DATA_SOURCE}一致"
        return 0
    fi

    local existing_has=0 requested_has=0
    if has_content "$EXISTING_STATE" || has_content "$EXISTING_DISK" || has_content "$EXISTING_IMAGE"; then existing_has=1; fi
    if has_content "$requested_state" || has_content "$requested_disk" || has_content "$requested_image"; then requested_has=1; fi

    if is_true "${STARLOFT_DATA_MIGRATE:-0}"; then
        ((existing_has == 1)) || die "STARLOFT_DATA_MIGRATE=1 但${EXISTING_DATA_SOURCE}中没有可迁移的数据"
        ((requested_has == 0)) || die "迁移目标目录非空，拒绝迁移：${requested_state} / ${requested_disk} / ${requested_image}"
        DISK_DIR="$requested_disk"
        IMAGE_DIR="$requested_image"
        STATE_DIR="$requested_state"
        DATA_MIGRATION=1
        return 0
    fi

    if ((existing_has == 1 && requested_has == 0)); then
        warn "检测到${EXISTING_DATA_SOURCE}（实例/磁盘/母镜像仍在其中）。"
        warn "为避免切换后读不到存量实例，本次沿用原数据目录，不修改原文件："
        warn "  系统盘 ${EXISTING_DISK}"
        warn "  母镜像 ${EXISTING_IMAGE}"
        warn "  元数据 ${EXISTING_STATE}"
        warn "如需迁移到本次配置的目录，请加 STARLOFT_DATA_MIGRATE=1（先备份、迁移后核对实例号/磁盘/母镜像/回执）。"
        DISK_DIR="$EXISTING_DISK"
        IMAGE_DIR="$EXISTING_IMAGE"
        STATE_DIR="$EXISTING_STATE"
        REUSE_EXISTING_DATA=1
        return 0
    fi

    if ((existing_has == 0 && requested_has == 1)); then
        note "${EXISTING_DATA_SOURCE}为空，使用本次配置的数据目录"
        return 0
    fi

    die "$(printf '拒绝自动处理两处数据目录：\n  既有 %s：%s / %s / %s\n  本次：%s / %s / %s\n请先人工确认数据归属，或设置 STARLOFT_DATA_MIGRATE=1 迁移（目标目录必须为空）' \
        "$EXISTING_DATA_SOURCE" "$EXISTING_DISK" "$EXISTING_IMAGE" "$EXISTING_STATE" \
        "$requested_disk" "$requested_image" "$requested_state")"
}

# ---------------------------------------------------------------------------
# 网桥：健康时不动，缺失或不健康时（重新）配置
# ---------------------------------------------------------------------------

bridge_verify_supported() {
    local script help_output
    script="$(setup_bridge_script)"
    [[ -f "$script" ]] || return 1
    help_output="$(python3 "$script" --help 2>&1 || true)"
    [[ "$help_output" == *--verify* ]]
}

# 退出码约定（setup-bridge.py）：0 已就绪、3 未就绪（缺上联/地址/默认路由）、1 环境错误。
BRIDGE_VERIFY_STATUS=0
BRIDGE_VERIFY_OUTPUT=""
run_bridge_verify() {
    BRIDGE_VERIFY_STATUS=0
    BRIDGE_VERIFY_OUTPUT="$(python3 "$(setup_bridge_script)" --verify --config "$1" 2>&1)" ||
        BRIDGE_VERIFY_STATUS=$?
}

ensure_bridge() {
    local config="$1" script
    script="$(setup_bridge_script)"
    [[ -f "$script" ]] || die "缺少网桥脚本: ${script}"

    if [[ "${STARLOFT_SETUP_BRIDGE:-1}" == "0" ]]; then
        if bridge_verify_supported; then
            run_bridge_verify "$config"
            case "$BRIDGE_VERIFY_STATUS" in
                0) ;;
                3) die "公网网桥 ${BRIDGE} 未就绪（${BRIDGE_VERIFY_OUTPUT}）；STARLOFT_SETUP_BRIDGE=0 已关闭自动创建，请由运维配置后重试" ;;
                *) die "网桥校验环境错误（退出码 ${BRIDGE_VERIFY_STATUS}）：${BRIDGE_VERIFY_OUTPUT}" ;;
            esac
        else
            [[ -d "$(sys_class_net)/${BRIDGE}/bridge" ]] || die "公网网桥 ${BRIDGE} 不存在；请先由运维配置网桥及宿主机独立公网 IP，或去掉 STARLOFT_SETUP_BRIDGE=0 让安装器自动创建"
        fi
        note "公网网桥 ${BRIDGE} 已存在且校验通过"
        return 0
    fi

    if ! bridge_verify_supported; then
        warn '当前 setup-bridge.py 不支持 --verify，只能检查网桥是否存在，无法校验上联与默认路由'
        if [[ -d "$(sys_class_net)/${BRIDGE}/bridge" ]]; then
            note "公网网桥 ${BRIDGE} 已存在"
            return 0
        fi
        note "未发现公网网桥 ${BRIDGE}，尝试通过 netplan 自动创建（Ubuntu）"
        python3 "$script" --config "$config" --watchdog "${STARLOFT_BRIDGE_WATCHDOG:-600}"
        [[ -d "$(sys_class_net)/${BRIDGE}/bridge" ]] || die "公网网桥 ${BRIDGE} 不存在，自动创建未完成"
        return 0
    fi

    run_bridge_verify "$config"
    if [[ "$BRIDGE_VERIFY_STATUS" -eq 0 ]]; then
        note "公网网桥 ${BRIDGE} 已存在且健康（上联、桥地址、默认路由校验通过）"
        return 0
    fi
    if [[ "$BRIDGE_VERIFY_STATUS" -ne 3 ]]; then
        die "网桥校验环境错误（退出码 ${BRIDGE_VERIFY_STATUS}）：${BRIDGE_VERIFY_OUTPUT}"
    fi
    warn "公网网桥 ${BRIDGE} 未就绪（${BRIDGE_VERIFY_OUTPUT}），重新配置"
    python3 "$script" --config "$config" --watchdog "${STARLOFT_BRIDGE_WATCHDOG:-600}" ||
        die "网桥配置失败: ${BRIDGE}"
    run_bridge_verify "$config"
    [[ "$BRIDGE_VERIFY_STATUS" -eq 0 ]] ||
        die "网桥配置后校验不通过（退出码 ${BRIDGE_VERIFY_STATUS}）：${BRIDGE_VERIFY_OUTPUT}"
    note "公网网桥 ${BRIDGE} 配置完成并校验通过"
}

# ---------------------------------------------------------------------------
# systemd 单元：按 INSTALL_PREFIX 与实际数据目录渲染，默认安装结果与模板一致
# ---------------------------------------------------------------------------

render_service_unit() {
    local out="$1" values
    values="$(mktemp)"
    CLEANUP_PATHS+=("$values")
    printf '%s\n' "$INSTALL_PREFIX" "$DISK_DIR" "$IMAGE_DIR" "$STATE_DIR" >"$values"
    python3 - "$SERVICE_TEMPLATE" "$out" "$values" <<'PY'
import sys

template_path, out_path, values_path = sys.argv[1:4]
with open(values_path, encoding='utf-8') as f:
    prefix, disk_dir, image_dir, state_dir = [line.rstrip('\n') for line in f][:4]
with open(template_path, encoding='utf-8') as f:
    text = f.read()
text = text.replace('/home/agent', prefix)

paths = [prefix, disk_dir, image_dir, state_dir, '/etc/libvirt', '/var/run/libvirt']
selected = []
for path in paths:
    if not path:
        continue
    path = path.rstrip('/') or '/'
    covered = any(path == other or path.startswith(other.rstrip('/') + '/') for other in selected)
    if covered:
        continue
    selected = [other for other in selected if not (other == path or other.startswith(path.rstrip('/') + '/'))]
    selected.append(path)

lines = []
for raw in text.splitlines():
    if raw.strip().startswith('ReadWritePaths='):
        lines.append('ReadWritePaths=' + ' '.join(selected))
    else:
        lines.append(raw)
with open(out_path, 'w', encoding='utf-8', newline='\n') as f:
    f.write('\n'.join(lines) + '\n')
PY
}

# ---------------------------------------------------------------------------
# 仅更新镜像：只检查下载与校验依赖，不装包、不动服务与配置
# ---------------------------------------------------------------------------

run_images_only() {
    note '仅更新母镜像：不安装软件包、不启用或重启服务、不改写已安装配置'
    need '仅更新镜像所需的工具（不会安装软件包）' python3 curl sha256sum qemu-img mktemp install mv chmod awk wc
    local out err settings=()
    out="$(mktemp)"
    err="$(mktemp)"
    parse_config "$CONFIG_SOURCE" "$out" "$err"
    mapfile -t settings <"$out"
    IMAGE_DIR="${settings[2]}"
    if [[ -n "$IMAGE_DIR_OVERRIDE" && "$IMAGE_DIR_OVERRIDE" != "$IMAGE_DIR" ]]; then
        die "IMAGE_DIR 与 config.image_dir 不一致: ${IMAGE_DIR}（请修改 config 或不要设置 IMAGE_DIR）"
    fi
    is_absolute_dir "$IMAGE_DIR" || die "镜像目录非法: ${IMAGE_DIR}"
    install -d -m 700 "$IMAGE_DIR"
    install_images "$MANIFEST"
    if [[ -f "$PENDING_FILE" ]]; then
        warn "存在待确认的网桥配置变更（$(cat "$PENDING_FILE")）：本次未改动网络与网桥状态。"
    fi
    note '镜像更新完成：软件包、服务状态与已安装配置均未改动。'
}

# ---------------------------------------------------------------------------
# 完整安装
# ---------------------------------------------------------------------------

install_agent() {
    [[ -x "$BINARY_SOURCE" ]] || die "Linux amd64 被控端不存在: ${BINARY_SOURCE}（先 make build）"

    detect_distro
    check_installer_tools
    install_dependencies
    verify_dependencies
    verify_arping
    check_kvm_device

    local config_tmp config_err settings=()
    config_tmp="$(mktemp)"
    config_err="$(mktemp)"
    CLEANUP_PATHS+=("$config_tmp" "$config_err")
    install -m 600 "$CONFIG_SOURCE" "$config_tmp"
    parse_config "$config_tmp" "$config_tmp.parsed" "$config_err"
    mapfile -t settings <"$config_tmp.parsed"
    BRIDGE="${settings[0]}"
    local requested_disk="${settings[1]}" requested_image="${settings[2]}" requested_state="${settings[3]}"

    is_absolute_dir "$INSTALL_PREFIX" || die "INSTALL_PREFIX 必须是绝对目录: ${INSTALL_PREFIX}"
    for directory in "$requested_disk" "$requested_image" "$requested_state"; do
        is_absolute_dir "$directory" || die "实例路径非法: ${directory}"
    done

    resolve_data_layout "$requested_disk" "$requested_image" "$requested_state"
    if is_true "$REUSE_EXISTING_DATA"; then
        merge_config_data_dirs "$config_tmp"
    fi
    if is_true "$DATA_MIGRATION"; then
        run_data_migration
    fi
    if [[ -n "$IMAGE_DIR_OVERRIDE" && "$IMAGE_DIR_OVERRIDE" != "$IMAGE_DIR" ]]; then
        die "IMAGE_DIR 与 config.image_dir 不一致: ${IMAGE_DIR}（请修改 config 或不要设置 IMAGE_DIR）"
    fi

    for directory in "$DISK_DIR" "$IMAGE_DIR" "$STATE_DIR" "$INSTALL_PREFIX"; do
        is_absolute_dir "$directory" || die "实例路径非法: ${directory}"
        install -d -m 700 "$directory"
    done

    if [[ -n "$MANIFEST" ]]; then
        install_images "$MANIFEST"
    else
        note '未提供镜像清单，跳过母镜像下载；安装后可在后台宿主机详情页从镜像服务器拉取镜像。'
    fi

    if [[ -f "$PENDING_FILE" ]]; then
        PENDING_DIR="$(cat "$PENDING_FILE")"
        warn "存在待确认的网桥配置变更（${PENDING_DIR}）："
        warn "  确认网络可用: sudo python3 ${PENDING_DIR}/rollback.py --confirm"
        warn "  立即回滚: sudo python3 ${PENDING_DIR}/rollback.py --rollback ${PENDING_DIR}"
        warn '确认或等待自动回滚后再重新运行安装器。'
        exit 1
    fi
    ensure_bridge "$config_tmp"

    install_file 600 "$config_tmp" "${INSTALL_PREFIX}/config.json" "${INSTALL_PREFIX}/config.json"
    if [[ -n "$MANIFEST" ]]; then
        install_file 600 "$MANIFEST" "${INSTALL_PREFIX}/images.json" "${INSTALL_PREFIX}/images.json"
    fi
    install_file 755 "$BINARY_SOURCE" "${INSTALL_PREFIX}/${SERVICE_NAME}" "${INSTALL_PREFIX}/${SERVICE_NAME}"

    local unit_tmp
    unit_tmp="$(mktemp)"
    CLEANUP_PATHS+=("$unit_tmp")
    render_service_unit "$unit_tmp"
    local exec_line exec_binary exec_config
    exec_line="$(awk '/^ExecStart=/{sub(/^ExecStart=/, ""); print; exit}' "$unit_tmp")"
    exec_binary="${exec_line%% *}"
    exec_config="$(printf '%s\n' "$exec_line" | awk '{for (i = 1; i < NF; i++) if ($i == "-config") { print $(i + 1); exit }}')"
    [[ "$exec_binary" == "${INSTALL_PREFIX}/${SERVICE_NAME}" ]] ||
        die "systemd ExecStart(${exec_binary}) 与实际安装路径不一致"
    [[ "$exec_config" == "${INSTALL_PREFIX}/config.json" ]] ||
        die "systemd -config(${exec_config}) 与实际配置路径不一致"

    "${exec_binary}" -config "$exec_config" -check
    install -m 644 "$unit_tmp" "${SYSTEMD_DIR}/${SERVICE_NAME}.service"
    systemctl daemon-reload
    systemctl enable --now "$SERVICE_NAME"
    systemctl restart "$SERVICE_NAME"
    systemctl --no-pager --full status "$SERVICE_NAME"

    if [[ -f "$PENDING_FILE" ]]; then
        note
        note "网桥 ${BRIDGE} 已配置，但网络配置仍待确认。请新开一个 SSH 会话确认登录正常后执行（超时未确认会自动恢复原网络配置）："
        note "  sudo python3 $(cat "$PENDING_FILE")/rollback.py --confirm"
    fi
    if [[ "$INSTALL_PREFIX" != "/home/agent" ]]; then
        warn "自定义安装目录 ${INSTALL_PREFIX}：网桥回滚备份仍由 setup-bridge.py 写在 ${NETWORK_BACKUP_DIR}。"
    fi
}

# ---------------------------------------------------------------------------
# 交互式一键安装：无参数运行且没有可沿用配置时，逐项询问并生成配置
# ---------------------------------------------------------------------------

valid_ipv4() {
    local ip="$1" o1 o2 o3 o4 o
    [[ "$ip" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || return 1
    IFS=. read -r o1 o2 o3 o4 <<<"$ip"
    for o in "$o1" "$o2" "$o3" "$o4"; do
        (( 10#$o <= 255 )) || return 1
    done
    return 0
}

valid_bridge() {
    local name="$1"
    [[ "$name" =~ ^[A-Za-z0-9_.-]{1,15}$ && "$name" != "." && "$name" != ".." ]]
}

valid_max_instances() {
    [[ "$1" =~ ^[0-9]{1,5}$ ]] && (( 10#$1 >= 1 && 10#$1 <= 10000 ))
}

# detect_public_ip：取默认路由的源地址作为交互提示默认值；探测失败返回空。
detect_public_ip() {
    local value=""
    if command -v ip >/dev/null 2>&1; then
        value="$(ip -4 route get 1.1.1.1 2>/dev/null | awk '{for (i = 1; i < NF; i++) if ($i == "src") { print $(i + 1); exit }}')" || value=""
    fi
    if [[ -z "$value" ]] && command -v hostname >/dev/null 2>&1; then
        value="$(hostname -I 2>/dev/null | awk '{print $1}')" || value=""
    fi
    if [[ -n "$value" ]] && valid_ipv4 "$value"; then
        printf '%s' "$value"
    fi
    return 0
}

# prompt_line <提示> [silent]：提示写 stderr，只把去掉首尾空白的答案写 stdout。
prompt_line() {
    local prompt="$1" silent="${2:-0}" answer=""
    printf '%s' "$prompt" >&2
    if [[ "$silent" == "1" ]]; then
        IFS= read -r -s answer || { printf '\n' >&2; return 1; }
        printf '\n' >&2
    else
        IFS= read -r answer || return 1
    fi
    answer="${answer#"${answer%%[![:space:]]*}"}"
    answer="${answer%"${answer##*[![:space:]]}"}"
    printf '%s' "$answer"
}

generate_interactive_config() {
    note '未检测到已有配置，进入交互式安装。'
    note "主控地址已锁定为 ${MASTER_URL}"
    note '宿主机编码与 Agent Token 在后台 https://admin.starloft.cn 「服务器 → 宿主机」中查看。'

    local host_code="${STARLOFT_HOST_CODE:-}"
    if [[ -n "$host_code" ]]; then
        [[ "$host_code" =~ ^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$ ]] || die 'STARLOFT_HOST_CODE 格式无效'
    else
        while true; do
            host_code="$(prompt_line '宿主机编码 host_code: ')" || die '输入已结束，安装中止'
            [[ "$host_code" =~ ^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$ ]] && break
            warn '格式无效：需以字母或数字开头，只能包含字母、数字、点、下划线和连字符，最长 63 字符'
        done
    fi

    local agent_token="${STARLOFT_AGENT_TOKEN:-}"
    if [[ -n "$agent_token" ]]; then
        [[ "$agent_token" =~ ^[0-9a-fA-F]{32}$ ]] || die 'STARLOFT_AGENT_TOKEN 应为 32 位十六进制字符串'
    else
        while true; do
            agent_token="$(prompt_line 'Agent Token（后台创建/轮换宿主机时显示，输入不回显）: ' 1)" || die '输入已结束，安装中止'
            [[ "$agent_token" =~ ^[0-9a-fA-F]{32}$ ]] && break
            warn 'Agent Token 应为 32 位十六进制字符串，请重新粘贴后台显示的完整 Token'
        done
    fi

    local public_ip="${STARLOFT_PUBLIC_IP:-}" default_ip prompt
    if [[ -n "$public_ip" ]]; then
        valid_ipv4 "$public_ip" || die 'STARLOFT_PUBLIC_IP 必须是合法的 IPv4 地址'
    else
        default_ip="$(detect_public_ip)"
        if [[ -n "$default_ip" ]]; then
            prompt="宿主机公网 IPv4 [${default_ip}]: "
        else
            prompt='宿主机公网 IPv4（如 114.66.10.116）: '
        fi
        while true; do
            public_ip="$(prompt_line "$prompt")" || die '输入已结束，安装中止'
            [[ -z "$public_ip" ]] && public_ip="$default_ip"
            valid_ipv4 "$public_ip" && break
            warn '请输入合法的 IPv4 地址（如 114.66.10.116）'
        done
    fi

    local bridge="${STARLOFT_BRIDGE:-}"
    if [[ -n "$bridge" ]]; then
        valid_bridge "$bridge" || die 'STARLOFT_BRIDGE 无效：只能包含字母、数字、点、下划线和连字符，最长 15 字符'
    else
        while true; do
            bridge="$(prompt_line '公网网桥名 [br-public]: ')" || die '输入已结束，安装中止'
            [[ -z "$bridge" ]] && bridge="br-public"
            valid_bridge "$bridge" && break
            warn '网桥名无效：只能包含字母、数字、点、下划线和连字符，最长 15 字符'
        done
    fi

    local max_instances="${STARLOFT_MAX_INSTANCES:-}"
    if [[ -n "$max_instances" ]]; then
        valid_max_instances "$max_instances" || die 'STARLOFT_MAX_INSTANCES 必须在 1-10000 之间'
    else
        while true; do
            max_instances="$(prompt_line '最大实例数 [50]: ')" || die '输入已结束，安装中止'
            [[ -z "$max_instances" ]] && max_instances=50
            valid_max_instances "$max_instances" && break
            warn '最大实例数必须是 1-10000 的整数'
        done
    fi

    local disk_dir="${STARLOFT_DISK_DIR:-/home/instance}"
    local image_dir="${STARLOFT_IMAGE_DIR:-/home/images}"
    local state_dir="${STARLOFT_STATE_DIR:-${INSTALL_PREFIX}/state}"
    local directory
    for directory in "$disk_dir" "$image_dir" "$state_dir"; do
        is_absolute_dir "$directory" || die "数据目录必须是绝对路径: ${directory}"
    done

    note ''
    note '安装参数：'
    note "  主控地址（已锁定）: ${MASTER_URL}"
    note "  宿主机编码: ${host_code}"
    note "  Agent Token: 已填写（${#agent_token} 位）"
    note "  公网 IPv4: ${public_ip}"
    note "  网桥: ${bridge}"
    note "  最大实例数: ${max_instances}"
    note "  程序目录: ${INSTALL_PREFIX}"
    note "  实例目录: ${disk_dir}"
    note "  镜像目录: ${image_dir}"
    note "  状态目录: ${state_dir}"
    if ! is_true "${STARLOFT_ASSUME_YES:-0}"; then
        local answer
        answer="$(prompt_line '确认开始安装？[Y/n]: ')" || die '输入已结束，安装中止'
        if [[ -n "$answer" && ! "$answer" =~ ^[Yy]([Ee][Ss])?$ ]]; then
            die '已取消安装'
        fi
    fi

    local file
    file="$(mktemp "${TMPDIR:-/tmp}/starloft-agent-config.XXXXXX")" || die '无法创建临时配置'
    CLEANUP_PATHS+=("$file")
    (
        umask 077
        cat >"$file" <<EOF
{
 "master_url": "${MASTER_URL}",
 "host_code": "${host_code}",
 "agent_token": "${agent_token}",
 "public_ip": "${public_ip}",
 "bridge": "${bridge}",
 "disk_dir": "${disk_dir}",
 "image_dir": "${image_dir}",
 "state_dir": "${state_dir}",
 "max_instances": ${max_instances},
 "heartbeat_seconds": 15,
 "create_concurrency": 1,
 "stop_timeout_seconds": 90
}
EOF
    )
    chmod 600 "$file"
    CONFIG_SOURCE="$file"
}

# resolve_config_source <force_interactive>：显式参数 > 已有安装配置 > 仓库 config.json > 交互生成
resolve_config_source() {
    local force="${1:-0}" candidate
    if [[ -n "$CONFIG_ARG" ]]; then
        [[ -f "$CONFIG_ARG" ]] || die "配置文件不存在: $CONFIG_ARG"
        CONFIG_SOURCE="$CONFIG_ARG"
        return 0
    fi
    if ! is_true "$force"; then
        for candidate in "${INSTALL_PREFIX}/config.json" "/etc/starloft-server-agent/config.json" "/usr/local/bin/config.json"; do
            if [[ -f "$candidate" ]]; then
                note "检测到已安装配置 ${candidate}，直接沿用（重新交互配置请加 --reconfigure）"
                CONFIG_SOURCE="$candidate"
                return 0
            fi
        done
        if [[ -f "${ROOT_DIR}/config.json" ]]; then
            note "使用已有配置 ${ROOT_DIR}/config.json（重新交互配置请加 --reconfigure）"
            CONFIG_SOURCE="${ROOT_DIR}/config.json"
            return 0
        fi
    fi
    generate_interactive_config
}

main() {
    local force_interactive=0
    if [[ "${1:-}" == "--reconfigure" || "${1:-}" == "-i" ]]; then
        force_interactive=1
        shift
    fi
    CONFIG_ARG="${1:-}"
    CONFIG_SOURCE="$CONFIG_ARG"
    BINARY_SOURCE="${2:-${ROOT_DIR}/starloft-server-agent}"
    MANIFEST="${3:-}"

    is_true "$TESTING" || [[ $EUID -eq 0 ]] || die '请使用 root 或 sudo 执行'

    if is_true "$ONLY_IMAGES"; then
        [[ -n "$CONFIG_ARG" ]] || die '仅更新镜像需要显式指定 config.json 路径'
        [[ -f "$CONFIG_ARG" ]] || die "配置文件不存在: $CONFIG_ARG"
        [[ -n "$MANIFEST" ]] || die '仅更新镜像需要第 3 个参数指定镜像清单 images.json'
        [[ -f "$MANIFEST" ]] || die "镜像清单不存在: ${MANIFEST}"
        if [[ -n "$IMAGE_DIR_OVERRIDE" ]] && ! is_absolute_dir "$IMAGE_DIR_OVERRIDE"; then
            die "IMAGE_DIR 必须是绝对目录: ${IMAGE_DIR_OVERRIDE}"
        fi
        run_images_only
        return 0
    fi

    if [[ -n "$IMAGE_DIR_OVERRIDE" ]] && ! is_absolute_dir "$IMAGE_DIR_OVERRIDE"; then
        die "IMAGE_DIR 必须是绝对目录: ${IMAGE_DIR_OVERRIDE}"
    fi

    resolve_config_source "$force_interactive"
    [[ -f "$CONFIG_SOURCE" ]] || die "配置文件不存在: ${CONFIG_SOURCE}"
    if [[ -n "$MANIFEST" ]]; then
        [[ -f "$MANIFEST" ]] || die "镜像清单不存在: ${MANIFEST}"
    fi
    install_agent
}

# 允许被测试脚本 source 后直接调用内部函数；正常执行仍走 main。
if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
    main "$@"
fi
