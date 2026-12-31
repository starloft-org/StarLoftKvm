package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/starloft/starloft-server-agent/internal/protocol"
)

func deleteCmd(cmdID, instance string) protocol.Command {
	return protocol.Command{CmdID: cmdID, Action: "delete", Instance: instance}
}

// 02：没有本地元数据的同名外部域必须保留，并拒绝删除。
func TestDeleteRefusesForeignDomain(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	dir, _ := r.instanceDir("srv-ext")
	_ = os.MkdirAll(dir, 0700)
	disk := filepath.Join(dir, instanceDiskName)
	if err := os.WriteFile(disk, []byte("EXTERNAL"), 0600); err != nil {
		t.Fatal(err)
	}
	f.addDomain("srv-ext", "external-uuid", true, disk)

	result := r.Execute(context.Background(), deleteCmd("cmd-del-01", "srv-ext"))
	if result.OK || !strings.Contains(result.Error, "不属于本 Agent") {
		t.Fatalf("外部同名域应拒绝删除: %+v", result)
	}
	if _, ok := f.domain("srv-ext"); !ok {
		t.Fatal("外部域必须保留")
	}
	if body, err := os.ReadFile(disk); err != nil || string(body) != "EXTERNAL" {
		t.Fatalf("外部磁盘必须保留: %v", err)
	}
}

// 02：没有元数据且域、目录都不存在时，删除是幂等成功（便于主控回收）。
func TestDeleteAbsentInstanceIsIdempotent(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)

	result := r.Execute(context.Background(), deleteCmd("cmd-del-02", "srv-absent"))
	if !result.OK {
		t.Fatalf("域与目录都不存在时应幂等成功: %+v", result)
	}
	data, ok := result.Data.(map[string]interface{})
	if !ok || data["state"] != "absent" {
		t.Fatalf("应返回 absent 状态: %#v", result.Data)
	}
}

// 02：停机失败时保留磁盘、元数据与 IP。
func TestDeleteKeepsDataWhenDestroyFails(t *testing.T) {
	f := newFakeHost()
	f.destroyErr = errors.New("destroy 失败")
	r, _ := newFakeRunner(t, f, nil)
	managedInstance(t, r, f, "srv-30", true)

	result := r.Execute(context.Background(), deleteCmd("cmd-del-03", "srv-30"))
	if result.OK || !strings.Contains(result.Error, "停止虚拟机失败") {
		t.Fatalf("停机失败应拒绝删除: %+v", result)
	}
	dir, _ := r.instanceDir("srv-30")
	if _, err := os.Stat(filepath.Join(dir, instanceDiskName)); err != nil {
		t.Fatalf("停机失败必须保留磁盘: %v", err)
	}
	if _, err := r.metadata.Record("srv-30"); err != nil {
		t.Fatalf("停机失败必须保留元数据: %v", err)
	}
	if f.called("virsh undefine") != 0 {
		t.Fatal("未确认停机前不能删除域定义")
	}
	if _, ok := f.domain("srv-30"); !ok {
		t.Fatal("域必须保留")
	}
}

// 02：确认停机后删除域定义、磁盘与元数据。
func TestDeleteStopsThenRemoves(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	managedInstance(t, r, f, "srv-31", true)

	result := r.Execute(context.Background(), deleteCmd("cmd-del-04", "srv-31"))
	if !result.OK {
		t.Fatalf("删除应成功: %+v", result)
	}
	if f.called("virsh destroy") != 1 || f.called("virsh undefine") != 1 {
		t.Fatalf("应先停机再删除定义: destroy=%d undefine=%d", f.called("virsh destroy"), f.called("virsh undefine"))
	}
	dir, _ := r.instanceDir("srv-31")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("磁盘目录应被删除: %v", err)
	}
	if _, err := r.metadata.Record("srv-31"); err == nil {
		t.Fatal("元数据应被删除")
	}
	if _, ok := f.domain("srv-31"); ok {
		t.Fatal("域定义应被删除")
	}
}

