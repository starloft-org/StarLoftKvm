package runner

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// arping 冲突检测依赖 iputils-arping 的 `-D`（重复地址检测）语义：
// 退出码 0 表示没有收到应答（地址空闲），1 表示收到应答（地址已被占用），
// 2 及以上、被信号终止或超时都属于工具错误，不能当作“地址空闲”放行。
const arpingReplyFoundCode = 1

// arpingConclusion 把 arping 退出码映射为检测结论。conflict=true 表示地址已被占用；
// error 非空表示工具本身出错，调用方应单独报告而不是判定冲突或空闲。
func arpingConclusion(code int) (conflict bool, err error) {
	switch code {
	case 0:
		return false, nil
	case arpingReplyFoundCode:
		return true, nil
	default:
		return false, fmt.Errorf("arping 退出码 %d 不是 iputils-arping 的检测结果", code)
	}
}

// arpingVersionSupported 判断 `arping -V` 输出是否来自 iputils-arping。
// 其他实现（如 Debian 的 arping 包）没有 `-D` 语义，必须拒绝而不是误判冲突。
func arpingVersionSupported(output string) bool {
	return strings.Contains(strings.ToLower(output), "iputils")
}

// CheckArpingBinary 是启动预检：安装的 arping 必须是 iputils 实现，否则 IP 冲突检测
// 会按错误语义执行（空闲地址被判冲突或反之）。
func CheckArpingBinary() error {
	out, err := exec.Command("arping", "-V").CombinedOutput()
	if err != nil {
		return fmt.Errorf("arping 能力自检失败（需 iputils-arping 并支持 -V）: %w", err)
	}
	if !arpingVersionSupported(string(out)) {
		return errors.New("arping 不是 iputils-arping（缺少 -D 重复地址检测语义），请安装 iputils-arping")
	}
	return nil
}

// ensureArping 在进程内做一次 arping 能力自检，结果缓存避免每台实例都探测。
func (r *Runner) ensureArping(ctx context.Context) error {
	r.arpingMu.Lock()
	defer r.arpingMu.Unlock()
	if r.arpingChecked {
		return r.arpingErr
	}
	checkCtx, cancel := withTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := r.runHost(checkCtx, "arping", "-V")
	if err != nil {
		r.arpingErr = fmt.Errorf("arping 能力自检失败（需安装 iputils-arping 并提供 -V）: %w", err)
	} else if !arpingVersionSupported(out) {
		r.arpingErr = errors.New("arping 不是 iputils-arping（缺少 -D 重复地址检测语义），请安装 iputils-arping")
	}
	r.arpingChecked = true
	return r.arpingErr
}

// checkIPAvailable 用 iputils arping 的 -D 模式检查实例 IP 是否已被占用。
// 只有“确认没有应答”才放行；收到应答拒绝创建；工具错误单独报告，由主控决定是否重试或跳过检测。
func (r *Runner) checkIPAvailable(ctx context.Context, ip string) error {
	if err := r.ensureArping(ctx); err != nil {
		return err
	}
	checkCtx, cancel := withTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := r.runHost(checkCtx, "arping", "-D", "-q", "-c", "3", "-w", "5", "-I", r.cfg.Bridge, ip)
	if checkCtx.Err() != nil {
		return fmt.Errorf("IP 冲突检测超时（宿主网桥 %s 无 ARP 响应），可稍后重试或由主控显式传 skip_ip_check=true", r.cfg.Bridge)
	}
	if err == nil {
		return nil
	}
	code := exitCodeOf(err)
	conflict, conclusionErr := arpingConclusion(code)
	if conclusionErr != nil {
		return fmt.Errorf("IP 冲突检测工具错误（需 iputils-arping，参数 -D -I）: %v", err)
	}
	if conflict {
		return fmt.Errorf("实例 IP %s 在公网网桥上已有应答，拒绝创建", ip)
	}
	return nil
}

// exitCodeOf 取命令的退出码；不是带退出码的错误（信号、启动失败等）返回 -1。
func exitCodeOf(err error) int {
	var coder interface{ ExitCode() int }
	if errors.As(err, &coder) {
		return coder.ExitCode()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}
