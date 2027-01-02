#!/usr/bin/env bash
# StarLoft KVM 被控端在线一键安装：下载源码 → 必要时安装 Go → 编译 → 进入交互式安装。
#
# 用法（root，或 sudo）：
#   curl -fsSL https://raw.githubusercontent.com/starloft-org/StarLoftKvm/main/scripts/quick-install.sh | sudo bash
#   curl -fsSL https://raw.githubusercontent.com/starloft-org/StarLoftKvm/main/scripts/quick-install.sh | sudo bash -s -- --reconfigure
#
# 可选环境变量：
#   STARLOFT_KVM_REF      源码版本（默认 main，可填 tag 或 commit）
#   STARLOFT_KVM_VERSION  写入被控端 hello 的版本号（默认 1.3.0）
#   STARLOFT_KVM_DIR      源码与二进制目录（默认 /root/StarLoftKvm；已有 config.json 不会被覆盖）
#   STARLOFT_GO_VERSION   需要安装的 Go 版本（默认 1.26.0）
#   STARLOFT_GOPROXY      Go 模块代理（默认 https://goproxy.cn,direct）
#   STARLOFT_GOSUMDB      Go 校验数据库（默认 sum.golang.google.cn）
#   STARLOFT_CDN_BASE     覆盖逐文件下载基址（默认优先直连 GitHub 归档）
set -Eeuo pipefail

REPO="starloft-org/StarLoftKvm"
REF="${STARLOFT_KVM_REF:-main}"
KVM_VERSION="${STARLOFT_KVM_VERSION:-1.3.0}"
WORK_DIR="${STARLOFT_KVM_DIR:-/root/StarLoftKvm}"
GO_VERSION="${STARLOFT_GO_VERSION:-1.26.0}"
GO_SHA256="aac1b08a0fb0c4e0a7c1555beb7b59180b05dfc5a3d62e40e9de90cd42f88235" # go1.26.0.linux-amd64.tar.gz
GOPROXY_VALUE="${STARLOFT_GOPROXY:-https://goproxy.cn,direct}"
GOSUMDB_VALUE="${STARLOFT_GOSUMDB:-sum.golang.google.cn}"

# 编译与安装所需的全部源码文件（与仓库同步维护：新增 Go 源文件或脚本时要加进来）。
FILES=(
    go.mod
    go.sum
    cmd/starloft-server-agent/main.go
    internal/agent/agent.go
    internal/agent/hostname.go
    internal/buildinfo/version.go
    internal/config/config.go
    internal/protocol/message.go
    internal/runner/arping.go
    internal/runner/cloudinit.go
    internal/runner/exec.go
    internal/runner/image.go
    internal/runner/instances.go
    internal/runner/metadata.go
    internal/runner/resources.go
    internal/runner/runner.go
    internal/runner/stats_linux.go
    internal/runner/stats_other.go
    internal/runner/types.go
    internal/runner/usage.go
    internal/runner/usage_store.go
    scripts/install.sh
    scripts/setup-bridge.py
    scripts/fetch-images.sh
    scripts/uninstall.sh
    deploy/starloft-server-agent.service
    config.example.json
)

die() { printf '%s\n' "$*" >&2; exit 1; }
note() { printf '%s\n' "$*"; }

[[ $EUID -eq 0 ]] || die '请使用 root 或 sudo 执行'
command -v curl >/dev/null 2>&1 || die '缺少 curl，请先安装 curl 后重试'

TMP_DIR="$(mktemp -d)"
trap 'rm -rf -- "$TMP_DIR"' EXIT
SRC_DIR="$TMP_DIR/src"
mkdir -p "$SRC_DIR"

# ---------------------------------------------------------------------------
# 1. 下载源码（默认优先直连 GitHub 归档；失败后直连 raw 逐文件，再尝试 jsDelivr）
# ---------------------------------------------------------------------------
CUSTOM_CDN_BASE="${STARLOFT_CDN_BASE:-}"
if [[ -n "$CUSTOM_CDN_BASE" ]]; then
    CDN_BASES=("${CUSTOM_CDN_BASE%/}")
else
    CDN_BASES=(
        "https://raw.githubusercontent.com/${REPO}/${REF}"
        "https://cdn.jsdelivr.net/gh/${REPO}@${REF}"
        "https://fastly.jsdelivr.net/gh/${REPO}@${REF}"
        "https://gcore.jsdelivr.net/gh/${REPO}@${REF}"
    )
fi

downloaded=0
if [[ -z "$CUSTOM_CDN_BASE" ]]; then
    note "下载源码: GitHub 归档 https://codeload.github.com/${REPO}/tar.gz/${REF}"
    if curl -fsSL --connect-timeout 15 --max-time 600 --retry 2 --retry-delay 2 -o "$TMP_DIR/repo.tar.gz" \
        "https://codeload.github.com/${REPO}/tar.gz/${REF}" \
        && tar -xzf "$TMP_DIR/repo.tar.gz" -C "$SRC_DIR" --strip-components=1; then
        downloaded=1
    else
        note 'GitHub 归档下载失败，尝试逐文件下载'
    fi
