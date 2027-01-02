package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/starloft/starloft-server-agent/internal/protocol"
)

func createCmd(t *testing.T, cmdID string, p CreateParams) protocol.Command {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return protocol.Command{CmdID: cmdID, Action: "create", Instance: p.InstanceNo, Params: raw}
}

// 01：同名目录已存在时停止建机，旧盘内容不被覆盖或删除。
func TestCreateRefusesExistingInstanceDir(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")
	dir, err := r.instanceDir("srv-01")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	oldDisk := filepath.Join(dir, instanceDiskName)
	if err := os.WriteFile(oldDisk, []byte("OLD-DISK"), 0600); err != nil {
		t.Fatal(err)
	}
	p := createParams("srv-01", "203.0.113.20", "52:54:00:12:34:56")

	result := r.Execute(context.Background(), createCmd(t, "cmd-create-01", p))
	if result.OK || !strings.Contains(result.Error, "实例目录") {
		t.Fatalf("同名目录存在时应拒绝建机: %+v", result)
	}
	if body, err := os.ReadFile(oldDisk); err != nil || string(body) != "OLD-DISK" {
		t.Fatalf("旧盘必须保持原样: %v %q", err, body)
	}
	if f.called("virsh destroy") != 0 || f.called("virsh undefine") != 0 {
		t.Fatal("拒绝建机时不能停机或删除既有域")
	}
	if f.called("virt-install") != 0 {
		t.Fatal("拒绝建机时不应定义新域")
	}
}

// 01：同名元数据已存在时停止建机。
func TestCreateRefusesExistingMetadata(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")
	managedInstance(t, r, f, "srv-01", false)

	result := r.Execute(context.Background(), createCmd(t, "cmd-create-02", createParams("srv-01", "203.0.113.20", "52:54:00:12:34:56")))
	if result.OK || !strings.Contains(result.Error, "本地元数据") {
		t.Fatalf("同名元数据存在时应拒绝建机: %+v", result)
	}
	if f.called("virt-install") != 0 {
		t.Fatal("拒绝建机时不应定义新域")
	}
}

// 01：同名外部域（无元数据）时停止建机，不操作该域。
func TestCreateRefusesForeignDomain(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")
	f.addDomain("srv-01", "foreign-uuid", true, "/srv/foreign/system.qcow2")

	result := r.Execute(context.Background(), createCmd(t, "cmd-create-03", createParams("srv-01", "203.0.113.20", "52:54:00:12:34:56")))
	if result.OK || !strings.Contains(result.Error, "外部域") {
		t.Fatalf("同名外部域应拒绝建机: %+v", result)
	}
	if f.called("virsh destroy") != 0 || f.called("virsh undefine") != 0 {
		t.Fatal("不能操作不属于本 Agent 的同名域")
	}
	if _, ok := f.domain("srv-01"); !ok {
		t.Fatal("外部域必须保留")
	}
}

// 01：母镜像检查失败时不创建实例目录，也不执行任何域操作。
func TestCreateImageCheckFailureLeavesNoTrace(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	p := createParams("srv-05", "203.0.113.25", "52:54:00:12:34:99")

	result := r.Execute(context.Background(), createCmd(t, "cmd-create-04", p))
	if result.OK || !strings.Contains(result.Error, "镜像不存在") {
		t.Fatalf("母镜像缺失应拒绝建机: %+v", result)
	}
	dir, _ := r.instanceDir(p.InstanceNo)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("母镜像检查失败时不应创建实例目录: %v", err)
	}
	if f.called("virsh") != 1 { // 只有建机前的同名域查询
		t.Fatalf("不应有额外 virsh 调用: %v", f.called("virsh"))
	}
	if _, err := r.metadata.Record(p.InstanceNo); err == nil {
		t.Fatal("失败建机不应写入元数据")
	}
}

