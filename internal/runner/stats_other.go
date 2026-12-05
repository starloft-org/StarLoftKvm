//go:build !linux

package runner

import (
	"time"

	"github.com/starloft/starloft-server-agent/internal/protocol"
)

// HostStats 仅供本地编译测试；被控端只能部署在 Linux KVM 宿主机。
func (r *Runner) HostStats() protocol.Heartbeat {
	return protocol.Heartbeat{Timestamp: time.Now().Unix(), Instances: []protocol.InstanceState{}}
}
