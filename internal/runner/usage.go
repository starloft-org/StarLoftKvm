package runner

import (
	"context"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/starloft/starloft-server-agent/internal/protocol"
)

// instanceUsageTimeout 是单台实例用量查询的超时上限，测试可调小。
var instanceUsageTimeout = 10 * time.Second

// usageCounters 是用于计算区间速率的累计计数快照。
type usageCounters struct {
	at             time.Time
	cpuTimeNs      uint64
	diskReadBytes  uint64
	diskWriteBytes uint64
	diskReadOps    uint64
	diskWriteOps   uint64
	netRxBytes     uint64
	netTxBytes     uint64
}

func usageRound(value float64) float64 {
	if value <= 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0
	}
	return math.Round(value*100) / 100
}

func usageDelta(current, previous uint64) float64 {
	if current <= previous {
		return 0
	}
	return float64(current - previous)
}

// computeUsage 由上一轮累计计数与本轮快照计算 CPU 使用率及磁盘/网络区间速率。
// CPU 使用率以实例分配的 vCPU 为 100%；vcpus<=0 时按 1 核计算。首轮没有历史计数，速率与 CPU 为 0。
func computeUsage(prev *usageCounters, cur usageCounters, vcpus int) protocol.UsageMetrics {
	out := protocol.UsageMetrics{
		DiskReadBytes:  int64(cur.diskReadBytes),
		DiskWriteBytes: int64(cur.diskWriteBytes),
		DiskReadOps:    int64(cur.diskReadOps),
		DiskWriteOps:   int64(cur.diskWriteOps),
		NetRxBytes:     int64(cur.netRxBytes),
		NetTxBytes:     int64(cur.netTxBytes),
	}
	if prev == nil || !cur.at.After(prev.at) {
		return out
	}
	elapsed := cur.at.Sub(prev.at).Seconds()
	if elapsed <= 0 {
		return out
	}
	if cur.cpuTimeNs > prev.cpuTimeNs && vcpus > 0 {
		cores := float64(vcpus)
		cpu := usageDelta(cur.cpuTimeNs, prev.cpuTimeNs) / (elapsed * cores * 1e9) * 100
		if cpu > 100 {
			cpu = 100
		}
		out.CPUUsage = usageRound(cpu)
	}
	out.DiskReadBps = usageRound(usageDelta(cur.diskReadBytes, prev.diskReadBytes) / elapsed)
	out.DiskWriteBps = usageRound(usageDelta(cur.diskWriteBytes, prev.diskWriteBytes) / elapsed)
	out.DiskReadIops = usageRound(usageDelta(cur.diskReadOps, prev.diskReadOps) / elapsed)
	out.DiskWriteIops = usageRound(usageDelta(cur.diskWriteOps, prev.diskWriteOps) / elapsed)
	out.NetRxBps = usageRound(usageDelta(cur.netRxBytes, prev.netRxBytes) / elapsed)
	out.NetTxBps = usageRound(usageDelta(cur.netTxBytes, prev.netTxBytes) / elapsed)
	return out
}

// domstatsValues 是 virsh domstats 输出中本轮用到的累计值。
type domstatsValues struct {
	CPUtimeNs        uint64
	BalloonCurrentKB uint64
	BalloonMaxKB     uint64
	BalloonRSSKB     uint64
	DiskReadBytes    uint64
	DiskWriteBytes   uint64
	DiskReadOps      uint64
	DiskWriteOps     uint64
	NetRxBytes       uint64
	NetTxBytes       uint64
}

// parseDomstats 解析 virsh domstats 的 key=value 输出，汇总全部磁盘与网卡。
func parseDomstats(output string) domstatsValues {
	var v domstatsValues
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		raw := strings.TrimSpace(line[eq+1:])
		value, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			continue
		}
		switch {
		case key == "cpu.time":
			v.CPUtimeNs = value
		case key == "balloon.current":
			v.BalloonCurrentKB = value
		case key == "balloon.maximum":
			v.BalloonMaxKB = value
		case key == "balloon.rss":
			v.BalloonRSSKB = value
		case strings.HasPrefix(key, "block.") && strings.HasSuffix(key, ".rd.bytes"):
			v.DiskReadBytes += value
		case strings.HasPrefix(key, "block.") && strings.HasSuffix(key, ".wr.bytes"):
			v.DiskWriteBytes += value
		case strings.HasPrefix(key, "block.") && strings.HasSuffix(key, ".rd.reqs"):
			v.DiskReadOps += value
		case strings.HasPrefix(key, "block.") && strings.HasSuffix(key, ".wr.reqs"):
			v.DiskWriteOps += value
		case strings.HasPrefix(key, "net.") && strings.HasSuffix(key, ".rx.bytes"):
			v.NetRxBytes += value
		case strings.HasPrefix(key, "net.") && strings.HasSuffix(key, ".tx.bytes"):
			v.NetTxBytes += value
		}
	}
	return v
}

