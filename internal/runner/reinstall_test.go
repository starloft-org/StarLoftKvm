package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/starloft/starloft-server-agent/internal/protocol"
)

func reinstallCmd(cmdID, instance string) protocol.Command {
	return protocol.Command{CmdID: cmdID, Action: "reinstall", Instance: instance}
}

// 03：母镜像缺失时重装必须在删除旧机之前失败，原机与旧盘保持可用。
func TestReinstallMissingImageKeepsOriginal(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	rec := managedInstance(t, r, f, "srv-40", true)
	oldDisk := filepath.Join(rec.DiskPath, instanceDiskName)
	oldBody := []byte("OLD-DISK-srv-40")

	result := r.Execute(context.Background(), reinstallCmd("cmd-re-01", "srv-40"))
	if result.OK || !strings.Contains(result.Error, "镜像不存在") {
		t.Fatalf("母镜像缺失应拒绝重装: %+v", result)
	}
	if f.called("virsh destroy") != 0 || f.called("virsh undefine") != 0 {
		t.Fatal("母镜像检查之前不能停机或删除旧机")
	}
	if domain, ok := f.domain("srv-40"); !ok || !domain.running {
		t.Fatal("原机必须保持运行")
	}
	if body, err := os.ReadFile(oldDisk); err != nil || string(body) != string(oldBody) {
		t.Fatalf("旧盘内容必须保持不变: %v %q", err, body)
	}
	if got, err := r.metadata.Record("srv-40"); err != nil || got.DomainUUID != rec.DomainUUID {
		t.Fatalf("元数据应保持原样: %+v %v", got, err)
	}
}

// 03：修复母镜像后可直接重试重装并成功切换。
func TestReinstallSucceedsAfterImageRepaired(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	rec := managedInstance(t, r, f, "srv-41", true)
	oldDisk := filepath.Join(rec.DiskPath, instanceDiskName)

	if result := r.Execute(context.Background(), reinstallCmd("cmd-re-02", "srv-41")); result.OK {
		t.Fatal("母镜像缺失时首次重装应失败")
	}
	writeFakeImage(t, r.cfg.ImageDir, rec.Params.ImagePath)

	result := r.Execute(context.Background(), reinstallCmd("cmd-re-03", "srv-41"))
	if !result.OK {
		t.Fatalf("修复母镜像后重装应成功: %+v", result)
	}
	body, err := os.ReadFile(oldDisk)
	if err != nil || string(body) == "OLD-DISK-srv-41" {
		t.Fatalf("重装应替换系统盘: %v %q", err, body)
	}
	if domain, ok := f.domain("srv-41"); !ok || !domain.running {
		t.Fatal("重装后域应处于运行状态")
	}
	if _, err := r.metadata.Record("srv-41"); err != nil {
		t.Fatalf("重装后元数据必须存在: %v", err)
	}
	if _, err := r.metadata.Recovery("srv-41"); err == nil {
		t.Fatal("重装成功后应清理恢复信息")
	}
	entries, _ := os.ReadDir(r.cfg.DiskDir)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".backup-") || strings.HasPrefix(entry.Name(), ".reinstall-") {
			t.Fatalf("重装成功后不应残留暂存目录: %s", entry.Name())
		}
	}
}

// 03：切换后定义新域失败时还原原机目录与元数据。
func TestReinstallRestoresOriginalOnDefineFailure(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	rec := managedInstance(t, r, f, "srv-42", true)
	oldDisk := filepath.Join(rec.DiskPath, instanceDiskName)
	oldBody, err := os.ReadFile(oldDisk)
	if err != nil {
		t.Fatal(err)
	}
	writeFakeImage(t, r.cfg.ImageDir, rec.Params.ImagePath)
	f.defineErr = errors.New("virt-install 新域失败")

	result := r.Execute(context.Background(), reinstallCmd("cmd-re-04", "srv-42"))
	if result.OK || !strings.Contains(result.Error, "定义虚拟机") {
		t.Fatalf("定义新域失败应返回错误: %+v", result)
	}
	if body, err := os.ReadFile(oldDisk); err != nil || string(body) != string(oldBody) {
		t.Fatalf("回滚后旧盘内容必须还原: %v %q", err, body)
	}
	if got, err := r.metadata.Record("srv-42"); err != nil || got.DomainUUID != rec.DomainUUID {
		t.Fatalf("回滚后元数据必须保持原样: %+v %v", got, err)
	}
	if f.called("virsh define") == 0 {
		t.Fatal("回滚时应重新定义原域")
	}
}

// 03：没有元数据的实例不允许重装。
func TestReinstallRequiresMetadata(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")
	f.addDomain("srv-43", "uuid-srv-43", true, "/srv/foreign/system.qcow2")

	result := r.Execute(context.Background(), reinstallCmd("cmd-re-05", "srv-43"))
	// 入口归属检查先于重装逻辑，没有本地元数据时一律拒绝。
	if result.OK || !strings.Contains(result.Error, "不属于本 Agent") {
		t.Fatalf("无元数据应拒绝重装: %+v", result)
	}
	if f.called("virsh destroy") != 0 {
		t.Fatal("不能操作不认识的同名域")
	}
}

// 03：重装参数覆盖（镜像路径）应被采用。
func TestReinstallAppliesOverrideParams(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	rec := managedInstance(t, r, f, "srv-44", true)
	writeFakeImage(t, r.cfg.ImageDir, rec.Params.ImagePath)
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-22.04.qcow2")

	override := createParams("srv-44", rec.Params.PublicIP, rec.Params.MACAddress)
	override.ImagePath = "ubuntu-22.04.qcow2"
	raw, err := json.Marshal(override)
	if err != nil {
		t.Fatal(err)
	}
	cmd := protocol.Command{CmdID: "cmd-re-06", Action: "reinstall", Instance: "srv-44", Params: raw}
	result := r.Execute(context.Background(), cmd)
	if !result.OK {
		t.Fatalf("重装应成功: %+v", result)
	}
	rec, err = r.metadata.Record("srv-44")
	if err != nil || rec.Params.ImagePath != "ubuntu-22.04.qcow2" {
		t.Fatalf("重装参数应覆盖原镜像: %+v %v", rec, err)
	}
}
