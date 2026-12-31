package runner

import (
	"context"
	"testing"
	"time"

	"github.com/starloft/starloft-server-agent/internal/protocol"
)

// 19：宿主机指标采集不能查询实例状态，避免慢查询阻塞心跳。
func TestHostStatsDoesNotQueryInstances(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	managedInstance(t, r, f, "srv-60", true)
	managedInstance(t, r, f, "srv-61", true)

	r.HostStats()
	if got := f.called("virsh"); got != 0 {
		t.Fatalf("宿主机指标采集不应调用 virsh，实际 %d 次", got)
	}
}

// 19：实例状态并发采集，多台慢查询不串行累加。
func TestInstanceStatesCollectedConcurrently(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	for _, instance := range []string{"srv-62", "srv-63", "srv-64", "srv-65"} {
		managedInstance(t, r, f, instance, true)
	}
	f.stateDelay = 40 * time.Millisecond

	started := time.Now()
	states := r.InstanceStates(context.Background())
	elapsed := time.Since(started)
	if len(states) != 4 {
		t.Fatalf("应采集到 4 台实例状态，实际 %d", len(states))
	}
	f.mu.Lock()
	maxParallel := f.maxParallel
	f.mu.Unlock()
	if maxParallel < 2 {
		t.Fatalf("实例状态应并发采集，峰值并发 %d", maxParallel)
	}
	// 串行需要 4*40ms，并发采集应明显低于该值。
	if elapsed >= 160*time.Millisecond {
		t.Fatalf("实例状态应并发采集，实际耗时 %v", elapsed)
	}
	for _, state := range states {
		if state.State != "running" {
			t.Fatalf("状态应来自模拟域: %+v", state)
		}
	}
}

// 19：单台状态查询超时不会拖住整批采集，慢查询被丢弃。
func TestInstanceStatesPerInstanceTimeout(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	managedInstance(t, r, f, "srv-66", true)
	f.stateDelay = 5 * time.Second

	old := instanceStateTimeout
	instanceStateTimeout = 50 * time.Millisecond
	defer func() { instanceStateTimeout = old }()

	started := time.Now()
	states := r.InstanceStates(context.Background())
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("单台查询超时后应尽快返回，实际耗时 %v", elapsed)
	}
	if len(states) != 0 {
		t.Fatalf("超时实例不应上报状态: %+v", states)
	}
}

// 19：关机等待取 min(配置值, 指令剩余时间)。
func TestStopWaitRespectsCommandDeadline(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	r.cfg.StopTimeoutSeconds = 3600
	managedInstance(t, r, f, "srv-67", true)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	started := time.Now()
	result := r.Execute(ctx, protocolStop("cmd-stop-wait", "srv-67"))
	elapsed := time.Since(started)
	if result.OK {
		t.Fatalf("关机未完成时不应返回成功: %+v", result)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("关机等待应受指令剩余时间限制，实际耗时 %v", elapsed)
	}
}

func protocolStop(cmdID, instance string) protocol.Command {
	return protocol.Command{CmdID: cmdID, Action: "stop", Instance: instance}
}
