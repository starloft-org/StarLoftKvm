package runner

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/starloft/starloft-server-agent/internal/protocol"
)

func TestParseDomstatsSumsAllDisksAndInterfaces(t *testing.T) {
	raw := `Domain: 'srv-1'
  state.state=1
  cpu.time=1000000000
  balloon.current=1048576
  balloon.maximum=2097152
  balloon.rss=786432
  block.0.name=vda
  block.0.rd.bytes=100
  block.0.wr.bytes=200
  block.0.rd.reqs=3
  block.0.wr.reqs=4
  block.1.name=vdb
  block.1.rd.bytes=300
  block.1.wr.bytes=400
  block.1.rd.reqs=5
  block.1.wr.reqs=6
  net.0.name=vnet0
  net.0.rx.bytes=1000
  net.0.tx.bytes=2000
  net.1.name=vnet1
  net.1.rx.bytes=3000
  net.1.tx.bytes=4000
`
	v := parseDomstats(raw)
	if v.CPUtimeNs != 1e9 || v.BalloonCurrentKB != 1048576 || v.BalloonMaxKB != 2097152 || v.BalloonRSSKB != 786432 {
		t.Fatalf("cpu/balloon parsed = %+v", v)
	}
	if v.DiskReadBytes != 400 || v.DiskWriteBytes != 600 || v.DiskReadOps != 8 || v.DiskWriteOps != 10 {
		t.Fatalf("disk sums = %+v", v)
	}
	if v.NetRxBytes != 4000 || v.NetTxBytes != 6000 {
		t.Fatalf("net sums = %+v", v)
	}
}

func TestComputeUsageRatesAndCPU(t *testing.T) {
	start := time.Unix(1000, 0)
	prev := usageCounters{
		at: start, cpuTimeNs: 1_000_000_000,
		diskReadBytes: 1000, diskWriteBytes: 2000, diskReadOps: 10, diskWriteOps: 20,
		netRxBytes: 5000, netTxBytes: 6000,
	}
	cur := usageCounters{
		at: start.Add(60 * time.Second), cpuTimeNs: 61_000_000_000,
		diskReadBytes: 1000 + 60*1024*1024, diskWriteBytes: 2000 + 30*1024*1024,
		diskReadOps: 10 + 600, diskWriteOps: 20 + 300,
		netRxBytes: 5000 + 12*1024*1024, netTxBytes: 6000 + 6*1024*1024,
	}
	got := computeUsage(&prev, cur, 2)
	if math.Abs(got.CPUUsage-50) > 0.01 {
		t.Fatalf("cpu = %v, want 50%% of 2 vCPU", got.CPUUsage)
	}
	if math.Abs(got.DiskReadBps-1024*1024) > 0.01 || math.Abs(got.DiskWriteBps-512*1024) > 0.01 {
		t.Fatalf("disk bps = %v/%v", got.DiskReadBps, got.DiskWriteBps)
	}
	if math.Abs(got.DiskReadIops-10) > 0.01 || math.Abs(got.DiskWriteIops-5) > 0.01 {
		t.Fatalf("disk iops = %v/%v", got.DiskReadIops, got.DiskWriteIops)
	}
	if math.Abs(got.NetRxBps-209715.2) > 0.01 || math.Abs(got.NetTxBps-104857.6) > 0.01 {
		t.Fatalf("net bps = %v/%v", got.NetRxBps, got.NetTxBps)
	}
	if got.DiskReadBytes != int64(cur.diskReadBytes) || got.NetTxBytes != int64(cur.netTxBytes) {
		t.Fatalf("cumulative counters = %+v", got)
	}
	// 首轮或计数回退时不能算出负速率。
	first := computeUsage(nil, cur, 2)
	if first.CPUUsage != 0 || first.DiskReadBps != 0 || first.NetRxBps != 0 {
		t.Fatalf("first sample rates must be zero: %+v", first)
	}
	reset := computeUsage(&cur, prev, 2)
	if reset.CPUUsage != 0 || reset.DiskReadBps != 0 || reset.NetRxBps != 0 {
		t.Fatalf("counter reset rates must be zero: %+v", reset)
	}
}

func TestParseProcDiskstatsAndNetDev(t *testing.T) {
	disk := `   8       0 sda 100 0 2048 0 200 0 4096 0 0 0 0
   8       1 sda1 90 0 1024 0 190 0 2048 0 0 0 0
   8      16 sdb 1 0 2 0 2 0 4 0 0 0 0
   7       0 loop0 9 0 99 0 9 0 99 0 0 0 0
`
	rb, wb, ro, wo := parseProcDiskstats(disk, map[string]bool{"sda": true, "sdb": true})
	if rb != (2048+2)*512 || wb != (4096+4)*512 || ro != 101 || wo != 202 {
		t.Fatalf("diskstats = %d/%d ops %d/%d", rb, wb, ro, wo)
	}
	netDev := `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 999999 1 0 0 0 0 0 0 999999 1 0 0 0 0 0 0
  eth0: 1000 1 0 0 0 0 0 0 2000 1 0 0 0 0 0 0
 docker0: 3000 1 0 0 0 0 0 0 4000 1 0 0 0 0 0 0
  veth1: 5000 1 0 0 0 0 0 0 6000 1 0 0 0 0 0 0
  br0: 7000 1 0 0 0 0 0 0 8000 1 0 0 0 0 0 0
  ens3: 10 1 0 0 0 0 0 0 20 1 0 0 0 0 0 0
`
	rx, tx := parseProcNetDev(netDev)
	if rx != 1010 || tx != 2020 {
		t.Fatalf("netdev = %d/%d, want only physical interfaces", rx, tx)
	}
}