// 01：创建差分盘失败时只清理本次独占的目录，不残留元数据。
func TestCreateDiffDiskFailureCleansOwnDir(t *testing.T) {
	f := newFakeHost()
	f.diskErr = errors.New("qemu-img create 失败")
	r, _ := newFakeRunner(t, f, nil)
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")
	p := createParams("srv-06", "203.0.113.26", "52:54:00:12:34:a1")

	result := r.Execute(context.Background(), createCmd(t, "cmd-create-05", p))
	if result.OK || !strings.Contains(result.Error, "创建系统盘") {
		t.Fatalf("差分盘创建失败应返回错误: %+v", result)
	}
	dir, _ := r.instanceDir(p.InstanceNo)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("回滚应清理本次创建的目录: %v", err)
	}
	if _, err := r.metadata.Record(p.InstanceNo); err == nil {
		t.Fatal("回滚后不应残留元数据")
	}
}

// 01：定义虚机失败时回滚本次目录并释放名额。
func TestCreateDefineFailureRollsBack(t *testing.T) {
	f := newFakeHost()
	f.defineErr = errors.New("virt-install 失败")
	r, _ := newFakeRunner(t, f, nil)
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")
	p := createParams("srv-07", "203.0.113.27", "52:54:00:12:34:a2")

	result := r.Execute(context.Background(), createCmd(t, "cmd-create-06", p))
	if result.OK || !strings.Contains(result.Error, "定义虚拟机") {
		t.Fatalf("定义失败应返回错误: %+v", result)
	}
	dir, _ := r.instanceDir(p.InstanceNo)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("回滚应清理本次创建的目录: %v", err)
	}
	// 名额应已释放：其它实例仍可建机。
	f.mu.Lock()
	f.defineErr = nil
	f.mu.Unlock()
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")
	next := createParams("srv-08", "203.0.113.28", "52:54:00:12:34:a3")
	if result := r.Execute(context.Background(), createCmd(t, "cmd-create-07", next)); !result.OK {
		t.Fatalf("回滚后名额应释放: %+v", result)
	}
}

// 06：virt-install --import 已启动域时不再执行 virsh start，也不回滚。
func TestCreateWithImportAlreadyRunningStartsOnce(t *testing.T) {
	f := newFakeHost()
	f.importStarts = true
	r, _ := newFakeRunner(t, f, nil)
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")
	p := createParams("srv-10", "203.0.113.30", "52:54:00:12:34:b1")

	result := r.Execute(context.Background(), createCmd(t, "cmd-create-10", p))
	if !result.OK {
		t.Fatalf("建机应成功: %+v", result)
	}
	if got := f.called("virsh start"); got != 0 {
		t.Fatalf("域已运行不应再启动，实际 start 调用 %d 次", got)
	}
	if f.called("virsh destroy") != 0 || f.called("virsh undefine") != 0 {
		t.Fatal("成功建机不应回滚")
	}
	dir, _ := r.instanceDir(p.InstanceNo)
	if _, err := os.Stat(filepath.Join(dir, instanceDiskName)); err != nil {
		t.Fatalf("系统盘必须保留: %v", err)
	}
	rec, err := r.metadata.Record(p.InstanceNo)
	if err != nil || rec.DomainUUID != "uuid-"+p.InstanceNo {
		t.Fatalf("域 UUID 应写入元数据: %+v %v", rec, err)
	}
}

// 06：virt-install 只定义未启动时启动一次，并保留系统盘。
func TestCreateWithDefinedNotStartedStartsOnce(t *testing.T) {
	f := newFakeHost()
	f.importStarts = false
	r, _ := newFakeRunner(t, f, nil)
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")
	p := createParams("srv-11", "203.0.113.31", "52:54:00:12:34:b2")

	result := r.Execute(context.Background(), createCmd(t, "cmd-create-11", p))
	if !result.OK {
		t.Fatalf("建机应成功: %+v", result)
	}
	if got := f.called("virsh start"); got != 1 {
		t.Fatalf("只应启动一次，实际 %d 次", got)
	}
	if f.called("virsh destroy") != 0 {
		t.Fatal("启动成功不应回滚")
	}
	if domain, ok := f.domain(p.InstanceNo); !ok || !domain.running {
		t.Fatal("建机完成后域应处于运行状态")
	}
}