fi

if [[ "$downloaded" != 1 ]]; then
    for base in "${CDN_BASES[@]}"; do
        note "下载源码: $base"
        ok=1
        for f in "${FILES[@]}"; do
            mkdir -p "$SRC_DIR/$(dirname -- "$f")"
            if ! curl -fsSL --connect-timeout 15 --max-time 120 --retry 2 --retry-delay 2 -o "$SRC_DIR/$f" "$base/$f"; then
                ok=0
                break
            fi
        done
        if [[ "$ok" == 1 ]]; then
            downloaded=1
            break
        fi
        note '该下载源不可用，尝试下一个'
    done
fi

if [[ "$downloaded" != 1 && -n "$CUSTOM_CDN_BASE" ]]; then
    note '自定义下载源不可用，尝试 GitHub 源码归档...'
    if curl -fsSL --connect-timeout 15 --max-time 600 -o "$TMP_DIR/repo.tar.gz" \
        "https://codeload.github.com/${REPO}/tar.gz/${REF}" \
        && tar -xzf "$TMP_DIR/repo.tar.gz" -C "$SRC_DIR" --strip-components=1; then
        downloaded=1
    fi
fi
[[ "$downloaded" == 1 ]] || die '源码下载失败，请检查网络后重试'

mkdir -p "$WORK_DIR"
cp -a "$SRC_DIR/." "$WORK_DIR/"
note "源码已就绪: $WORK_DIR"

# ---------------------------------------------------------------------------
# 2. 确保 Go >= 1.26（go.mod 要求 1.26.0）
# ---------------------------------------------------------------------------
go_version_ok() {
    command -v go >/dev/null 2>&1 || return 1
    local raw v
    raw="$(go version 2>/dev/null)" || return 1
    v="$(awk '{print $3}' <<<"$raw")"
    v="${v#go}"
    [[ "$v" =~ ^[0-9]+\.[0-9]+(\.[0-9]+)? ]] || return 1
    [[ "$(printf '%s\n%s\n' "1.26.0" "$v" | sort -V | head -n 1)" == "1.26.0" ]]
}

install_go() {
    note "未检测到 Go 1.26+，安装官方 Go ${GO_VERSION}..."
    [[ "$(uname -m)" == "x86_64" ]] || die "只支持 x86_64 架构，当前: $(uname -m)"
    local tarball="$TMP_DIR/go.tar.gz" url ok=0
    for url in \
        "https://dl.google.com/go/go${GO_VERSION}.linux-amd64.tar.gz" \
        "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" \
        "https://golang.google.cn/dl/go${GO_VERSION}.linux-amd64.tar.gz" \
        "https://mirrors.aliyun.com/golang/go${GO_VERSION}.linux-amd64.tar.gz"; do
        if curl -fL --connect-timeout 15 --max-time 600 --retry 2 --retry-delay 2 -o "$tarball" "$url"; then
            ok=1
            break
        fi
        note "下载失败，换下一个地址: $url"
    done
    [[ "$ok" == 1 ]] || die 'Go 下载失败，请检查网络'
    if [[ "$GO_VERSION" == "1.26.0" ]]; then
        printf '%s  %s\n' "$GO_SHA256" "$tarball" | sha256sum -c - || die 'Go 安装包 SHA256 校验失败'
    fi
    rm -rf /usr/local/go
    tar -C /usr/local -xzf "$tarball"
    ln -sf /usr/local/go/bin/go /usr/local/bin/go
    ln -sf /usr/local/go/bin/gofmt /usr/local/bin/gofmt
    rm -f "$tarball"
    export PATH="/usr/local/go/bin:$PATH"
    note "Go 已安装: $(go version)"
}

if ! go_version_ok; then
    install_go
fi
note "使用 $(go version)"

# ---------------------------------------------------------------------------
# 3. 编译
# ---------------------------------------------------------------------------
note "编译被控端（GOPROXY=${GOPROXY_VALUE}）..."
cd "$WORK_DIR"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOTOOLCHAIN=local \
    GOPROXY="$GOPROXY_VALUE" GOSUMDB="$GOSUMDB_VALUE" \
    go build -trimpath -ldflags="-s -w -X github.com/starloft/starloft-server-agent/internal/buildinfo.Version=${KVM_VERSION}" \
    -o starloft-server-agent ./cmd/starloft-server-agent
chmod +x "$WORK_DIR/scripts/"*.sh
note '编译完成，进入安装程序'

# ---------------------------------------------------------------------------
# 4. 运行交互式安装器。curl | bash 时 stdin 是脚本本身，交互输入改从终端读取。
# ---------------------------------------------------------------------------
if [[ -t 0 ]]; then
    exec bash "$WORK_DIR/scripts/install.sh" "$@"
elif [[ -r /dev/tty ]]; then
    exec bash "$WORK_DIR/scripts/install.sh" "$@" < /dev/tty
else
    exec bash "$WORK_DIR/scripts/install.sh" "$@"
fi
