#!/usr/bin/env bash
# 隔离验证：不改动本机系统路径。外部命令（apt-get/dnf/systemctl/curl/qemu-img/arping/python3）
# 全部用 PATH 桩模拟，安装目标、systemd 目录、数据目录都落在 mktemp 临时目录内。
# 运行：bash scripts/tests/install_test.sh
# 说明：测试只读不会写本机配置；若本机已安装 StarLoft Agent，测试会读取 /home/agent/config.json
#       等旧路径作为“既有配置”输入（只读），在干净机器上运行结果更确定。

set -uo pipefail

TESTS_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd -- "$TESTS_DIR/../.." && pwd)"
INSTALL_SH="$ROOT_DIR/scripts/install.sh"
FETCH_SH="$ROOT_DIR/scripts/fetch-images.sh"
SERVICE_TEMPLATE="$ROOT_DIR/deploy/starloft-server-agent.service"
BASE_PATH="/usr/bin:/bin"

STUB_ROOT="$(mktemp -d)"
STUB_DIR="$STUB_ROOT/bin"
PKG_DIR="$STUB_ROOT/pkg"
WORK=""
CALL_LOG=""
OUTPUT=""
STATUS=0
PASS=0
FAIL=0
FAILED=()

REAL_PYTHON=""
for candidate in python3 python; do
    path="$(command -v "$candidate" || true)"
    [[ -n "$path" ]] || continue
    if "$path" -c 'print(1)' >/dev/null 2>&1; then
        REAL_PYTHON="$path"
        break
    fi
done
[[ -n "$REAL_PYTHON" ]] || { echo '需要本机可用的 python3/python' >&2; exit 1; }

cleanup_all() { rm -rf -- "$STUB_ROOT" ${WORK:+"$WORK"}; }
trap cleanup_all EXIT

# ---------------------------------------------------------------------------
# 桩命令
# ---------------------------------------------------------------------------

write_pkg_stub() {
    local name="$1"
    mkdir -p "$PKG_DIR"
    cat >"$PKG_DIR/$name" <<'EOF'
#!/usr/bin/env bash
printf 'pkgcmd %s %s\n' "$(basename "$0")" "$*" >>"$CALL_LOG"
exit 0
EOF
    chmod +x "$PKG_DIR/$name"
}

install_packages() {
    local name
    for name in qemu-img virt-install virsh cloud-localds arping; do
        cp -- "$PKG_DIR/$name" "$STUB_DIR/$name"
    done
}

reset_packages() {
    local name
    for name in qemu-img virt-install virsh cloud-localds arping; do
        rm -f -- "$STUB_DIR/$name"
    done
}

