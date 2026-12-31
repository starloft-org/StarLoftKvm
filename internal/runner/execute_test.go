package runner

import (
	"context"
	"io"
	"log"
	"os"
	"strings"
	"testing"

	"github.com/starloft/starloft-server-agent/internal/config"
	"github.com/starloft/starloft-server-agent/internal/protocol"
)

func newTestRunner(t *testing.T) *Runner {
	t.Helper()
	metadata, err := NewMetadata(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		DiskDir: t.TempDir(), ImageDir: t.TempDir(), MaxInstances: 10, Bridge: "br0",
		PublicIP: "192.0.2.10", CreateConcurrency: 1, HeartbeatSeconds: 15, StopTimeoutSeconds: 2,
	}
	r := New(cfg, metadata, log.New(io.Discard, "", 0))
	// 所有宿主机命令都用模拟实现，测试不会碰到真实 libvirt。
	r.exec = newFakeHost().exec
	return r
}

func TestSyncCommandWithoutInstance(t *testing.T) {
	r := newTestRunner(t)
	// sync 不带 instance，不能被 instance 格式校验拒绝。
	result := r.Execute(context.Background(), protocol.Command{CmdID: "cmd-sync", Action: "sync"})
	if !result.OK {
		t.Fatalf("sync 应成功，实际错误: %s", result.Error)
	}
	data, ok := result.Data.(map[string]interface{})
	if !ok || data["instances"] == nil {
		t.Fatalf("sync 应返回 instances: %+v", result.Data)
	}
}

func TestSyncRejectsInstance(t *testing.T) {
	r := newTestRunner(t)
	result := r.Execute(context.Background(), protocol.Command{CmdID: "cmd-sync-2", Action: "sync", Instance: "srv-01"})
	if result.OK {
		t.Fatal("带 instance 的 sync 应被拒绝")
	}
}

func TestMissingInstanceRejected(t *testing.T) {
	r := newTestRunner(t)
	result := r.Execute(context.Background(), protocol.Command{CmdID: "cmd-noinst", Action: "start"})
	if result.OK || !strings.Contains(result.Error, "缺少 instance") {
		t.Fatalf("缺少 instance 应被拒绝: %+v", result)
	}
}

func TestDeleteOrphanInstance(t *testing.T) {
	r := newTestRunner(t)
	// 元数据存在但域已被外部删除时，delete 仍应成功并清理目录，便于主控回收实例与 IP。
	// 命令全部走模拟实现，测试使用临时目录，不会动到宿主机上的真实实例。
	rec := managedInstance(t, r, nil, "srv-orphan", false)
	result := r.Execute(context.Background(), protocol.Command{CmdID: "cmd-del", Action: "delete", Instance: "srv-orphan"})
	if !result.OK {
		t.Fatalf("删除孤儿实例应成功: %s", result.Error)
	}
	if _, err := r.metadata.Record("srv-orphan"); err == nil {
		t.Fatal("孤儿实例元数据应被清理")
	}
	if _, err := os.Stat(rec.DiskPath); err == nil {
		t.Fatal("孤儿实例目录应被清理")
	}
}

func TestUnknownActionFailsAndIsPersisted(t *testing.T) {
	r := newTestRunner(t)
	if err := r.metadata.SaveInstance(params()); err != nil {
		t.Fatal(err)
	}
	result := r.Execute(context.Background(), protocol.Command{CmdID: "cmd-unknown", Action: "explode", Instance: "srv-01"})
	if result.OK {
		t.Fatal("未知操作应失败")
	}
	cached, ok := r.metadata.CachedResult("cmd-unknown")
	if !ok || !strings.Contains(string(cached), `"ok":false`) {
		t.Fatalf("失败回执也应持久化，供主控重试时去重: %s", cached)
	}
}

func TestCachedResultReplayed(t *testing.T) {
	r := newTestRunner(t)
	if err := r.metadata.SaveInstance(params()); err != nil {
		t.Fatal(err)
	}
	first := r.Execute(context.Background(), protocol.Command{CmdID: "cmd-replay", Action: "status", Instance: "srv-01"})
	// 第二次同一 cmd_id 应直接返回缓存，不再执行（status 不依赖 virsh 结果是否成功）。
	second := r.Execute(context.Background(), protocol.Command{CmdID: "cmd-replay", Action: "status", Instance: "srv-01"})
	if first.OK != second.OK || first.Error != second.Error {
		t.Fatalf("重复 cmd_id 应返回缓存结果: first=%+v second=%+v", first, second)
	}
}