// 02：已停机的域不需要 destroy，直接删除定义与磁盘。
func TestDeleteStoppedDomainWithoutDestroy(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	managedInstance(t, r, f, "srv-32", false)

	result := r.Execute(context.Background(), deleteCmd("cmd-del-05", "srv-32"))
	if !result.OK {
		t.Fatalf("删除应成功: %+v", result)
	}
	if f.called("virsh destroy") != 0 {
		t.Fatal("已停机的域不应再执行 destroy")
	}
	if f.called("virsh undefine") != 1 {
		t.Fatal("应删除域定义")
	}
}

// 02：域 UUID 与本地记录不一致时判定为外部域，保留数据与 IP。
func TestDeleteRefusesUuidMismatch(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	rec := managedInstance(t, r, f, "srv-33", true)
	f.addDomain("srv-33", "另一个-uuid", true, filepath.Join(rec.DiskPath, instanceDiskName))

	result := r.Execute(context.Background(), deleteCmd("cmd-del-06", "srv-33"))
	if result.OK || !strings.Contains(result.Error, "UUID") {
		t.Fatalf("UUID 不一致应拒绝删除: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(rec.DiskPath, instanceDiskName)); err != nil {
		t.Fatalf("必须保留磁盘: %v", err)
	}
	if f.called("virsh destroy") != 0 {
		t.Fatal("未核对归属前不能停机")
	}
}

// 02：域磁盘不在实例目录内时判定为外部域。
func TestDeleteRefusesForeignDisk(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	rec := managedInstance(t, r, f, "srv-34", true)
	f.addDomain("srv-34", rec.DomainUUID, true, "/srv/other/system.qcow2")

	result := r.Execute(context.Background(), deleteCmd("cmd-del-07", "srv-34"))
	if result.OK || !strings.Contains(result.Error, "实例目录") {
		t.Fatalf("域磁盘越界应拒绝删除: %+v", result)
	}
	if f.called("virsh destroy") != 0 {
		t.Fatal("未核对归属前不能停机")
	}
}

// 02：查询超时需要保留数据与 IP，由主控重试。
func TestDeleteQueryFailureKeepsData(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	rec := managedInstance(t, r, f, "srv-35", true)
	f.stateFault = func(n int, instance string) error { return errors.New("libvirt 查询超时") }

	result := r.Execute(context.Background(), deleteCmd("cmd-del-08", "srv-35"))
	if result.OK || !strings.Contains(result.Error, "查询虚拟机") {
		t.Fatalf("查询失败应返回错误: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(rec.DiskPath, instanceDiskName)); err != nil {
		t.Fatalf("必须保留磁盘: %v", err)
	}
	if f.called("virsh destroy") != 0 || f.called("virsh undefine") != 0 {
		t.Fatal("查询失败时不能改动域")
	}
}

// 02：元数据存在但域已被外部删除（孤儿）时，清理归属明确的目录与元数据。
func TestDeleteManagedOrphanRemovesOwnData(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	rec := managedInstance(t, r, f, "srv-36", true)
	f.mu.Lock()
	delete(f.domains, "srv-36")
	f.mu.Unlock()

	result := r.Execute(context.Background(), deleteCmd("cmd-del-09", "srv-36"))
	if !result.OK {
		t.Fatalf("孤儿实例应可清理: %+v", result)
	}
	if _, err := os.Stat(rec.DiskPath); !os.IsNotExist(err) {
		t.Fatalf("孤儿目录应被清理: %v", err)
	}
}

// 02：等待停机超时（域仍未停机）时保留数据与元数据，且不删除域定义。
func TestDeleteWaitStopTimeoutKeepsData(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	rec := managedInstance(t, r, f, "srv-37", true)
	// destroy 不改变状态，模拟“取消持久定义但域仍在运行”。
	f.mu.Lock()
	f.destroyKeepsRunning = true
	f.mu.Unlock()
	old := stopPollInterval
	stopPollInterval = 10 * time.Millisecond
	defer func() { stopPollInterval = old }()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	result := r.Execute(ctx, deleteCmd("cmd-del-10", "srv-37"))
	if result.OK {
		t.Fatalf("未确认停机不应返回成功: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(rec.DiskPath, instanceDiskName)); err != nil {
		t.Fatalf("必须保留磁盘: %v", err)
	}
	if _, err := r.metadata.Record("srv-37"); err != nil {
		t.Fatalf("必须保留元数据: %v", err)
	}
}
