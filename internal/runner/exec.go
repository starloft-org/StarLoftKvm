package runner

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

func run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if len(msg) > 1500 {
			msg = msg[:1500]
		}
		if ctx.Err() != nil {
			return "", fmt.Errorf("%s 执行超时: %w", name, ctx.Err())
		}
		return "", fmt.Errorf("%s 执行失败: %s: %w", name, msg, err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// runHost 执行宿主机命令。Runner.exec 为空时使用默认实现，测试可注入模拟命令。
func (r *Runner) runHost(ctx context.Context, name string, args ...string) (string, error) {
	if r.exec != nil {
		return r.exec(ctx, name, args...)
	}
	return run(ctx, name, args...)
}

func commandContext(seconds int) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), time.Duration(seconds)*time.Second)
}

// withTimeout 在父上下文的基础上加一段超时；父上下文更早结束时不延长其期限。
func withTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		return commandContext(int(d / time.Second))
	}
	if deadline, ok := parent.Deadline(); ok && time.Until(deadline) <= d {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, d)
}

// remaining 返回上下文剩余时间；没有期限时返回 fallback。
func remaining(ctx context.Context, fallback time.Duration) time.Duration {
	if ctx == nil {
		return fallback
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return fallback
	}
	left := time.Until(deadline)
	if left < 0 {
		return 0
	}
	if left < fallback {
		return left
	}
	return fallback
}

// isNotFoundError 判断 libvirt 报“域不存在”。中英文输出都匹配，避免误判其他错误。
func isNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "domain not found") || strings.Contains(msg, "找不到") ||
		strings.Contains(msg, "no domain with matching name") || strings.Contains(msg, "failed to get domain")
}

// isAlreadyActiveError 判断 virsh start 报“域已在运行”，用于兼容 virt-install 已启动的域。
func isAlreadyActiveError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already active") || strings.Contains(msg, "already running") ||
		strings.Contains(msg, "已在运行") || strings.Contains(msg, "正在运行")
}
