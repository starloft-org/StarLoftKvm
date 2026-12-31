package runner

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/starloft/starloft-server-agent/internal/protocol"
)

// 24：实例元数据删除后，同 cmd_id + 动作 + 实例的重放返回原结果且不重复执行。
func TestReceiptReplayAfterInstanceDeleted(t *testing.T) {
	f := newFakeHost()
	f.shutdownStops = true
	r, metadata := newFakeRunner(t, f, nil)
	managedInstance(t, r, f, "srv-50", true)

	cmd := protocol.Command{CmdID: "cmd-stop-01", Action: "stop", Instance: "srv-50"}
	first := r.Execute(context.Background(), cmd)
	if !first.OK {
		t.Fatalf("stop 应成功: %+v", first)
	}
	if err := metadata.DeleteInstance("srv-50"); err != nil {
		t.Fatal(err)
	}
	shutdownCalls := f.called("virsh shutdown")

	second := r.Execute(context.Background(), cmd)
	if second.OK != first.OK || second.Error != first.Error {
		t.Fatalf("实例删除后重放应返回原结果: first=%+v second=%+v", first, second)
	}
	firstData, _ := json.Marshal(first.Data)
	secondData, _ := json.Marshal(second.Data)
	if string(firstData) != string(secondData) {
		t.Fatalf("重放结果数据应一致: %s != %s", firstData, secondData)
	}
	if got := f.called("virsh shutdown"); got != shutdownCalls {
		t.Fatalf("重放不应重复执行指令: shutdown 调用从 %d 变 %d", shutdownCalls, got)
	}
}

// 24：不同实例或不同动作复用同一 cmd_id 时不得返回别的指令结果。
func TestReceiptReplayRejectsDifferentIdentity(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	managedInstance(t, r, f, "srv-51", false)
	managedInstance(t, r, f, "srv-52", false)

	first := r.Execute(context.Background(), protocol.Command{CmdID: "cmd-identity", Action: "status", Instance: "srv-51"})
	if !first.OK {
		t.Fatalf("status 应成功: %+v", first)
	}
	other := r.Execute(context.Background(), protocol.Command{CmdID: "cmd-identity", Action: "status", Instance: "srv-52"})
	if other.OK {
		t.Fatalf("同一 cmd_id 不同实例不能被当作重放: %+v", other)
	}
	if !strings.Contains(other.Error, "cmd_id") {
		t.Fatalf("应提示 cmd_id 冲突: %s", other.Error)
	}
}

// 25：123/124/128 字符的合法指令号都能落盘，重启（新建 Metadata）后仍可重放。
func TestLongCmdIDReceiptsSurviveRestart(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	managedInstance(t, r, f, "srv-53", false)

	for _, length := range []int{123, 124, 128} {
		cmdID := "c" + strings.Repeat("a", length-1)
		result := r.Execute(context.Background(), protocol.Command{CmdID: cmdID, Action: "status", Instance: "srv-53"})
		if !result.OK {
			t.Fatalf("长度 %d 的指令号应被接受: %+v", length, result)
		}
		restarted, err := NewMetadata(r.metadata.dir)
		if err != nil {
			t.Fatal(err)
		}
		cached, ok := restarted.LookupReceipt(cmdID, "status", "srv-53")
		if !ok {
			t.Fatalf("长度 %d 的回执重启后应可重放", length)
		}
		var replayed protocol.CommandResult
		if err := json.Unmarshal(cached, &replayed); err != nil || replayed.CmdID != cmdID {
			t.Fatalf("长度 %d 的回执内容无效: %v", length, err)
		}
	}
	pending := r.PendingReceipts()
	if len(pending) != 3 {
		t.Fatalf("三条回执都应处于待确认状态，实际 %d", len(pending))
	}
}

// 25：超过入口上限的指令号仍被拒绝，且不产生回执文件。
func TestCmdIDOverLimitRejected(t *testing.T) {
	f := newFakeHost()
	r, metadata := newFakeRunner(t, f, nil)
	cmdID := "c" + strings.Repeat("a", 128)
	result := r.Execute(context.Background(), protocol.Command{CmdID: cmdID, Action: "status", Instance: "srv-54"})
	if result.OK || !strings.Contains(result.Error, "cmd_id 格式无效") {
		t.Fatalf("超长指令号应被拒绝: %+v", result)
	}
	if _, ok := metadata.CachedResult(cmdID); ok {
		t.Fatal("被拒绝的指令号不应产生回执")
	}
	if len(metadata.PendingReceipts()) != 0 {
		t.Fatal("被拒绝的指令号不应进入待补送队列")
	}
}

// 25：待确认回执在收到确认后不再补送，但内容保留供重放。
func TestAckReceiptStopsResendAndKeepsReplay(t *testing.T) {
	f := newFakeHost()
	r, metadata := newFakeRunner(t, f, nil)
	managedInstance(t, r, f, "srv-55", false)

	cmdID := "cmd-ack-01"
	if result := r.Execute(context.Background(), protocol.Command{CmdID: cmdID, Action: "status", Instance: "srv-55"}); !result.OK {
		t.Fatalf("status 应成功: %+v", result)
	}
	if len(metadata.PendingReceipts()) != 1 {
		t.Fatal("执行后应有一条待确认回执")
	}
	r.AckReceipt(cmdID)
	if len(r.PendingReceipts()) != 0 {
		t.Fatal("确认后不应再补送")
	}
	if _, ok := metadata.LookupReceipt(cmdID, "status", "srv-55"); !ok {
		t.Fatal("确认后回执内容应保留供重放")
	}
}

// 08：同一 cmd_id 并发到达时只执行一次，等待方得到同一结果。
func TestConcurrentSameCommandExecutesOnce(t *testing.T) {
	f := newFakeHost()
	f.stateDelay = 30 * time.Millisecond
	r, _ := newFakeRunner(t, f, nil)
	managedInstance(t, r, f, "srv-56", false)

	cmd := protocol.Command{CmdID: "cmd-inflight", Action: "status", Instance: "srv-56"}
	var wg sync.WaitGroup
	results := make([]protocol.CommandResult, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = r.Execute(context.Background(), cmd)
		}(i)
	}
	wg.Wait()
	if results[0].Error != results[1].Error || results[0].OK != results[1].OK {
		t.Fatalf("并发同一指令应返回同一结果: %+v %+v", results[0], results[1])
	}
	if f.called("virsh domstate") != 1 {
		t.Fatalf("指令只应执行一次，domstate 调用 %d 次", f.called("virsh domstate"))
	}
}
