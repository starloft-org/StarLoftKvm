package runner

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/starloft/starloft-server-agent/internal/config"
)

// fakeExitError 模拟命令退出码，用于 arping 等按退出码判断结果的工具。
type fakeExitError struct{ code int }

func (e fakeExitError) Error() string { return "exit status " + fmt.Sprint(e.code) }
func (e fakeExitError) ExitCode() int { return e.code }

type fakeDomain struct {
	uuid    string
	running bool
	disks   []string
	macs    []string
}

// fakeHost 用内存状态模拟 virsh / virt-install / qemu-img，使建机、删除、重装流程
// 可以在没有 KVM 的开发机上做隔离验证。
type fakeHost struct {
	mu    sync.Mutex
	calls []string

	domains map[string]*fakeDomain

	// importStarts 模拟 virt-install --import --noautoconsole 是否直接启动域。
	importStarts bool

	startErr    error
	startActive bool
	destroyErr  error
	// destroyKeepsRunning 模拟 destroy 成功但域仍在运行（取消持久定义后域继续跑）。
	destroyKeepsRunning bool
	undefineErr         error
	defineErr           error
	diskErr             error
	shutdownStops       bool

	// stateFault 按第 n 次（从 1 开始）domstate 调用注入错误。
	stateFault func(n int, instance string) error
	stateCalls int
	// stateDelay 让 domstate 变慢，用于验证并发采集不串行。
	stateDelay time.Duration
	// maxParallel 记录同时执行的 virsh 查询峰值，用于验证并发。
	maxParallel int
	active      int

	arpingVersion string
	arpingErr     error
	// arpingFault 按地址注入冲突检测结果，用于验证多地址逐个检测。
	arpingFault func(ip string) error

	// domstats 按实例返回 virsh domstats 输出，用于用量采集测试。
	domstats  map[string]string
	imageSpec string
	// diskFailSuffix 让指定后缀的磁盘创建失败，用于验证多盘建机回滚。
	diskFailSuffix string
}

func newFakeHost() *fakeHost {
	return &fakeHost{
		domains:       make(map[string]*fakeDomain),
		importStarts:  true,
		arpingVersion: "arping utility, iputils-s20210722\n",
		imageSpec:     `{"format":"qcow2","virtual-size":1073741824}`,
	}
}

func (f *fakeHost) addDomain(instance, uuid string, running bool, disks ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.domains[instance] = &fakeDomain{uuid: uuid, running: running, disks: disks}
}

func (f *fakeHost) domain(instance string) (*fakeDomain, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	domain, ok := f.domains[instance]
	if !ok {
		return nil, false
	}
	copied := *domain
	return &copied, true
}

func (f *fakeHost) called(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, call := range f.calls {
		if strings.HasPrefix(call, prefix) {
			count++
		}
	}
	return count
}

// callsWith 返回以 prefix 开头的宿主机命令完整调用串，供断言指令参数。
func (f *fakeHost) callsWith(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, call := range f.calls {
		if strings.HasPrefix(call, prefix) {
			out = append(out, call)
		}
	}
	return out
}

func (f *fakeHost) exec(ctx context.Context, name string, args ...string) (string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	f.mu.Unlock()
	switch name {
	case "virsh":
		return f.virsh(ctx, args)
	case "virt-install":
		return f.virtInstall(args)
	case "qemu-img":
		return f.qemuImg(args)
	case "cloud-localds":
		return f.cloudLocalds(args)
	case "arping":
		if len(args) > 0 && args[0] == "-V" {
			return f.arpingVersion, nil
		}
		if f.arpingFault != nil {
			ip := ""
			if len(args) > 0 {
				ip = args[len(args)-1]
			}
			return "", f.arpingFault(ip)
		}
		return "", f.arpingErr
	}
	return "", fmt.Errorf("未预期的命令: %s", name)
}

