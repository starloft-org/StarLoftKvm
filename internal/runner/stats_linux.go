//go:build linux

package runner

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/starloft/starloft-server-agent/internal/protocol"
)

// HostStats 只采集宿主机指标，不查询实例状态：实例状态由 InstanceStates 并发采集，
// 慢查询不会阻塞心跳上报。
func (r *Runner) HostStats() protocol.Heartbeat {
	var memTotal, memAvailable int64
	if body, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(body), "\n") {
			var value int64
			if _, err := fmt.Sscanf(line, "MemTotal: %d kB", &value); err == nil {
				memTotal = value / 1024
			}
			if _, err := fmt.Sscanf(line, "MemAvailable: %d kB", &value); err == nil {
				memAvailable = value / 1024
			}
		}
	}
	var diskTotal, diskAvailable uint64
	var stat syscall.Statfs_t
	if syscall.Statfs(r.cfg.DiskDir, &stat) == nil {
		diskTotal = stat.Blocks * uint64(stat.Bsize)
		diskAvailable = stat.Bavail * uint64(stat.Bsize)
	}
	return protocol.Heartbeat{
		Timestamp: time.Now().Unix(), CPUUsage: cpuUsage(), MemTotalMB: memTotal, MemUsedMB: memTotal - memAvailable,
		DiskTotalGB: int64(diskTotal / 1024 / 1024 / 1024), DiskUsedGB: int64((diskTotal - diskAvailable) / 1024 / 1024 / 1024),
	}
}

func cpuUsage() float64 {
	read := func() (uint64, uint64, error) {
		body, err := os.ReadFile("/proc/stat")
		if err != nil {
			return 0, 0, err
		}
		var user, nice, system, idle, iowait, irq, softirq, steal uint64
		if _, err := fmt.Sscanf(strings.SplitN(string(body), "\n", 2)[0], "cpu %d %d %d %d %d %d %d %d", &user, &nice, &system, &idle, &iowait, &irq, &softirq, &steal); err != nil {
			return 0, 0, err
		}
		return user + nice + system + idle + iowait + irq + softirq + steal, idle + iowait, nil
	}
	total1, idle1, err := read()
	if err != nil {
		return 0
	}
	time.Sleep(200 * time.Millisecond)
	total2, idle2, err := read()
	if err != nil || total2 <= total1 || idle2 < idle1 {
		return 0
	}
	usage := float64(total2-total1-idle2+idle1) / float64(total2-total1) * 100
	if usage < 0 || usage > 100 {
		return 0
	}
	return usage
}