func TestNextFiveMinuteDelay(t *testing.T) {
	base := time.Date(2027, 1, 2, 15, 20, 0, 0, time.Local)
	if got := NextFiveMinuteDelay(base.Add(2 * time.Minute)); got != 3*time.Minute {
		t.Fatalf("delay at :22 = %v, want 3m", got)
	}
	if got := NextFiveMinuteDelay(base); got != 5*time.Minute {
		t.Fatalf("delay at boundary = %v, want 5m", got)
	}
}

func TestCollectInstanceUsagesAndLocalStorageQuery(t *testing.T) {
	f := newFakeHost()
	r, metadata := newFakeRunner(t, f, nil)
	rec := managedInstance(t, r, f, "srv-u1", true)
	rec.Params.VCPU = 2
	rec.Params.MemMB = 2048
	if err := metadata.SaveRecord(rec); err != nil {
		t.Fatal(err)
	}
	f.domstats = map[string]string{"srv-u1": `Domain: 'srv-u1'
  cpu.time=1000000000
  balloon.current=1048576
  balloon.maximum=2097152
  balloon.rss=786432
  block.0.rd.bytes=100
  block.0.wr.bytes=200
  block.0.rd.reqs=3
  block.0.wr.reqs=4
  net.0.rx.bytes=1000
  net.0.tx.bytes=2000
`}
	items := r.CollectInstanceUsages(context.Background())
	if len(items) != 1 || items[0].InstanceNo != "srv-u1" {
		t.Fatalf("instance usages = %+v", items)
	}
	got := items[0]
	if got.MemUsedMB != 768 || got.MemTotalMB != 2048 {
		t.Fatalf("memory = %d/%d MB, want 768/2048", got.MemUsedMB, got.MemTotalMB)
	}
	if got.DiskReadBytes != 100 || got.NetTxBytes != 2000 {
		t.Fatalf("cumulative counters = %+v", got)
	}
	now := time.Date(2027, 1, 2, 15, 5, 0, 0, time.Local)
	if err := r.RecordUsage(context.Background(), now); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}
	// 非 5 分钟边界不采集，避免产生额外采样点。
	if err := r.RecordUsage(context.Background(), now.Add(time.Minute)); err != nil {
		t.Fatalf("RecordUsage off boundary: %v", err)
	}
	nextBoundary := now.Add(5 * time.Minute)
	if err := r.RecordUsage(context.Background(), nextBoundary); err != nil {
		t.Fatalf("RecordUsage next boundary: %v", err)
	}
	hostResult, err := r.QueryUsage(context.Background(), protocol.UsageQuery{Scope: "host", From: now.Add(-time.Hour).Unix(), To: now.Add(time.Hour).Unix()})
	if err != nil {
		t.Fatalf("QueryUsage host: %v", err)
	}
	if len(hostResult.Host) != 2 || hostResult.Host[0].Timestamp != now.Unix() || hostResult.Host[1].Timestamp != nextBoundary.Unix() {
		t.Fatalf("host usage query = %+v", hostResult.Host)
	}
	instResult, err := r.QueryUsage(context.Background(), protocol.UsageQuery{Scope: "instance", InstanceNo: "srv-u1", From: now.Add(-time.Hour).Unix(), To: now.Add(time.Hour).Unix()})
	if err != nil {
		t.Fatalf("QueryUsage instance: %v", err)
	}
	if len(instResult.Instances) != 2 || instResult.Instances[0].InstanceNo != "srv-u1" || instResult.Instances[1].Timestamp != nextBoundary.Unix() {
		t.Fatalf("instance usage query = %+v", instResult.Instances)
	}
	// 时间范围过滤生效。
	filtered, err := r.QueryUsage(context.Background(), protocol.UsageQuery{Scope: "instance", InstanceNo: "srv-u1", From: nextBoundary.Unix(), To: nextBoundary.Unix()})
	if err != nil || len(filtered.Instances) != 1 || filtered.Instances[0].Timestamp != nextBoundary.Unix() {
		t.Fatalf("filtered instance usage = %+v err=%v", filtered.Instances, err)
	}
	if _, err := r.QueryUsage(context.Background(), protocol.UsageQuery{Scope: "instance", InstanceNo: "srv-missing"}); err == nil {
		t.Fatal("missing instance usage query must be rejected")
	}
}

func TestLiveUsageQueryDoesNotWriteHistory(t *testing.T) {
	f := newFakeHost()
	r, metadata := newFakeRunner(t, f, nil)
	rec := managedInstance(t, r, f, "srv-live", true)
	rec.Params.VCPU = 2
	rec.Params.MemMB = 2048
	if err := metadata.SaveRecord(rec); err != nil {
		t.Fatal(err)
	}
	f.domstats = map[string]string{"srv-live": `Domain: 'srv-live'
  cpu.time=1000000000
  balloon.current=1048576
  balloon.maximum=2097152
  balloon.rss=524288
  block.0.rd.bytes=100
  block.0.wr.bytes=200
  net.0.rx.bytes=300
  net.0.tx.bytes=400
`}
	hostResult, err := r.QueryUsage(context.Background(), protocol.UsageQuery{Scope: "host", Live: true})
	if err != nil || len(hostResult.Host) != 1 || hostResult.Host[0].Timestamp == 0 {
		t.Fatalf("live host usage = %+v err=%v", hostResult, err)
	}
	instResult, err := r.QueryUsage(context.Background(), protocol.UsageQuery{Scope: "instance", InstanceNo: "srv-live", Live: true})
	if err != nil || len(instResult.Instances) != 1 || instResult.Instances[0].MemUsedMB != 512 {
		t.Fatalf("live instance usage = %+v err=%v", instResult, err)
	}
	if _, err := os.Stat(filepath.Join(r.usageRoot(), "host")); !os.IsNotExist(err) {
		t.Fatalf("live query must not create history files: %v", err)
	}
}