func (f *fakeHost) virsh(ctx context.Context, args []string) (string, error) {
	if len(args) < 2 {
		return "", fmt.Errorf("virsh 参数不足")
	}
	if args[0] == "domstats" {
		instance := args[len(args)-1]
		f.mu.Lock()
		out, ok := f.domstats[instance]
		_, exists := f.domains[instance]
		f.mu.Unlock()
		if !exists {
			return "", fmt.Errorf("error: failed to get domain '%s'", instance)
		}
		if !ok {
			return "", fmt.Errorf("domstats 未配置: %s", instance)
		}
		return out, nil
	}
	verb, instance := args[0], args[1]
	f.mu.Lock()
	domain, exists := f.domains[instance]
	f.mu.Unlock()
	switch verb {
	case "domstate":
		f.mu.Lock()
		f.stateCalls++
		n := f.stateCalls
		fault := f.stateFault
		delay := f.stateDelay
		f.active++
		if f.active > f.maxParallel {
			f.maxParallel = f.active
		}
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			f.active--
			f.mu.Unlock()
		}()
		if delay > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(delay):
			}
		}
		if fault != nil {
			if err := fault(n, instance); err != nil {
				return "", err
			}
		}
		if !exists {
			return "", fmt.Errorf("error: failed to get domain '%s'", instance)
		}
		if domain.running {
			return "running\n", nil
		}
		return "shut off\n", nil
	case "domuuid":
		if !exists {
			return "", fmt.Errorf("error: failed to get domain '%s'", instance)
		}
		return domain.uuid + "\n", nil
	case "dominfo":
		if !exists {
			return "", fmt.Errorf("error: failed to get domain '%s'", instance)
		}
		return "Name: " + instance + "\n", nil
	case "dumpxml":
		if !exists {
			return "", fmt.Errorf("error: failed to get domain '%s'", instance)
		}
		var b strings.Builder
		b.WriteString("<domain type='kvm'>\n  <name>" + instance + "</name>\n  <devices>\n")
		for _, disk := range domain.disks {
			b.WriteString("    <disk type='file' device='disk'>\n      <source file='" + disk + "'/>\n    </disk>\n")
		}
		b.WriteString("  </devices>\n</domain>\n")
		return b.String(), nil
	case "start":
		if f.startActive {
			return "", fmt.Errorf("error: Domain is already active")
		}
		if f.startErr != nil {
			return "", f.startErr
		}
		f.mu.Lock()
		if current, ok := f.domains[instance]; ok {
			current.running = true
		}
		f.mu.Unlock()
		return "", nil
	case "destroy":
		if f.destroyErr != nil {
			return "", f.destroyErr
		}
		f.mu.Lock()
		if current, ok := f.domains[instance]; ok && !f.destroyKeepsRunning {
			current.running = false
		}
		f.mu.Unlock()
		return "", nil
	case "shutdown":
		f.mu.Lock()
		if current, ok := f.domains[instance]; ok && f.shutdownStops {
			current.running = false
		}
		f.mu.Unlock()
		return "", nil
	case "undefine":
		if f.undefineErr != nil {
			return "", f.undefineErr
		}
		f.mu.Lock()
		delete(f.domains, instance)
		f.mu.Unlock()
		return "", nil
	case "define":
		return "", nil
	}
	return "", fmt.Errorf("未预期的 virsh 子命令: %s", verb)
}

func (f *fakeHost) virtInstall(args []string) (string, error) {
	if f.defineErr != nil {
		return "", f.defineErr
	}
	var name string
	var disks []string
	var macs []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--name":
			if i+1 < len(args) {
				name = args[i+1]
			}
		case "--disk":
			if i+1 < len(args) {
				for _, field := range strings.Split(args[i+1], ",") {
					if strings.HasPrefix(field, "path=") {
						disks = append(disks, strings.TrimPrefix(field, "path="))
					}
				}
			}
		case "--network":
			if i+1 < len(args) {
				for _, field := range strings.Split(args[i+1], ",") {
					if strings.HasPrefix(field, "mac=") {
						macs = append(macs, strings.TrimPrefix(field, "mac="))
					}
				}
			}
		}
	}
	if name == "" {
		return "", fmt.Errorf("virt-install 缺少 --name")
	}
	f.mu.Lock()
	f.domains[name] = &fakeDomain{uuid: "uuid-" + name, running: f.importStarts, disks: disks, macs: macs}
	f.mu.Unlock()
	return "", nil
}