// 06：启动命令报“已在运行”时视为已启动，不回滚。
func TestCreateTreatsAlreadyActiveStartAsSuccess(t *testing.T) {
	f := newFakeHost()
	f.importStarts = false
	f.startActive = true
	r, _ := newFakeRunner(t, f, nil)
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")
	p := createParams("srv-12", "203.0.113.32", "52:54:00:12:34:b3")

	result := r.Execute(context.Background(), createCmd(t, "cmd-create-12", p))
	if !result.OK {
		t.Fatalf("Domain is already active 应按已启动处理: %+v", result)
	}
	if f.called("virsh destroy") != 0 || f.called("virsh undefine") != 0 {
		t.Fatal("不应因重复启动而回滚")
	}
}

// 04：已启动且元数据已落盘，仅状态查询失败时返回待确认回执，不回滚。
func TestCreateStatusQueryFailureReturnsPendingConfirm(t *testing.T) {
	f := newFakeHost()
	f.importStarts = true
	// 前两次 domstate 正常（建机前查询、启动核对），之后注入查询失败。
	f.stateFault = func(n int, instance string) error {
		if n >= 3 {
			return errors.New("libvirt 查询超时")
		}
		return nil
	}
	r, _ := newFakeRunner(t, f, nil)
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")
	p := createParams("srv-13", "203.0.113.33", "52:54:00:12:34:b4")

	result := r.Execute(context.Background(), createCmd(t, "cmd-create-13", p))
	if result.OK || !strings.Contains(result.Error, "实例已启动，状态待确认") {
		t.Fatalf("状态查询失败应返回待确认: %+v", result)
	}
	data, ok := result.Data.(map[string]interface{})
	if !ok || data["pending_confirm"] != true || data["instance_no"] != p.InstanceNo {
		t.Fatalf("回执应带 pending_confirm 与实例号: %#v", result.Data)
	}
	if _, hasResources := data["resources"]; hasResources {
		t.Fatalf("待确认回执不能伪造资源清单: %#v", data)
	}
	if f.called("virsh destroy") != 0 || f.called("virsh undefine") != 0 {
		t.Fatal("待确认状态不能回滚")
	}
	dir, _ := r.instanceDir(p.InstanceNo)
	if _, err := os.Stat(filepath.Join(dir, instanceDiskName)); err != nil {
		t.Fatalf("待确认状态必须保留系统盘: %v", err)
	}
	if _, err := r.metadata.Record(p.InstanceNo); err != nil {
		t.Fatalf("待确认状态必须保留元数据: %v", err)
	}
}

// 09：并发建机不能突破 max_instances，最后一个名额只允许一台成功。
func TestConcurrentCreateOnlyOneSucceeds(t *testing.T) {
	f := newFakeHost()
	r, metadata := newFakeRunner(t, f, nil)
	r.cfg.MaxInstances = 1
	r.cfg.CreateConcurrency = 2
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")

	first := createParams("srv-20", "203.0.113.40", "52:54:00:12:34:c1")
	second := createParams("srv-21", "203.0.113.41", "52:54:00:12:34:c2")

	var wg sync.WaitGroup
	results := make([]protocol.CommandResult, 2)
	for i, p := range []CreateParams{first, second} {
		wg.Add(1)
		go func(i int, p CreateParams) {
			defer wg.Done()
			results[i] = r.Execute(context.Background(), createCmd(t, "cmd-race-"+p.InstanceNo, p))
		}(i, p)
	}
	wg.Wait()

	success := 0
	for _, result := range results {
		if result.OK {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("最后一个名额只能成功一台，实际成功 %d 台: %+v", success, results)
	}
	if records := metadata.Records(); len(records) != 1 {
		t.Fatalf("实例元数据应只有 1 台，实际 %d", len(records))
	}
	for _, result := range results {
		if !result.OK && !strings.Contains(result.Error, "max_instances") {
			t.Fatalf("失败回执应说明达到上限: %s", result.Error)
		}
	}
}