func (r *Runner) collectInstanceUsage(ctx context.Context, rec InstanceRecord, prime bool) (protocol.InstanceUsage, bool) {
	itemCtx, cancel := withTimeout(ctx, instanceUsageTimeout)
	defer cancel()
	out, err := r.runHost(itemCtx, "virsh", "domstats", "--balloon", "--block", "--interface", "--cpu-total", rec.InstanceNo)
	if err != nil {
		r.logger.Printf("采集实例用量失败 instance=%s err=%v", rec.InstanceNo, err)
		return protocol.InstanceUsage{}, false
	}
	values := parseDomstats(out)
	at := time.Now()
	key := "instance:" + rec.InstanceNo
	r.usageMu.Lock()
	var prev *usageCounters
	if old, ok := r.usagePrev[key]; ok {
		copy := old
		prev = &copy
	}
	r.usageMu.Unlock()
	if prev == nil && prime {
		// 实时查看首次没有历史计数：用 500ms 间隔的两次 domstats 计算当前速率与 CPU。
		first := usageCounters{
			at: at, cpuTimeNs: values.CPUtimeNs,
			diskReadBytes: values.DiskReadBytes, diskWriteBytes: values.DiskWriteBytes,
			diskReadOps: values.DiskReadOps, diskWriteOps: values.DiskWriteOps,
			netRxBytes: values.NetRxBytes, netTxBytes: values.NetTxBytes,
		}
		select {
		case <-itemCtx.Done():
			return protocol.InstanceUsage{}, false
		case <-time.After(500 * time.Millisecond):
		}
		if second, secondErr := r.runHost(itemCtx, "virsh", "domstats", "--balloon", "--block", "--interface", "--cpu-total", rec.InstanceNo); secondErr == nil {
			values = parseDomstats(second)
			at = time.Now()
		}
		prev = &first
	}
	cur := usageCounters{
		at: at, cpuTimeNs: values.CPUtimeNs,
		diskReadBytes: values.DiskReadBytes, diskWriteBytes: values.DiskWriteBytes,
		diskReadOps: values.DiskReadOps, diskWriteOps: values.DiskWriteOps,
		netRxBytes: values.NetRxBytes, netTxBytes: values.NetTxBytes,
	}
	r.usageMu.Lock()
	metrics := computeUsage(prev, cur, rec.Params.VCPU)
	r.usagePrev[key] = cur
	r.usageMu.Unlock()

	metrics.MemTotalMB = rec.Params.MemMB
	if values.BalloonMaxKB > 0 {
		metrics.MemTotalMB = int64(values.BalloonMaxKB / 1024)
	}
	if values.BalloonRSSKB > 0 {
		metrics.MemUsedMB = int64(values.BalloonRSSKB / 1024)
	} else if values.BalloonCurrentKB > 0 {
		metrics.MemUsedMB = int64(values.BalloonCurrentKB / 1024)
	}
	return protocol.InstanceUsage{InstanceNo: rec.InstanceNo, UsageMetrics: metrics}, true
}

// CollectInstanceUsages 并发采集本 Agent 管理的全部实例用量；单台失败跳过，不影响其他实例。
func (r *Runner) CollectInstanceUsages(ctx context.Context) []protocol.InstanceUsage {
	records := r.metadata.Records()
	if len(records) == 0 {
		return []protocol.InstanceUsage{}
	}
	slots := make([]*protocol.InstanceUsage, len(records))
	sem := make(chan struct{}, instanceStateConcurrency)
	var wg sync.WaitGroup
	for i, rec := range records {
		wg.Add(1)
		go func(i int, rec InstanceRecord) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if item, ok := r.collectInstanceUsage(ctx, rec, false); ok {
				slots[i] = &item
			}
		}(i, rec)
	}
	wg.Wait()
	out := make([]protocol.InstanceUsage, 0, len(records))
	for _, item := range slots {
		if item != nil {
			out = append(out, *item)
		}
	}
	return out
}

// NextFiveMinuteDelay 返回距离下一个 5 分钟边界（0/5/10/…/55 分）的等待时长。
func NextFiveMinuteDelay(now time.Time) time.Duration {
	next := now.Truncate(5 * time.Minute).Add(5 * time.Minute)
	if delay := next.Sub(now); delay > 0 {
		return delay
	}
	return 5 * time.Minute
}

// parseProcDiskstats 汇总指定整盘设备的累计读写字节与次数；sectors 按 512 字节换算。
func parseProcDiskstats(content string, allowed map[string]bool) (readBytes, writeBytes, readOps, writeOps uint64) {
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}
		name := fields[2]
		if allowed != nil && !allowed[name] {
			continue
		}
		rdOps, err1 := strconv.ParseUint(fields[3], 10, 64)
		rdSectors, err2 := strconv.ParseUint(fields[5], 10, 64)
		wrOps, err3 := strconv.ParseUint(fields[7], 10, 64)
		wrSectors, err4 := strconv.ParseUint(fields[9], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
			continue
		}
		readOps += rdOps
		writeOps += wrOps
		readBytes += rdSectors * 512
		writeBytes += wrSectors * 512
	}
	return
}

func isHostNetworkInterface(name string) bool {
	if name == "" || name == "lo" {
		return false
	}
	for _, prefix := range []string{"docker", "veth", "virbr", "br", "bond", "tun", "tap", "dummy", "kube", "cni", "flannel", "calico", "wg", "tailscale"} {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	return true
}

// parseProcNetDev 汇总宿主机物理网卡的累计收发字节；排除回环与常见虚拟网卡，避免网桥/容器重复计数。
func parseProcNetDev(content string) (rxBytes, txBytes uint64) {
	for _, line := range strings.Split(content, "\n") {
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		name := strings.TrimSpace(line[:colon])
		if !isHostNetworkInterface(name) {
			continue
		}
		fields := strings.Fields(line[colon+1:])
		if len(fields) < 9 {
			continue
		}
		rx, err1 := strconv.ParseUint(fields[0], 10, 64)
		tx, err2 := strconv.ParseUint(fields[8], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		rxBytes += rx
		txBytes += tx
	}
	return
}