func (f *fakeHost) qemuImg(args []string) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("qemu-img 参数不足")
	}
	switch args[0] {
	case "info":
		return f.imageSpec, nil
	case "create":
		if f.diskErr != nil {
			return "", f.diskErr
		}
		// qemu-img create ... <磁盘路径> <容量>
		disk := args[len(args)-2]
		if f.diskFailSuffix != "" && strings.HasSuffix(disk, f.diskFailSuffix) {
			return "", fmt.Errorf("qemu-img create 失败: %s", disk)
		}
		if err := os.WriteFile(disk, append(append([]byte{}, qcow2Magic...), []byte("diff")...), 0600); err != nil {
			return "", err
		}
		return "", nil
	}
	return "", fmt.Errorf("未预期的 qemu-img 子命令: %s", args[0])
}

func (f *fakeHost) cloudLocalds(args []string) (string, error) {
	// cloud-localds -N <网络配置> <输出 iso> <user-data> <meta-data>
	if len(args) < 3 {
		return "", fmt.Errorf("cloud-localds 参数不足")
	}
	if err := os.WriteFile(args[2], []byte("iso"), 0600); err != nil {
		return "", err
	}
	return "", nil
}

// newFakeRunner 构造使用模拟命令的 Runner，disk_dir 与 image_dir 均为临时目录。
func newFakeRunner(t *testing.T, f *fakeHost, mutate func(*config.Config)) (*Runner, *Metadata) {
	t.Helper()
	metadata, err := NewMetadata(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		DiskDir: t.TempDir(), ImageDir: t.TempDir(), MaxInstances: 10, Bridge: "br0",
		PublicIP: "192.0.2.10", CreateConcurrency: 1, HeartbeatSeconds: 15, StopTimeoutSeconds: 2,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	r := New(cfg, metadata, log.New(io.Discard, "", 0))
	r.exec = f.exec
	return r, metadata
}

// writeFakeImage 在镜像目录写入带 qcow2 魔数的母镜像。
func writeFakeImage(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, append(append([]byte{}, qcow2Magic...), []byte("base-image")...), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// createParams 生成指定实例号 / IP / MAC 的合法建机参数。
func createParams(instance, ip, mac string) CreateParams {
	return CreateParams{
		InstanceNo: instance, Hostname: instance, VCPU: 2, MemMB: 2048, DiskGB: 40,
		ImagePath: "ubuntu-24.04.qcow2", PublicIP: ip, PrefixLen: 24, Gateway: gatewayOf(ip),
		DNS: []string{"223.5.5.5"}, MACAddress: mac, Username: "root", Password: "test-password",
	}
}

// gatewayOf 取同网段 .1 作为网关。
func gatewayOf(ip string) string {
	parts := strings.Split(ip, ".")
	if len(parts) != 4 {
		return "203.0.113.1"
	}
	parts[3] = "1"
	return strings.Join(parts, ".")
}

// managedInstance 写入实例元数据并注册同名域，模拟一台由本 Agent 管理的实例。
func managedInstance(t *testing.T, r *Runner, f *fakeHost, instance string, running bool) InstanceRecord {
	t.Helper()
	p := createParams(instance, "203.0.113."+ipSuffix(instance), macFor(instance))
	p.ImagePath = "ubuntu-24.04.qcow2"
	dir, err := r.instanceDir(instance)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(dir, instanceDiskName)
	if err := os.WriteFile(disk, []byte("OLD-DISK-"+instance), 0600); err != nil {
		t.Fatal(err)
	}
	uuid := "uuid-" + instance
	rec := InstanceRecord{
		InstanceNo: instance, ManagedBy: managedMarker, DiskPath: dir, DomainUUID: uuid,
		CreatedAt: time.Now().Unix(), Params: p,
	}
	rec.Params.DomainUUID = uuid
	if err := r.metadata.SaveRecord(rec); err != nil {
		t.Fatal(err)
	}
	if f != nil {
		f.addDomain(instance, uuid, running, disk, filepath.Join(dir, cloudInitISOName))
	}
	return rec
}

// ipSuffix 用实例号末位数字生成唯一 IP 尾段。
func ipSuffix(instance string) string {
	sum := 0
	for _, r := range instance {
		sum += int(r)
	}
	return fmt.Sprint(sum%200 + 10)
}

// macFor 由实例号生成合法单播 MAC。
func macFor(instance string) string {
	sum := 0
	for _, r := range instance {
		sum = (sum*31 + int(r)) % 250
	}
	return fmt.Sprintf("52:54:00:%02x:%02x:%02x", (sum%250)+1, (sum/7%250)+1, (sum/13%250)+1)
}