make_stubs() {
    mkdir -p "$STUB_DIR" "$PKG_DIR"

    cat >"$STUB_DIR/python3" <<EOF
#!/usr/bin/env bash
args=()
case "\$(uname -s)" in
    MINGW*|MSYS*)
        for argument in "\$@"; do
            if [[ "\$argument" == /* ]]; then
                args+=("\$(cygpath -w -- "\$argument")")
            else
                args+=("\$argument")
            fi
        done
        ;;
    *) args=("\$@") ;;
esac
export PYTHONUTF8=1 PYTHONIOENCODING=utf-8
"$REAL_PYTHON" "\${args[@]}" | tr -d '\r'
exit \${PIPESTATUS[0]}
EOF

    cat >"$STUB_DIR/apt-get" <<'EOF'
#!/usr/bin/env bash
printf 'apt-get %s\n' "$*" >>"$CALL_LOG"
if [[ "${1:-}" == "install" && "${STUB_PKG_INSTALL_NOTHING:-0}" != "1" ]]; then
    for name in qemu-img virt-install virsh cloud-localds arping; do
        [[ -f "$STUB_DIR/$name" ]] || cp -- "$PKG_DIR/$name" "$STUB_DIR/$name"
    done
fi
exit 0
EOF

    cat >"$STUB_DIR/dnf" <<'EOF'
#!/usr/bin/env bash
printf 'dnf %s\n' "$*" >>"$CALL_LOG"
if [[ "${1:-}" == "install" ]]; then
    for name in qemu-img virt-install virsh cloud-localds arping; do
        [[ -f "$STUB_DIR/$name" ]] || cp -- "$PKG_DIR/$name" "$STUB_DIR/$name"
    done
fi
exit 0
EOF

    cat >"$STUB_DIR/systemctl" <<'EOF'
#!/usr/bin/env bash
printf 'systemctl %s\n' "$*" >>"$CALL_LOG"
exit 0
EOF

    cat >"$STUB_DIR/curl" <<'EOF'
#!/usr/bin/env bash
printf 'curl %s\n' "$*" >>"$CALL_LOG"
output=""
url=""
while (($#)); do
    case "$1" in
        --output) output="$2"; shift 2 ;;
        --header|--retry|--connect-timeout|--proto) shift 2 ;;
        http://*|https://*) url="$1"; shift ;;
        *) shift ;;
    esac
done
name="$(basename -- "$url")"
if [[ -n "${CURL_FAIL_NAME:-}" && "$name" == "$CURL_FAIL_NAME" ]]; then
    echo "curl: (22) 拉取失败" >&2
    exit 22
fi
source_file="${CURL_FIXTURE_DIR}/${name}"
if [[ ! -f "$source_file" ]]; then
    echo "curl: 无 fixture: $name" >&2
    exit 22
fi
cp -- "$source_file" "$output"
EOF

    cat >"$STUB_DIR/qemu-img" <<'EOF'
#!/usr/bin/env bash
printf 'qemu-img %s\n' "$*" >>"$CALL_LOG"
case "${1:-}" in
    info)
        if [[ "${QEMU_IMG_BAD:-0}" == "1" ]]; then
            printf '{"format":"raw"}\n'
        else
            printf '{"format":"qcow2"}\n'
        fi
        exit 0
        ;;
esac
exit 0
EOF

    cat >"$STUB_DIR/arping" <<'EOF'
#!/usr/bin/env bash
printf 'arping %s\n' "$*" >>"$CALL_LOG"
case "${1:-}" in
    -V)
        if [[ "${ARPING_BAD:-0}" == "1" ]]; then
            echo "arping version 2.24"
        else
            echo "iputils arping 20240117"
        fi
        ;;
    *)
        if [[ "${ARPING_BAD:-0}" == "1" ]]; then
            echo "Usage: arping [-fqbDUAV] [-c count] destination"
        else
            echo "Usage: iputils arping [-fqbDUAV] destination"
        fi
        ;;
esac
exit 0
EOF

    chmod +x "$STUB_DIR/python3" "$STUB_DIR/apt-get" "$STUB_DIR/dnf" "$STUB_DIR/systemctl" \
        "$STUB_DIR/curl" "$STUB_DIR/qemu-img" "$STUB_DIR/arping"
    # MSYS 的 install -d 无法 chmod 目录，Windows 下用 mkdir+chmod 的等价替身；Linux 用系统 install。
    case "$(uname -s)" in
        MINGW*|MSYS*)
            cat >"$STUB_DIR/install" <<'EOF'
#!/usr/bin/env bash
mode=0755
make_dirs=0
paths=()
while (($#)); do
    case "$1" in
        -d) make_dirs=1; shift ;;
        -m) mode="$2"; shift 2 ;;
        -o|-g) shift 2 ;;
        --) shift ;;
        *) paths+=("$1"); shift ;;
    esac
done
if ((make_dirs)); then
    for path in "${paths[@]}"; do
        mkdir -p -- "$path" || exit 1
        chmod "$mode" -- "$path" 2>/dev/null || true
    done
    exit 0
fi
destination="${paths[${#paths[@]}-1]}"
for source in "${paths[@]:0:${#paths[@]}-1}"; do
    cp -- "$source" "$destination" || exit 1
    chmod "$mode" -- "$destination" 2>/dev/null || true
done
exit 0
EOF
            chmod +x "$STUB_DIR/install"
            ;;
    esac
    # 包管理器“安装”进 PATH 的命令：qemu-img/arping 用带真实行为的桩，其余只记录调用。
    cp -- "$STUB_DIR/qemu-img" "$PKG_DIR/qemu-img"
    cp -- "$STUB_DIR/arping" "$PKG_DIR/arping"
    write_pkg_stub virt-install
    write_pkg_stub virsh
    write_pkg_stub cloud-localds
    install_packages
}

# ---------------------------------------------------------------------------
# 用例夹具
# ---------------------------------------------------------------------------

write_bridge_stub() {
    cat >"$1" <<'EOF'
import json, os, sys

argv = sys.argv[1:]
if '--help' in argv:
    print('usage: setup-bridge.py [--config CONFIG] [--verify] [--watchdog SECONDS]')
    raise SystemExit(0)
if '--verify' in argv:
    with open(os.environ['CALL_LOG'], 'a', encoding='utf-8') as f:
        f.write('bridge verify\n')
    try:
        with open(os.environ['BRIDGE_STATE_FILE'], encoding='utf-8') as f:
            state = json.load(f).get('state')
    except Exception:
        state = 'absent'
    if state == 'healthy':
        raise SystemExit(0)
    if state == 'error':
        print('setup-bridge.py: 读取 config 失败（环境错误）', file=sys.stderr)
        raise SystemExit(1)
    print('网桥未就绪：缺少上联端口或默认路由不在桥上', file=sys.stderr)
    raise SystemExit(3)
if '--config' in argv:
    with open(os.environ['CALL_LOG'], 'a', encoding='utf-8') as f:
        f.write('bridge reconfigure\n')
    state = 'healthy' if os.environ.get('BRIDGE_RECONFIGURE_OK', '1') == '1' else 'unhealthy'
    with open(os.environ['BRIDGE_STATE_FILE'], 'w', encoding='utf-8') as f:
        json.dump({'state': state}, f)
    print('网桥已配置')
    raise SystemExit(0)
print('noop')
EOF
}

new_case() {
    CASE="$1"
    CASE_FAILED=0
    WORK="$(mktemp -d)"
    CALL_LOG="$WORK/calls.log"
    : >"$CALL_LOG"
    mkdir -p "$WORK/agent" "$WORK/systemd" "$WORK/images" "$WORK/instance" "$WORK/state" \
        "$WORK/legacy" "$WORK/fixtures"
    printf 'ID=debian\nVERSION_ID="12"\n' >"$WORK/os-release"
    printf '{"state":"healthy"}\n' >"$WORK/bridge-state.json"
    write_bridge_stub "$WORK/setup-bridge.py"
    printf 'qcow2-fixture-content-v1\n' >"$WORK/fixtures/ubuntu-24.04.qcow2"
    printf 'qcow2-fixture-content-v2\n' >"$WORK/fixtures/ubuntu-24.06.qcow2"
    cat >"$WORK/agent-src" <<'EOF'
#!/usr/bin/env bash
printf 'agent %s\n' "$*" >>"$CALL_LOG"
exit 0
EOF
    chmod +x "$WORK/agent-src"
    export INSTALL_PREFIX="$WORK/agent"
}

write_config() {
    cat >"$1" <<EOF
{
  "master_url": "wss://api.starloft.cn/api/v1/server/agent/ws",
  "host_code": "kvm-test-01",
  "agent_token": "test-token",
  "public_ip": "192.0.2.10",
  "bridge": "br-public",
  "disk_dir": "$2",
  "image_dir": "$3",
  "state_dir": "$4",
  "max_instances": 5,
  "heartbeat_seconds": 15,
  "create_concurrency": 1,
  "stop_timeout_seconds": 90
}
EOF
}

sha_of() { sha256sum -- "$1" 2>/dev/null | awk '{print $1}'; }

write_manifest() {
    local out="$1"
    shift
    {
        printf '{"version": 1, "images": ['
        local first=1 entry
        for entry in "$@"; do
            ((first)) || printf ','
            first=0
            printf '%s' "$entry"
        done
        printf ']}\n'
    } >"$out"
}

image_entry() { # <file> <sha> [size]
    local file="$1" sha="$2" size="${3:-}"
    if [[ -n "$size" ]]; then
        printf '{"id":"%s","name":"%s","file":"%s","url":"https://github.com/org/repo/releases/download/images-v1/%s","sha256":"%s","size":%s}' \
            "${file%.qcow2}" "$file" "$file" "$file" "$sha" "$size"
    else
        printf '{"id":"%s","name":"%s","file":"%s","url":"https://github.com/org/repo/releases/download/images-v1/%s","sha256":"%s"}' \
            "${file%.qcow2}" "$file" "$file" "$file" "$sha"
    fi
}

run_with_env() { # <bin_dir> <cmd...>
    local bin_dir="$1"
    shift
    PATH="$bin_dir:$BASE_PATH" \
        STARLOFT_INSTALL_TESTING=1 \
        STARLOFT_SYSTEMD_DIR="$WORK/systemd" \
        STARLOFT_OS_RELEASE="$WORK/os-release" \
        STARLOFT_SYS_CLASS_NET="$WORK/sys-class-net" \
        STARLOFT_SETUP_BRIDGE_SCRIPT="$WORK/setup-bridge.py" \
        STARLOFT_LEGACY_DATA_ROOT="$WORK/legacy" \
        STARLOFT_NETWORK_BACKUP_DIR="$WORK/network-backup" \
        CALL_LOG="$CALL_LOG" \
        CURL_FIXTURE_DIR="$WORK/fixtures" \
        BRIDGE_STATE_FILE="$WORK/bridge-state.json" \
        STUB_DIR="$STUB_DIR" \
        PKG_DIR="$PKG_DIR" \
        ARPING_BAD="${ARPING_BAD:-0}" \
        QEMU_IMG_BAD="${QEMU_IMG_BAD:-0}" \
        CURL_FAIL_NAME="${CURL_FAIL_NAME:-}" \
        STUB_PKG_INSTALL_NOTHING="${STUB_PKG_INSTALL_NOTHING:-0}" \
        BRIDGE_RECONFIGURE_OK="${BRIDGE_RECONFIGURE_OK:-1}" \
        "$@"
}

run_install() { run_with_env "$STUB_DIR" bash "$INSTALL_SH" "$@"; }
run_fetch() { run_with_env "$STUB_DIR" bash "$FETCH_SH" "$@"; }

capture() {
    OUTPUT="$("$@" 2>&1)"
    STATUS=$?
}

capture_stdin() { # <stdin text> <cmd...>
    local input="$1"
    shift
    OUTPUT="$(printf '%s' "$input" | "$@" 2>&1)"
    STATUS=$?
}

# ---------------------------------------------------------------------------
# 断言
# ---------------------------------------------------------------------------

check() {
    local description="$1"
    shift
    if "$@"; then
        return 0
    fi
    CASE_FAILED=1
    printf '  x %s\n' "$description" >&2
    return 1
}

check_contains() {
    local description="$1" needle="$2" haystack="$3"
    if [[ "$haystack" == *"$needle"* ]]; then
        return 0
    fi
    CASE_FAILED=1
    printf '  x %s（未找到「%s」）\n' "$description" "$needle" >&2
    printf '    输出尾部: %s\n' "$(printf '%s' "$haystack" | tail -n 6 | tr '\n' ' ')" >&2
    return 1
}

check_not_contains() {
    local description="$1" needle="$2" haystack="$3"
    if [[ "$haystack" != *"$needle"* ]]; then
        return 0
    fi
    CASE_FAILED=1
    printf '  x %s（不应出现「%s」）\n' "$description" "$needle" >&2
    return 1
}

check_eq() {
    local description="$1" expected="$2" actual="$3"
    if [[ "$expected" == "$actual" ]]; then
        return 0
    fi
    CASE_FAILED=1
    printf '  x %s（期望 %s，实际 %s）\n' "$description" "$expected" "$actual" >&2
    return 1
}

check_exit_zero() {
    if [[ "$STATUS" -ne 0 ]]; then
        printf '    退出码 %s，输出末 12 行:\n%s\n' "$STATUS" \
            "$(printf '%s' "$OUTPUT" | tail -n 12 | sed 's/^/      /')" >&2
    fi
    check_eq '退出码应为 0' '0' "$STATUS"
}

check_exit_nonzero() {
    if [[ "$STATUS" -ne 0 ]]; then
        return 0
    fi
    CASE_FAILED=1
    printf '  x 退出码应非 0\n' >&2
    return 1
}

not_grep() { ! grep -q -- "$1" "$2"; }

calls() { cat "$CALL_LOG"; }

finish_case() {
    if ((CASE_FAILED == 0)); then
        PASS=$((PASS + 1))
        printf 'OK %s\n' "$CASE"
    else
        FAIL=$((FAIL + 1))
        FAILED+=("$CASE")
        printf 'FAIL %s\n' "$CASE"
    fi
    unset INSTALL_PREFIX INSTALL_ONLY_IMAGES STARLOFT_DATA_MIGRATE IMAGE_DIR ARPING_BAD \
        QEMU_IMG_BAD CURL_FAIL_NAME STUB_PKG_INSTALL_NOTHING BRIDGE_RECONFIGURE_OK 2>/dev/null
    rm -rf -- "$WORK"
    WORK=""
}

# ---------------------------------------------------------------------------
# 用例
# ---------------------------------------------------------------------------

# 22：仅更新镜像不装包、不启用/重启服务、不改配置与已装单元
case_images_only() {
    new_case '22 仅更新镜像：只下载校验，不装包/不动服务/不改配置'
    install_packages
    write_config "$WORK/agent/config.json" "$WORK/instance" "$WORK/images" "$WORK/state"
    write_manifest "$WORK/agent/images.json" \
        "$(image_entry ubuntu-24.04.qcow2 "$(sha_of "$WORK/fixtures/ubuntu-24.04.qcow2")")"
    printf 'sentinel-unit\n' >"$WORK/systemd/starloft-server-agent.service"
    local config_sha unit_sha
    config_sha="$(sha_of "$WORK/agent/config.json")"
    unit_sha="$(sha_of "$WORK/systemd/starloft-server-agent.service")"

    capture run_fetch
    check_exit_zero || true
    check_contains '应提示只更新镜像' '仅更新母镜像' "$OUTPUT" || true
    check_contains '镜像应安装完成' '镜像安装完成' "$OUTPUT" || true
    check '镜像文件应存在' test -f "$WORK/images/ubuntu-24.04.qcow2" || true
    check_eq '镜像内容应为 fixture' "$(sha_of "$WORK/fixtures/ubuntu-24.04.qcow2")" \
        "$(sha_of "$WORK/images/ubuntu-24.04.qcow2")" || true
    check '不应调用 apt-get' not_grep 'apt-get' "$CALL_LOG" || true
    check '不应调用 dnf' not_grep 'dnf' "$CALL_LOG" || true
    check '不应调用 systemctl' not_grep 'systemctl' "$CALL_LOG" || true
    check_eq '已安装配置不应改变' "$config_sha" "$(sha_of "$WORK/agent/config.json")" || true
    check_eq '已安装 systemd 单元不应改变' "$unit_sha" "$(sha_of "$WORK/systemd/starloft-server-agent.service")" || true

    # 干净主机（PATH 里没有包管理器）也必须能更新镜像
    local bin_no_pm="$WORK/bin-no-pm"
    mkdir -p "$bin_no_pm"
    cp -a "$STUB_DIR/." "$bin_no_pm/"
    rm -f "$bin_no_pm/apt-get" "$bin_no_pm/dnf"
    : >"$CALL_LOG"
    export INSTALL_ONLY_IMAGES=1
    capture run_with_env "$bin_no_pm" bash "$INSTALL_SH" \
        "$WORK/agent/config.json" "$WORK/agent/starloft-server-agent" "$WORK/agent/images.json"
    check_exit_zero || true
    check_contains '应复用已存在镜像' '镜像已存在且校验通过' "$OUTPUT" || true
    unset INSTALL_ONLY_IMAGES
    finish_case
}

# 21/05：清单任一非法则整批失败，且不覆盖任何已有文件
case_manifest_atomic() {
    new_case '21 清单第二项非法：整批失败，第一项也不落盘'
    install_packages
    write_config "$WORK/agent/config.json" "$WORK/instance" "$WORK/images" "$WORK/state"
    local good bad
    good="$(image_entry ubuntu-24.04.qcow2 "$(sha_of "$WORK/fixtures/ubuntu-24.04.qcow2")")"
    bad='{"id":"bad","name":"bad","file":"ubuntu-24.06.qcow2","url":"https://github.com/org/repo/releases/download/images-v1/ubuntu-24.06.qcow2","sha256":"zzzz"}'
    write_manifest "$WORK/agent/images.json" "$good" "$bad"
    capture run_fetch
    check_exit_nonzero || true
    check_contains '应报清单解析失败' '镜像清单解析失败' "$OUTPUT" || true
    check '第一项不应落盘' test ! -e "$WORK/images/ubuntu-24.04.qcow2" || true
    check '解析失败前不应发起下载' not_grep 'curl' "$CALL_LOG" || true

    # 同名已有文件也不能被先覆盖
    printf 'old-image-content\n' >"$WORK/images/ubuntu-24.04.qcow2"
    local old_sha
    old_sha="$(sha_of "$WORK/images/ubuntu-24.04.qcow2")"
    : >"$CALL_LOG"
    export INSTALL_ONLY_IMAGES=1
    capture run_install "$WORK/agent/config.json" "$WORK/agent/starloft-server-agent" "$WORK/agent/images.json"
    unset INSTALL_ONLY_IMAGES
    check_exit_nonzero || true
    check_eq '同名文件应保持原样' "$old_sha" "$(sha_of "$WORK/images/ubuntu-24.04.qcow2")" || true
    finish_case

    new_case '05 申报大小不符：拒绝落盘'
    install_packages
    write_config "$WORK/agent/config.json" "$WORK/instance" "$WORK/images" "$WORK/state"
    write_manifest "$WORK/agent/images.json" \
        "$(image_entry ubuntu-24.04.qcow2 "$(sha_of "$WORK/fixtures/ubuntu-24.04.qcow2")" 1)"
    export INSTALL_ONLY_IMAGES=1
    capture run_install "$WORK/agent/config.json" "$WORK/agent/starloft-server-agent" "$WORK/agent/images.json"
    unset INSTALL_ONLY_IMAGES
    check_exit_nonzero || true
    check_contains '应报大小不匹配' '镜像大小不匹配' "$OUTPUT" || true
    check '不应落盘' test ! -e "$WORK/images/ubuntu-24.04.qcow2" || true
    check '临时文件不应残留' test -z "$(ls -A "$WORK/images" | grep -v '^\.download' || true)" || true
    finish_case
}

# 05：同名不同摘要拒绝覆盖（与 pull-image 一致）
case_same_name_conflict() {
    new_case '05 同名不同摘要：拒绝覆盖并保留原文件'
    install_packages
    write_config "$WORK/agent/config.json" "$WORK/instance" "$WORK/images" "$WORK/state"
    printf 'old-image-content\n' >"$WORK/images/ubuntu-24.04.qcow2"
    local old_sha
    old_sha="$(sha_of "$WORK/images/ubuntu-24.04.qcow2")"
    write_manifest "$WORK/agent/images.json" \
        "$(image_entry ubuntu-24.04.qcow2 "$(sha_of "$WORK/fixtures/ubuntu-24.04.qcow2")")"
    export INSTALL_ONLY_IMAGES=1
    capture run_install "$WORK/agent/config.json" "$WORK/agent/starloft-server-agent" "$WORK/agent/images.json"
    check_exit_nonzero || true
    check_contains '应拒绝覆盖' '拒绝覆盖' "$OUTPUT" || true
    check_contains '应提示每版本独立文件名' '独立文件名' "$OUTPUT" || true
    check_eq '原文件摘要应不变' "$old_sha" "$(sha_of "$WORK/images/ubuntu-24.04.qcow2")" || true
    check '拒绝覆盖前不应下载' not_grep 'curl' "$CALL_LOG" || true

    # 摘要一致则复用，不下载
    : >"$CALL_LOG"
    write_manifest "$WORK/agent/images.json" "$(image_entry ubuntu-24.04.qcow2 "$old_sha")"
    capture run_install "$WORK/agent/config.json" "$WORK/agent/starloft-server-agent" "$WORK/agent/images.json"
    unset INSTALL_ONLY_IMAGES
    check_exit_zero || true
    check_contains '应复用已有镜像' '镜像已存在且校验通过' "$OUTPUT" || true
    check '复用不应触发下载' not_grep 'curl' "$CALL_LOG" || true

    # 下载后格式不是 qcow2：拒绝落盘
    new_case '05 下载内容不是 qcow2：拒绝落盘'
    install_packages
    write_config "$WORK/agent/config.json" "$WORK/instance" "$WORK/images" "$WORK/state"
    write_manifest "$WORK/agent/images.json" \
        "$(image_entry ubuntu-24.04.qcow2 "$(sha_of "$WORK/fixtures/ubuntu-24.04.qcow2")")"
    export INSTALL_ONLY_IMAGES=1 QEMU_IMG_BAD=1
    capture run_install "$WORK/agent/config.json" "$WORK/agent/starloft-server-agent" "$WORK/agent/images.json"
    unset INSTALL_ONLY_IMAGES QEMU_IMG_BAD
    check_exit_nonzero || true
    check_contains '应报格式错误' '镜像格式不是 qcow2' "$OUTPUT" || true
    check '不应落盘' test ! -e "$WORK/images/ubuntu-24.04.qcow2" || true
    finish_case
}

# 14：干净主机未预装 qemu-img 时先装依赖
case_dependency_order() {
    new_case '14 未预装 qemu-img：先装依赖再校验'
    reset_packages
    write_config "$WORK/agent/config.json" "$WORK/instance" "$WORK/images" "$WORK/state"
    write_manifest "$WORK/agent/images.json" \
        "$(image_entry ubuntu-24.04.qcow2 "$(sha_of "$WORK/fixtures/ubuntu-24.04.qcow2")")"
    check '用例前提：qemu-img 不应预装' test ! -e "$STUB_DIR/qemu-img" || true

    capture run_install "$WORK/agent/config.json" "$WORK/agent-src" "$WORK/agent/images.json"
    check_exit_zero || true
    check_contains '应输出依赖检查通过' '依赖检查通过' "$OUTPUT" || true
    check_contains '应先调用包管理器' 'apt-get install' "$(calls)" || true
    check_contains '应安装镜像' '镜像安装完成' "$OUTPUT" || true
    check '镜像文件应存在' test -f "$WORK/images/ubuntu-24.04.qcow2" || true
    check_contains '应完成 arping 自检' 'arping 自检通过' "$OUTPUT" || true
    finish_case

    new_case '14 依赖装完仍缺失：明确报错'
    reset_packages
    write_config "$WORK/agent/config.json" "$WORK/instance" "$WORK/images" "$WORK/state"
    export STUB_PKG_INSTALL_NOTHING=1
    capture run_install "$WORK/agent/config.json" "$WORK/agent-src"
    unset STUB_PKG_INSTALL_NOTHING
    check_exit_nonzero || true
    check_contains '应报告依赖缺失' '依赖安装后仍缺少命令' "$OUTPUT" || true
    check_contains '应列出 qemu-img' 'qemu-img' "$OUTPUT" || true
    finish_case

    new_case '14 缺少包管理器：安装器自身工具检查阶段报错'
    reset_packages
    write_config "$WORK/agent/config.json" "$WORK/instance" "$WORK/images" "$WORK/state"
    local bin_no_pm="$WORK/bin-no-pm"
    mkdir -p "$bin_no_pm"
    cp -a "$STUB_DIR/." "$bin_no_pm/"
    rm -f "$bin_no_pm/apt-get" "$bin_no_pm/dnf"
    capture run_with_env "$bin_no_pm" bash "$INSTALL_SH" "$WORK/agent/config.json" "$WORK/agent-src"
    check_exit_nonzero || true
    check_contains '应提示缺少包管理器' '缺少包管理器' "$OUTPUT" || true
    finish_case
}

# 23：自定义安装目录时 systemd 单元与自检路径一致；默认渲染与模板一致
case_service_paths() {
    new_case '23 自定义 INSTALL_PREFIX：单元路径与自检一致'
    reset_packages
    install_packages
    write_config "$WORK/agent/config.json" "$WORK/instance" "$WORK/images" "$WORK/state"
    capture run_install "$WORK/agent/config.json" "$WORK/agent-src"
    check_exit_zero || true
    local unit="$WORK/systemd/starloft-server-agent.service"
    check '单元应已安装' test -f "$unit" || true
    local exec_line config_arg
    exec_line="$(awk '/^ExecStart=/{sub(/^ExecStart=/, ""); print; exit}' "$unit")"
    config_arg="$(awk '{for (i = 1; i < NF; i++) if ($i == "-config") {print $(i + 1); exit}}' <<<"$exec_line")"
    check_eq 'ExecStart 应指向安装目录' "$WORK/agent/starloft-server-agent" "${exec_line%% *}" || true
    check_eq 'ExecStart -config 应与安装配置一致' "$WORK/agent/config.json" "$config_arg" || true
    check_contains '自检应使用同一配置文件' "-config $WORK/agent/config.json -check" "$(calls)" || true
    check_not_contains '单元不应残留 /home/agent' '/home/agent' "$(cat "$unit")" || true
    local rw
    rw="$(awk '/^ReadWritePaths=/{sub(/^ReadWritePaths=/, ""); print; exit}' "$unit")"
    check_contains 'ReadWritePaths 应含实例目录' "$WORK/instance" "$rw" || true
    check_contains 'ReadWritePaths 应含母镜像目录' "$WORK/images" "$rw" || true
    check_contains 'ReadWritePaths 应含状态目录' "$WORK/state" "$rw" || true
    unset INSTALL_PREFIX
    finish_case

    new_case '23 默认安装路径渲染结果与仓库模板逐字节一致'
    local default_unit="$WORK/default.service"
    PATH="$STUB_DIR:$BASE_PATH" bash -c 'source "$1"; INSTALL_PREFIX=/home/agent; DISK_DIR=/home/instance; IMAGE_DIR=/home/images; STATE_DIR=/home/agent/state; render_service_unit "$2"' \
        _ "$INSTALL_SH" "$default_unit"
    check '应能渲染默认单元' test -f "$default_unit" || true
    if [[ -f "$default_unit" ]]; then
        if ! diff -q "$SERVICE_TEMPLATE" "$default_unit" >/dev/null 2>&1; then
            CASE_FAILED=1
            printf '  x 默认渲染应与仓库模板一致\n' >&2
            diff -u "$SERVICE_TEMPLATE" "$default_unit" >&2 || true
        fi
    fi
    finish_case
}

# 13：旧节点升级识别旧目录，优先沿用原数据；显式迁移时核对
case_legacy_upgrade() {
    new_case '13 旧节点升级：沿用原数据目录，不切到空目录'
    reset_packages
    install_packages
    mkdir -p "$WORK/legacy/instances/srv-1" "$WORK/legacy/images" "$WORK/legacy/state/instances" \
        "$WORK/legacy/state/receipts" "$WORK/legacy/state/commands"
    printf 'disk\n' >"$WORK/legacy/instances/srv-1/system.qcow2"
    printf 'image-base\n' >"$WORK/legacy/images/ubuntu-24.04.qcow2"
    cat >"$WORK/legacy/state/instances/srv-1.json" <<EOF
{"instance_no":"srv-1","managed_by":"starloft-server-agent","disk_path":"$WORK/legacy/instances/srv-1/system.qcow2","params":{"instance_no":"srv-1","image_path":"ubuntu-24.04.qcow2"}}
EOF
    printf '{"cmd_id":"c1","action":"create","acked":true}\n' >"$WORK/legacy/state/receipts/aaa.json"
    printf '{"cmd_id":"c0"}\n' >"$WORK/legacy/state/commands/bbb.json"
    write_config "$WORK/new-config.json" "$WORK/new-instance" "$WORK/new-images" "$WORK/new-state"

    capture run_install "$WORK/new-config.json" "$WORK/agent-src"
    check_exit_zero || true
    check_contains '应提示沿用原数据目录' '沿用原数据目录' "$OUTPUT" || true
    check_contains '应提示迁移开关' 'STARLOFT_DATA_MIGRATE=1' "$OUTPUT" || true
    check_contains '配置应指向旧实例目录' "$WORK/legacy/instances" "$(cat "$WORK/agent/config.json")" || true
    check_contains '配置应指向旧状态目录' "$WORK/legacy/state" "$(cat "$WORK/agent/config.json")" || true
    check_contains '配置应指向旧母镜像目录' "$WORK/legacy/images" "$(cat "$WORK/agent/config.json")" || true
    finish_case

    new_case '13 显式迁移：备份、迁移并核对实例号/磁盘/母镜像/回执'
    reset_packages
    install_packages
    mkdir -p "$WORK/legacy/instances/srv-1" "$WORK/legacy/images" "$WORK/legacy/state/instances" \
        "$WORK/legacy/state/receipts"
    printf 'disk\n' >"$WORK/legacy/instances/srv-1/system.qcow2"
    printf 'image-base\n' >"$WORK/legacy/images/ubuntu-24.04.qcow2"
    cat >"$WORK/legacy/state/instances/srv-1.json" <<EOF
{"instance_no":"srv-1","managed_by":"starloft-server-agent","disk_path":"$WORK/legacy/instances/srv-1/system.qcow2","params":{"instance_no":"srv-1","image_path":"ubuntu-24.04.qcow2"}}
EOF
    printf '{"cmd_id":"c1","action":"create","acked":true}\n' >"$WORK/legacy/state/receipts/aaa.json"
    write_config "$WORK/agent/config.json" "$WORK/legacy/instances" "$WORK/legacy/images" "$WORK/legacy/state"
    write_config "$WORK/new-config.json" "$WORK/new-instance" "$WORK/new-images" "$WORK/new-state"

    export STARLOFT_DATA_MIGRATE=1
    capture run_install "$WORK/new-config.json" "$WORK/agent-src"
    unset STARLOFT_DATA_MIGRATE
    check_exit_zero || true
    check_contains '应输出迁移核对' '迁移核对' "$OUTPUT" || true
    check_contains '核对应通过' '核对通过' "$OUTPUT" || true
    check_contains '应核对实例号' '实例号：迁移前 1' "$OUTPUT" || true
    check_contains '应核对母镜像' '母镜像：迁移前 1' "$OUTPUT" || true
    check_contains '应核对回执' '指令回执：迁移前 1' "$OUTPUT" || true
    check '磁盘应迁移到新目录' test -f "$WORK/new-instance/srv-1/system.qcow2" || true
    check '母镜像应迁移到新目录' test -f "$WORK/new-images/ubuntu-24.04.qcow2" || true
    check '实例记录应迁移到新目录' test -f "$WORK/new-state/instances/srv-1.json" || true
    check_contains '实例记录磁盘路径应改写' "$WORK/new-instance/srv-1/system.qcow2" \
        "$(cat "$WORK/new-state/instances/srv-1.json" 2>/dev/null)" || true
    check_contains '配置应指向新目录' "$WORK/new-state" "$(cat "$WORK/agent/config.json")" || true
    check '应保留迁移备份目录' test -d "$WORK/agent/data-migration" || true
    finish_case

    # 两处非空且不同：拒绝自动处理
    new_case '13 两处数据都不为空：拒绝自动处理'
    reset_packages
    install_packages
    mkdir -p "$WORK/legacy/state/instances" "$WORK/new-state/instances"
    printf '{}\n' >"$WORK/legacy/state/instances/srv-old.json"
    printf '{}\n' >"$WORK/new-state/instances/srv-new.json"
    write_config "$WORK/agent/config.json" "$WORK/legacy/instances" "$WORK/legacy/images" "$WORK/legacy/state"
    write_config "$WORK/new-config.json" "$WORK/new-instance" "$WORK/new-images" "$WORK/new-state"
    capture run_install "$WORK/new-config.json" "$WORK/agent-src"
    check_exit_nonzero || true
    check_contains '应拒绝自动处理' '拒绝自动处理两处数据目录' "$OUTPUT" || true
    finish_case
}

# 12/补充：网桥存在但不健康时必须重新配置，不能只凭目录存在跳过
case_bridge_health() {
    new_case '12 网桥健康：不重复配置'
    reset_packages
    install_packages
    write_config "$WORK/agent/config.json" "$WORK/instance" "$WORK/images" "$WORK/state"
    capture run_install "$WORK/agent/config.json" "$WORK/agent-src"
    check_exit_zero || true
    check_contains '应校验网桥' 'bridge verify' "$(calls)" || true
    check '健康时不应重新配置' not_grep 'bridge reconfigure' "$CALL_LOG" || true
    check_contains '应提示网桥健康' '已存在且健康' "$OUTPUT" || true
    finish_case

    new_case '12 残留空桥（目录存在但不健康）：重新配置'
    reset_packages
    install_packages
    printf '{"state":"unhealthy"}\n' >"$WORK/bridge-state.json"
    mkdir -p "$WORK/sys-class-net/br-public"
    write_config "$WORK/agent/config.json" "$WORK/instance" "$WORK/images" "$WORK/state"
    capture run_install "$WORK/agent/config.json" "$WORK/agent-src"
    check_exit_zero || true
    check_contains '应重新配置' 'bridge reconfigure' "$(calls)" || true
    check_contains '应提示重新配置' '重新配置' "$OUTPUT" || true
    check_contains '配置后应再次校验' '配置完成并校验通过' "$OUTPUT" || true
    finish_case

    new_case '12 STARLOFT_SETUP_BRIDGE=0 且网桥不健康：拒绝继续'
    reset_packages
    install_packages
    printf '{"state":"unhealthy"}\n' >"$WORK/bridge-state.json"
    write_config "$WORK/agent/config.json" "$WORK/instance" "$WORK/images" "$WORK/state"
    export STARLOFT_SETUP_BRIDGE=0
    capture run_install "$WORK/agent/config.json" "$WORK/agent-src"
    unset STARLOFT_SETUP_BRIDGE
    check_exit_nonzero || true
    check_contains '应提示未就绪' '未就绪' "$OUTPUT" || true
    check_contains '应提示关闭了自动创建' '已关闭自动创建' "$OUTPUT" || true
    finish_case

    new_case '12 --verify 环境错误（退出码 1）：报错但不重配'
    reset_packages
    install_packages
    printf '{"state":"error"}\n' >"$WORK/bridge-state.json"
    write_config "$WORK/agent/config.json" "$WORK/instance" "$WORK/images" "$WORK/state"
    capture run_install "$WORK/agent/config.json" "$WORK/agent-src"
    check_exit_nonzero || true
    check_contains '应报环境错误' '环境错误' "$OUTPUT" || true
    check '环境错误不应重配网桥' not_grep 'bridge reconfigure' "$CALL_LOG" || true
    finish_case
}

# 15：arping 必须是 iputils 实现
case_arping() {
    new_case '15 arping 非 iputils 实现：清晰报错'
    reset_packages
    install_packages
    write_config "$WORK/agent/config.json" "$WORK/instance" "$WORK/images" "$WORK/state"
    export ARPING_BAD=1
    capture run_install "$WORK/agent/config.json" "$WORK/agent-src"
    unset ARPING_BAD
    check_exit_nonzero || true
    check_contains '应指出不是 iputils' '不是 iputils 实现' "$OUTPUT" || true
    check_contains '应给出包名' 'iputils-arping' "$OUTPUT" || true
    finish_case

    new_case '15 依赖清单：Debian 系安装 iputils-arping'
    if grep -q 'iputils-arping' "$INSTALL_SH" && ! grep -q 'cloud-image-utils arping' "$INSTALL_SH"; then
        :
    else
        CASE_FAILED=1
        printf '  x install.sh 的 Debian 依赖清单应使用 iputils-arping\n' >&2
    fi
    finish_case
}

# 13 附带：IMAGE_DIR 显式设置与 config 不一致时拒绝；不设置时以 config 为准
case_image_dir_override() {
    new_case '13 config.image_dir 优先，不再要求等于 /home/images'
    install_packages
    write_config "$WORK/agent/config.json" "$WORK/instance" "$WORK/images" "$WORK/state"
    write_manifest "$WORK/agent/images.json" \
        "$(image_entry ubuntu-24.04.qcow2 "$(sha_of "$WORK/fixtures/ubuntu-24.04.qcow2")")"
    export INSTALL_ONLY_IMAGES=1
    capture run_install "$WORK/agent/config.json" "$WORK/agent/starloft-server-agent" "$WORK/agent/images.json"
    unset INSTALL_ONLY_IMAGES
    check_exit_zero || true
    check '镜像应落在 config.image_dir' test -f "$WORK/images/ubuntu-24.04.qcow2" || true

    : >"$CALL_LOG"
    export INSTALL_ONLY_IMAGES=1 IMAGE_DIR="$WORK/other-images"
    capture run_install "$WORK/agent/config.json" "$WORK/agent/starloft-server-agent" "$WORK/agent/images.json"
    unset INSTALL_ONLY_IMAGES IMAGE_DIR
    check_exit_nonzero || true
    check_contains '应报告 IMAGE_DIR 不一致' '不一致' "$OUTPUT" || true
    finish_case
}

# 24：交互式一键安装 + 主控域名锁定
case_interactive_install() {
    new_case '24 交互式一键安装：无参数询问全部参数并锁定 starloft.cn'
    reset_packages
    install_packages
    unset STARLOFT_HOST_CODE STARLOFT_AGENT_TOKEN STARLOFT_PUBLIC_IP STARLOFT_BRIDGE STARLOFT_MAX_INSTANCES \
        STARLOFT_DISK_DIR STARLOFT_IMAGE_DIR STARLOFT_STATE_DIR STARLOFT_ASSUME_YES 2>/dev/null
    export STARLOFT_DISK_DIR="$WORK/instance" STARLOFT_IMAGE_DIR="$WORK/images" STARLOFT_STATE_DIR="$WORK/state"
    # 模拟已构建好二进制的仓库目录，无参数安装时默认使用 <仓库>/starloft-server-agent
    mkdir -p "$WORK/repo/scripts" "$WORK/repo/deploy"
    cp "$INSTALL_SH" "$WORK/repo/scripts/install.sh"
    cp "$SERVICE_TEMPLATE" "$WORK/repo/deploy/starloft-server-agent.service"
    cp "$WORK/agent-src" "$WORK/repo/starloft-server-agent"
    chmod +x "$WORK/repo/starloft-server-agent"
    # host_code、首次输错被拒的 token、正确 token、public_ip、bridge 回车、最大实例数回车、确认 y
    local token='0123456789abcdef0123456789abcdef'
    capture_stdin $'kvm-test-01\nbad-token\n'"${token}"$'\n192.0.2.10\n\n\ny\n' \
        run_with_env "$STUB_DIR" bash "$WORK/repo/scripts/install.sh" --reconfigure
    check_exit_zero || true
    local cfg="$WORK/agent/config.json"
    check '交互安装应写出配置' test -f "$cfg" || true
    check_contains '主控地址应锁定 starloft.cn' 'wss://api.starloft.cn/api/v1/server/agent/ws' "$(cat "$cfg" 2>/dev/null)" || true
    check_contains '应写入 host_code' '"host_code": "kvm-test-01"' "$(cat "$cfg" 2>/dev/null)" || true
    check_contains '应写入 agent_token' "\"agent_token\": \"${token}\"" "$(cat "$cfg" 2>/dev/null)" || true
    check_contains '应写入 public_ip' '"public_ip": "192.0.2.10"' "$(cat "$cfg" 2>/dev/null)" || true
    check_contains '网桥回车应取默认 br-public' '"bridge": "br-public"' "$(cat "$cfg" 2>/dev/null)" || true
    check_contains '最大实例数回车应取默认 50' '"max_instances": 50' "$(cat "$cfg" 2>/dev/null)" || true
    check_contains '应提示 Token 格式错误并重试' '32 位十六进制' "$OUTPUT" || true
    check_contains '应打印主控锁定提示' '主控地址已锁定' "$OUTPUT" || true
    unset STARLOFT_DISK_DIR STARLOFT_IMAGE_DIR STARLOFT_STATE_DIR
    finish_case

    new_case '24 主控域名锁定：非 starloft.cn 的 master_url 被拒绝'
    reset_packages
    install_packages
    write_config "$WORK/agent/config.json" "$WORK/instance" "$WORK/images" "$WORK/state"
    sed -i 's#wss://api.starloft.cn/#wss://api.example.com/#' "$WORK/agent/config.json"
    capture run_install "$WORK/agent/config.json" "$WORK/agent-src"
    check_exit_nonzero || true
    check_contains '应提示主控域名已锁定' 'starloft.cn' "$OUTPUT" || true
    finish_case

    new_case '24 无参数一键升级：自动沿用已安装配置，无需交互'
    reset_packages
    install_packages
    write_config "$WORK/agent/config.json" "$WORK/instance" "$WORK/images" "$WORK/state"
    mkdir -p "$WORK/repo/scripts" "$WORK/repo/deploy"
    cp "$INSTALL_SH" "$WORK/repo/scripts/install.sh"
    cp "$SERVICE_TEMPLATE" "$WORK/repo/deploy/starloft-server-agent.service"
    cp "$WORK/agent-src" "$WORK/repo/starloft-server-agent"
    chmod +x "$WORK/repo/starloft-server-agent"
    capture run_with_env "$STUB_DIR" bash "$WORK/repo/scripts/install.sh"
    check_exit_zero || true
    check_contains '应提示沿用已安装配置' '检测到已安装配置' "$OUTPUT" || true
    check_contains '原 host_code 应保留' '"host_code": "kvm-test-01"' "$(cat "$WORK/agent/config.json" 2>/dev/null)" || true
    finish_case
}

main() {
    make_stubs
    printf '隔离测试桩目录: %s\n' "$STUB_ROOT"
    # CASE_FILTER 只用于调试单个用例，例如 CASE_FILTER=case_dependency_order
    local cases=(
        case_images_only
        case_manifest_atomic
        case_same_name_conflict
        case_dependency_order
        case_service_paths
        case_legacy_upgrade
        case_bridge_health
        case_arping
        case_image_dir_override
        case_interactive_install
    )
    if [[ -n "${CASE_FILTER:-}" ]]; then
        # shellcheck disable=SC2086
        set -- $CASE_FILTER
        cases=("$@")
    fi
    local case_name
    for case_name in "${cases[@]}"; do
        "$case_name"
    done
    printf '\n通过 %d，失败 %d\n' "$PASS" "$FAIL"
    if ((FAIL > 0)); then
        printf '失败用例: %s\n' "${FAILED[*]}"
        exit 1
    fi
    exit 0
}

main "$@"
