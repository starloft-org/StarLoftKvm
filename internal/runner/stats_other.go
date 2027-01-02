//go:build !linux

package runner

import (
	"time"

	"github.com/starloft/starloft-server-agent/internal/protocol"
)

// HostStats 仅供本地编译测试；被控端只能部署在 Linux KVM 宿主机。
func (r *Runner) HostStats() protocol.Heartbeat {
	return protocol.Heartbeat{Timestamp: time.Now().Unix()}
}

// CollectHostUsage 仅供非 Linux 本地编译；真实宿主机不运行此实现。
func (r *Runner) CollectHostUsage() protocol.HostUsage {
	return r.collectHostUsage(false)
}

func (r *Runner) collectHostUsage(prime bool) protocol.HostUsage {
	return protocol.HostUsage{}
}
