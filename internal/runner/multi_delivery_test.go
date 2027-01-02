package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/starloft/starloft-server-agent/internal/protocol"
)

// multiCreateParams 生成 100GB=40+60、2 个公网 IP 的建机参数。
// 主地址在 ips 中故意排在第二位，用于验证主地址归一后固定排第一。
func multiCreateParams(instance string) CreateParams {
	p := createParams(instance, "203.0.113.80", "52:54:00:12:35:01")
	p.DiskGB = 40
	p.TotalDiskGB = 100
	p.DataDisks = []int64{60}
	p.IPCount = 2
	p.IPs = []IPConfig{
		{IP: "203.0.113.81", PrefixLen: 24, Gateway: "203.0.113.1", DNS: []string{"223.5.5.5", "1.1.1.1"}, MACAddress: "52:54:00:12:35:02"},
		{IP: "203.0.113.80", PrefixLen: 24, Gateway: "203.0.113.1", DNS: []string{"223.5.5.5", "1.1.1.1"}, MACAddress: "52:54:00:12:35:01", Primary: true},
	}
	return p
}

func multiResources() *protocol.DeliveredResources {
	return &protocol.DeliveredResources{
		Disks: []protocol.DeliveredDisk{
			{Name: "system.qcow2", Role: "system", SizeGB: 40},
			{Name: "data-1.qcow2", Role: "data", SizeGB: 60},
		},
		IPs: []protocol.DeliveredIP{
			{IP: "203.0.113.80", MACAddress: "52:54:00:12:35:01", Primary: true},
			{IP: "203.0.113.81", MACAddress: "52:54:00:12:35:02"},
		},
	}
}

// resourcesJSON 从回执 data 中取出 resources 的 JSON，缺失时返回空串。
func resourcesJSON(t *testing.T, data interface{}) string {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Resources json.RawMessage `json:"resources"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	return string(payload.Resources)
}

func mustJSON(t *testing.T, value interface{}) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// 参数归一：未提供 total_disk_gb/ip_count 时按盘清单与地址数量推导，主地址固定排第一。
func TestValidateNormalizesMultiResources(t *testing.T) {
	p := multiCreateParams("srv-norm-01")
	p.TotalDiskGB = 0
	p.IPCount = 0
	if err := p.Validate("192.0.2.10"); err != nil {
		t.Fatal(err)
	}
	if p.TotalDiskGB != 100 || p.IPCount != 2 || len(p.IPs) != 2 {
		t.Fatalf("应推导总容量与 IP 数量: %+v", p)
	}
	if !p.IPs[0].Primary || p.IPs[0].IP != "203.0.113.80" || p.IPs[0].MACAddress != "52:54:00:12:35:01" || p.IPs[1].Primary {
		t.Fatalf("主地址必须排第一且仅一个 primary: %+v", p.IPs)
	}
	if p.PublicIP != "203.0.113.80" || p.MACAddress != "52:54:00:12:35:01" || p.Gateway != "203.0.113.1" {
		t.Fatalf("顶层主地址字段必须取自主地址: %+v", p)
	}
	legacy := createParams("srv-norm-02", "203.0.113.82", "52:54:00:12:35:03")
	if err := legacy.Validate("192.0.2.10"); err != nil {
		t.Fatal(err)
	}
	if legacy.TotalDiskGB != 40 || legacy.IPCount != 1 || len(legacy.IPs) != 1 || !legacy.IPs[0].Primary {
		t.Fatalf("旧单 IP 请求应归一为单盘单地址: %+v", legacy)
	}
}

// 元数据不足以证明交付内容时不上报 resources，避免主控据虚假清单确认开通。
func TestResourcesOmittedWhenMetadataIncomplete(t *testing.T) {
	p := createParams("srv-old-01", "203.0.113.130", "52:54:00:12:37:09")
	p.MACAddress = ""
	if got := resourcesForParams(p); got != nil {
		t.Fatalf("缺少 MAC 的旧实例不应上报资源清单: %+v", got)
	}
	p = createParams("srv-old-02", "203.0.113.131", "52:54:00:12:37:0a")
	p.DiskGB = 0
	if got := resourcesForParams(p); got != nil {
		t.Fatalf("缺少磁盘容量的旧实例不应上报资源清单: %+v", got)
	}
	raw, err := json.Marshal(protocol.InstanceState{InstanceNo: "srv-old-02", State: "running"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "resources") {
		t.Fatalf("没有清单的旧实例心跳 JSON 不应带 resources: %s", raw)
	}
}

// 多盘多 IP：100GB=40+60、2 个公网 IP 的建机指令、cloud-init、域定义与回执清单一致。
func TestCreateMultiDiskMultiIP(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")
	p := multiCreateParams("srv-multi-01")

	result := r.Execute(context.Background(), createCmd(t, "cmd-multi-create-01", p))
	if !result.OK {
		t.Fatalf("多盘多 IP 建机应成功: %+v", result)
	}
	dir, err := r.instanceDir(p.InstanceNo)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{instanceDiskName, "data-1.qcow2"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("磁盘 %s 必须存在: %v", name, err)
		}
	}

	// 系统盘是母镜像差分盘；数据盘是独立空盘，不带 -b/-F。
	creates := f.callsWith("qemu-img create")
	if len(creates) != 2 {
		t.Fatalf("应创建 1 块系统盘 + 1 块数据盘，实际 %d 次: %v", len(creates), creates)
	}
	if !strings.Contains(creates[0], " -F qcow2 -b "+filepath.Join(r.cfg.ImageDir, "ubuntu-24.04.qcow2")+" ") ||
		!strings.HasSuffix(creates[0], filepath.Join(dir, instanceDiskName)+" 40G") {
		t.Fatalf("系统盘必须是基于母镜像的 40G 差分盘: %s", creates[0])
	}
	if strings.Contains(creates[1], " -b ") || !strings.HasSuffix(creates[1], filepath.Join(dir, "data-1.qcow2")+" 60G") {
		t.Fatalf("数据盘必须是不挂母镜像的 60G 独立空盘: %s", creates[1])
	}

	// 域定义挂载系统盘、数据盘与 cloud-init ISO，并为每个地址创建独立网卡。
	installs := f.callsWith("virt-install")
	if len(installs) != 1 {
		t.Fatalf("应只调用一次 virt-install，实际 %d 次", len(installs))
	}
	call := installs[0]
	for _, want := range []string{
		"--disk path=" + filepath.Join(dir, instanceDiskName) + ",format=qcow2,bus=virtio",
		"--disk path=" + filepath.Join(dir, "data-1.qcow2") + ",format=qcow2,bus=virtio",
		"--disk path=" + filepath.Join(dir, cloudInitISOName) + ",device=cdrom,bus=sata,readonly=on",
		"--network bridge=br0,model=virtio,mac=52:54:00:12:35:01",
		"--network bridge=br0,model=virtio,mac=52:54:00:12:35:02",
	} {
		if !strings.Contains(call, want) {
			t.Fatalf("virt-install 缺少参数 %q: %s", want, call)
		}
	}
	if strings.Count(call, "--network") != 2 || strings.Count(call, "--disk") != 3 {
		t.Fatalf("应挂载 3 块盘（系统盘、数据盘、ISO）和 2 张网卡: %s", call)
	}
	if strings.Index(call, "mac=52:54:00:12:35:01") > strings.Index(call, "mac=52:54:00:12:35:02") {
		t.Fatalf("主地址网卡必须排第一（eth0）: %s", call)
	}
	if domain, ok := f.domain(p.InstanceNo); !ok || !reflect.DeepEqual(domain.macs, []string{"52:54:00:12:35:01", "52:54:00:12:35:02"}) {
		t.Fatalf("域网卡 MAC 顺序应与主地址一致: %+v", domain)
	}

	// cloud-init 为每个 MAC 生成 ethN，仅主网卡配置默认路由与 DNS。
	nc, err := os.ReadFile(filepath.Join(dir, "network-config"))
	if err != nil {
		t.Fatal(err)
	}
	primaryBlock := "  eth0:\n    match:\n      macaddress: \"52:54:00:12:35:01\"\n    set-name: eth0\n    addresses: [\"203.0.113.80/24\"]\n    routes:\n      - to: 0.0.0.0/0\n        via: \"203.0.113.1\"\n    nameservers:\n      addresses: [\"223.5.5.5\", \"1.1.1.1\"]\n"
	secondaryBlock := "  eth1:\n    match:\n      macaddress: \"52:54:00:12:35:02\"\n    set-name: eth1\n    addresses: [\"203.0.113.81/24\"]\n"
	if want := "version: 2\nethernets:\n" + primaryBlock + secondaryBlock; string(nc) != want {
		t.Fatalf("network-config 不符合预期:\n%s\n期望:\n%s", nc, want)
	}

	// 所有 IP 都必须逐个做冲突检测，主地址在前。
	arpings := f.callsWith("arping -D")
	if len(arpings) != 2 || !strings.HasSuffix(arpings[0], " 203.0.113.80") || !strings.HasSuffix(arpings[1], " 203.0.113.81") {
		t.Fatalf("应对全部 IP 逐个做冲突检测: %v", arpings)
	}

	// 成功回执携带实际交付清单。
	if got, want := resourcesJSON(t, result.Data), mustJSON(t, multiResources()); got != want {
		t.Fatalf("create 回执 resources 不一致:\n%s\n期望:\n%s", got, want)
	}
	// 元数据保存归一后的主地址与盘清单。
	rec, err := r.metadata.Record(p.InstanceNo)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Params.TotalDiskGB != 100 || rec.Params.IPCount != 2 || !reflect.DeepEqual(rec.Params.DataDisks, []int64{60}) {
		t.Fatalf("元数据盘与 IP 数量不正确: %+v", rec.Params)
	}
	if len(rec.Params.IPs) != 2 || !rec.Params.IPs[0].Primary || rec.Params.IPs[0].IP != "203.0.113.80" ||
		rec.Params.PublicIP != "203.0.113.80" || rec.Params.MACAddress != "52:54:00:12:35:01" {
		t.Fatalf("主地址必须归一为 ips 中 primary: %+v", rec.Params)
	}
	// status 回执与心跳携带同一份已保存资源清单。
	status := r.Execute(context.Background(), protocol.Command{CmdID: "cmd-multi-status-01", Action: "status", Instance: p.InstanceNo})
	if !status.OK {
		t.Fatalf("status 应成功: %+v", status)
	}
	if got := resourcesJSON(t, status.Data); got != mustJSON(t, multiResources()) {
		t.Fatalf("status 回执 resources 不一致: %s", got)
	}
	states := r.InstanceStates(context.Background())
	if len(states) != 1 || !reflect.DeepEqual(states[0].Resources, multiResources()) {
		t.Fatalf("心跳实例列表应携带资源清单: %+v", states)
	}
	if !strings.Contains(mustJSON(t, states[0]), `"resources":`) {
		t.Fatalf("心跳 JSON 应包含 resources 字段: %s", mustJSON(t, states[0]))
	}
	syncResult := r.Execute(context.Background(), protocol.Command{CmdID: "cmd-multi-sync-01", Action: "sync"})
	if !syncResult.OK {
		t.Fatalf("sync 应成功: %+v", syncResult)
	}
	syncData, ok := syncResult.Data.(map[string]interface{})
	if !ok {
		t.Fatalf("sync 回执格式无效: %#v", syncResult.Data)
	}
	syncInstances, ok := syncData["instances"].([]protocol.InstanceState)
	if !ok || len(syncInstances) != 1 || !reflect.DeepEqual(syncInstances[0].Resources, multiResources()) {
		t.Fatalf("sync 实例列表应携带资源清单: %#v", syncData["instances"])
	}
}

// 多盘多 IP 参数校验：任何一项不合法都在创建任何文件/域之前拒绝。
func TestCreateRejectsInvalidMultiResources(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*CreateParams)
		want   string
	}{
		{"总容量不一致", func(p *CreateParams) { p.TotalDiskGB = 90 }, "total_disk_gb"},
		{"数据盘容量为0", func(p *CreateParams) { p.DataDisks = []int64{0}; p.TotalDiskGB = 40 }, "data_disks[0]"},
		{"数据盘超过10块", func(p *CreateParams) {
			p.DataDisks = []int64{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1}
			p.TotalDiskGB = 51
		}, "最多 10"},
		{"容量总和超过上限", func(p *CreateParams) { p.DiskGB = 65536; p.DataDisks = []int64{1}; p.TotalDiskGB = 65537 }, "超过上限"},
		{"ip_count与地址数量不一致", func(p *CreateParams) { p.IPCount = 3 }, "ip_count"},
		{"地址超过10个", func(p *CreateParams) {
			p.IPs = []IPConfig{{IP: "203.0.113.80", PrefixLen: 24, Gateway: "203.0.113.1", DNS: []string{"223.5.5.5"}, MACAddress: "52:54:00:12:35:01", Primary: true}}
			for i := 1; i < 11; i++ {
				p.IPs = append(p.IPs, IPConfig{
					IP: fmt.Sprintf("203.0.113.%d", 80+i), PrefixLen: 24, Gateway: "203.0.113.1",
					DNS: []string{"223.5.5.5"}, MACAddress: fmt.Sprintf("52:54:00:12:36:%02x", i),
				})
			}
			p.IPCount = 11
		}, "最多 10"},
		{"地址重复", func(p *CreateParams) { p.IPs[0].IP = "203.0.113.80" }, "重复"},
		{"MAC重复", func(p *CreateParams) { p.IPs[0].MACAddress = "52:54:00:12:35:01" }, "重复"},
		{"缺少primary", func(p *CreateParams) { p.IPs[1].Primary = false }, "primary"},
		{"多个primary", func(p *CreateParams) { p.IPs[0].Primary = true }, "primary"},
		{"顶层MAC与主地址不一致", func(p *CreateParams) { p.MACAddress = "52:54:00:12:35:99" }, "不一致"},
		{"顶层IP与主地址不一致", func(p *CreateParams) { p.PublicIP = "203.0.113.99" }, "不一致"},
		{"非主地址网关不同网段", func(p *CreateParams) { p.IPs[0].Gateway = "203.0.114.1" }, "同一网段"},
		{"非主地址使用私网", func(p *CreateParams) { p.IPs[0].IP = "10.0.0.5"; p.IPs[0].Gateway = "10.0.0.1" }, "私网"},
		{"非主地址前缀越界", func(p *CreateParams) { p.IPs[0].PrefixLen = 31 }, "prefix_length"},
		{"非主地址DNS为空", func(p *CreateParams) { p.IPs[0].DNS = nil }, "dns"},
		{"非主地址DNS超过4个", func(p *CreateParams) {
			p.IPs[0].DNS = []string{"223.5.5.5", "1.1.1.1", "8.8.8.8", "8.8.4.4", "9.9.9.9"}
		}, "dns"},
		{"非主地址MAC非法", func(p *CreateParams) { p.IPs[0].MACAddress = "zz:zz" }, "MAC"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeHost()
			r, _ := newFakeRunner(t, f, nil)
			writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")
			p := multiCreateParams(fmt.Sprintf("srv-bad-%02d", i))
			tc.mutate(&p)
			result := r.Execute(context.Background(), createCmd(t, "cmd-bad-"+p.InstanceNo, p))
			if result.OK || !strings.Contains(result.Error, tc.want) {
				t.Fatalf("应拒绝并提示 %q，实际: %+v", tc.want, result)
			}
			dir, _ := r.instanceDir(p.InstanceNo)
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("校验失败不应创建实例目录: %v", err)
			}
			if _, err := r.metadata.Record(p.InstanceNo); err == nil {
				t.Fatal("校验失败不应写入元数据")
			}
			if f.called("qemu-img") != 0 || f.called("virt-install") != 0 || f.called("arping") != 0 {
				t.Fatalf("校验失败不应执行宿主机命令: qemu-img=%d virt-install=%d arping=%d",
					f.called("qemu-img"), f.called("virt-install"), f.called("arping"))
			}
		})
	}
}

// 冲突检测必须覆盖所有 IP：第二个地址冲突时拒绝建机且不残留任何文件。
func TestCreateRejectsWhenSecondaryIPConflicts(t *testing.T) {
	f := newFakeHost()
	f.arpingFault = func(ip string) error {
		if ip == "203.0.113.81" {
			return fakeExitError{code: 1}
		}
		return nil
	}
	r, _ := newFakeRunner(t, f, nil)
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")
	p := multiCreateParams("srv-conflict-01")

	result := r.Execute(context.Background(), createCmd(t, "cmd-conflict-01", p))
	if result.OK || !strings.Contains(result.Error, "已有应答") || !strings.Contains(result.Error, "203.0.113.81") {
		t.Fatalf("非主地址冲突也应拒绝建机: %+v", result)
	}
	dir, _ := r.instanceDir(p.InstanceNo)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("冲突拒绝后不应创建实例目录: %v", err)
	}
	if _, err := r.metadata.Record(p.InstanceNo); err == nil {
		t.Fatal("冲突拒绝后不应写入元数据")
	}
	if f.called("qemu-img create") != 0 || f.called("virt-install") != 0 {
		t.Fatal("冲突拒绝后不应创建磁盘或定义域")
	}
	if arpings := f.callsWith("arping -D"); len(arpings) != 2 {
		t.Fatalf("应依次检测两个地址，实际: %v", arpings)
	}
}

// 数据盘创建失败时清理本次独占目录，不残留元数据与域。
func TestCreateDataDiskFailureCleansOwnDir(t *testing.T) {
	f := newFakeHost()
	f.diskFailSuffix = "data-1.qcow2"
	r, _ := newFakeRunner(t, f, nil)
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")
	p := multiCreateParams("srv-datafail-01")

	result := r.Execute(context.Background(), createCmd(t, "cmd-datafail-01", p))
	if result.OK || !strings.Contains(result.Error, "创建数据盘 data-1.qcow2") {
		t.Fatalf("数据盘创建失败应返回错误: %+v", result)
	}
	dir, _ := r.instanceDir(p.InstanceNo)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("回滚应清理本次创建的目录: %v", err)
	}
	if _, err := r.metadata.Record(p.InstanceNo); err == nil {
		t.Fatal("回滚后不应残留元数据")
	}
	if f.called("virt-install") != 0 {
		t.Fatal("数据盘创建失败不应定义域")
	}
	if got := f.called("qemu-img create"); got != 2 {
		t.Fatalf("应先创建系统盘再创建数据盘，实际 %d 次", got)
	}
}

// 旧单 IP 请求（无 ips/data_disks/total_disk_gb/ip_count）保持原行为。
func TestCreateLegacySingleIPRequest(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")
	raw := `{"hostname":"srv-legacy-01","vcpu":2,"mem_mb":2048,"disk_gb":40,"image_path":"ubuntu-24.04.qcow2","public_ip":"203.0.113.120","prefix_length":24,"gateway":"203.0.113.1","dns":["223.5.5.5"],"mac_address":"52:54:00:12:37:01","username":"root","password":"test-password","skip_ip_check":false}`
	cmd := protocol.Command{CmdID: "cmd-legacy-create-01", Action: "create", Instance: "srv-legacy-01", Params: json.RawMessage(raw)}

	result := r.Execute(context.Background(), cmd)
	if !result.OK {
		t.Fatalf("旧单 IP 请求应保持兼容: %+v", result)
	}
	wantResources := &protocol.DeliveredResources{
		Disks: []protocol.DeliveredDisk{{Name: "system.qcow2", Role: "system", SizeGB: 40}},
		IPs:   []protocol.DeliveredIP{{IP: "203.0.113.120", MACAddress: "52:54:00:12:37:01", Primary: true}},
	}
	if got := resourcesJSON(t, result.Data); got != mustJSON(t, wantResources) {
		t.Fatalf("旧请求的 resources 应为单盘单 IP: %s", got)
	}
	dir, _ := r.instanceDir("srv-legacy-01")
	installs := f.callsWith("virt-install")
	if len(installs) != 1 || strings.Count(installs[0], "--network") != 1 || strings.Count(installs[0], "--disk") != 2 {
		t.Fatalf("旧请求应只有一张网卡和系统盘+ISO: %v", installs)
	}
	if creates := f.callsWith("qemu-img create"); len(creates) != 1 || strings.Contains(creates[0], "data-") {
		t.Fatalf("旧请求不应创建数据盘: %v", creates)
	}
	nc, err := os.ReadFile(filepath.Join(dir, "network-config"))
	if err != nil {
		t.Fatal(err)
	}
	wantNC := "version: 2\nethernets:\n  eth0:\n    match:\n      macaddress: \"52:54:00:12:37:01\"\n    set-name: eth0\n    addresses: [\"203.0.113.120/24\"]\n    routes:\n      - to: 0.0.0.0/0\n        via: \"203.0.113.1\"\n    nameservers:\n      addresses: [\"223.5.5.5\"]\n"
	if string(nc) != wantNC {
		t.Fatalf("旧请求 network-config 应与旧格式一致:\n%s", nc)
	}
	if arpings := f.callsWith("arping -D"); len(arpings) != 1 {
		t.Fatalf("旧请求只检测一个地址: %v", arpings)
	}
	rec, err := r.metadata.Record("srv-legacy-01")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Params.TotalDiskGB != 40 || rec.Params.IPCount != 1 || len(rec.Params.IPs) != 1 ||
		!rec.Params.IPs[0].Primary || len(rec.Params.DataDisks) != 0 {
		t.Fatalf("旧请求归一后的元数据不正确: %+v", rec.Params)
	}
	states := r.InstanceStates(context.Background())
	if len(states) != 1 || !reflect.DeepEqual(states[0].Resources, wantResources) {
		t.Fatalf("旧实例心跳应携带由元数据推导的单盘单 IP 清单: %+v", states)
	}
}

// 只有 ip_count 没有 ips 的旧式多 IP 请求必须明确拒绝，不能只交付一个地址。
func TestCreateRejectsIPCountWithoutIPs(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	writeFakeImage(t, r.cfg.ImageDir, "ubuntu-24.04.qcow2")
	p := createParams("srv-ipcount-only", "203.0.113.121", "52:54:00:12:37:02")
	p.IPCount = 2

	result := r.Execute(context.Background(), createCmd(t, "cmd-ipcount-only", p))
	if result.OK || !strings.Contains(result.Error, "ip_count") {
		t.Fatalf("缺少 ips 时不应按 ip_count 静默降级: %+v", result)
	}
	dir, _ := r.instanceDir(p.InstanceNo)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("拒绝后不应创建实例目录: %v", err)
	}
	if f.called("qemu-img") != 0 || f.called("virt-install") != 0 {
		t.Fatal("拒绝后不应执行宿主机建机命令")
	}
}

// managedMultiInstance 写入多盘多 IP 的受管实例元数据、磁盘与域定义。
// 旧目录额外放一块规格外的 data-9.qcow2，重装后应随目录整体替换而消失。
func managedMultiInstance(t *testing.T, r *Runner, f *fakeHost, instance string, running bool) InstanceRecord {
	t.Helper()
	p := multiCreateParams(instance)
	p.InstanceNo = instance
	p.Hostname = instance
	p.ImagePath = "ubuntu-24.04.qcow2"
	if err := p.Validate(r.cfg.PublicIP); err != nil {
		t.Fatal(err)
	}
	dir, err := r.instanceDir(instance)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{instanceDiskName, "data-1.qcow2", "data-9.qcow2"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("OLD-"+name), 0600); err != nil {
			t.Fatal(err)
		}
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
		f.addDomain(instance, uuid, running,
			filepath.Join(dir, instanceDiskName), filepath.Join(dir, "data-1.qcow2"), filepath.Join(dir, cloudInitISOName))
	}
	return rec
}

// 重装多盘多 IP 实例：按原盘清单重建系统盘与数据盘、重建全部网卡，旧目录整体替换。
func TestReinstallKeepsMultiDisksAndNICs(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	rec := managedMultiInstance(t, r, f, "srv-re-multi", true)
	writeFakeImage(t, r.cfg.ImageDir, rec.Params.ImagePath)

	// 旧式重装参数只带顶层主地址，不带 ips：仍应保留两个地址并重建两张网卡。
	override := createParams("srv-re-multi", rec.Params.PublicIP, rec.Params.MACAddress)
	override.ImagePath = rec.Params.ImagePath
	raw, err := json.Marshal(override)
	if err != nil {
		t.Fatal(err)
	}
	cmd := protocol.Command{CmdID: "cmd-re-multi-01", Action: "reinstall", Instance: "srv-re-multi", Params: raw}
	result := r.Execute(context.Background(), cmd)
	if !result.OK {
		t.Fatalf("多盘多 IP 重装应成功: %+v", result)
	}
	dir, _ := r.instanceDir("srv-re-multi")
	for _, name := range []string{instanceDiskName, "data-1.qcow2"} {
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(body) == "OLD-"+name {
			t.Fatalf("重装应重建 %s: %v %q", name, err, body)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "data-9.qcow2")); !os.IsNotExist(err) {
		t.Fatalf("规格外的旧数据盘应随目录整体替换而清理: %v", err)
	}
	creates := f.callsWith("qemu-img create")
	if len(creates) != 2 || !strings.HasSuffix(creates[0], "system.qcow2 40G") || !strings.HasSuffix(creates[1], "data-1.qcow2 60G") {
		t.Fatalf("重装应重建系统盘与数据盘: %v", creates)
	}
	if !strings.Contains(creates[0], " -b ") || strings.Contains(creates[1], " -b ") {
		t.Fatalf("重装时系统盘挂母镜像、数据盘独立: %v", creates)
	}
	installs := f.callsWith("virt-install")
	if len(installs) != 1 || strings.Count(installs[0], "--network") != 2 || strings.Count(installs[0], "--disk") != 3 {
		t.Fatalf("重装应挂载系统盘、数据盘、ISO 与两张网卡: %v", installs)
	}
	for _, mac := range []string{"mac=52:54:00:12:35:01", "mac=52:54:00:12:35:02"} {
		if !strings.Contains(installs[0], mac) {
			t.Fatalf("重装缺少网卡 %s: %s", mac, installs[0])
		}
	}
	nc, err := os.ReadFile(filepath.Join(dir, "network-config"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(nc), "  eth0:") || !strings.Contains(string(nc), "  eth1:") {
		t.Fatalf("重装后 network-config 应包含两张网卡: %s", nc)
	}
	got, err := r.metadata.Record("srv-re-multi")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Params.IPs) != 2 || got.Params.IPCount != 2 || !reflect.DeepEqual(got.Params.DataDisks, []int64{60}) {
		t.Fatalf("重装后应保留多盘多 IP 规格: %+v", got.Params)
	}
	status := r.Execute(context.Background(), protocol.Command{CmdID: "cmd-re-multi-status-01", Action: "status", Instance: "srv-re-multi"})
	if !status.OK || resourcesJSON(t, status.Data) != mustJSON(t, multiResources()) {
		t.Fatalf("重装后 status resources 应与规格一致: %+v", status)
	}
	states := r.InstanceStates(context.Background())
	if len(states) != 1 || !reflect.DeepEqual(states[0].Resources, multiResources()) {
		t.Fatalf("重装后心跳 resources 应与规格一致: %+v", states)
	}
}

// 重装参数可以替换数据盘清单：旧数据盘随目录清理，按新清单重建并回执。
func TestReinstallAppliesNewDataDiskList(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	rec := managedMultiInstance(t, r, f, "srv-re-resize", true)
	writeFakeImage(t, r.cfg.ImageDir, rec.Params.ImagePath)

	override := CreateParams{InstanceNo: "srv-re-resize", DataDisks: []int64{30, 30}, TotalDiskGB: 100}
	raw, err := json.Marshal(override)
	if err != nil {
		t.Fatal(err)
	}
	cmd := protocol.Command{CmdID: "cmd-re-resize-01", Action: "reinstall", Instance: "srv-re-resize", Params: raw}
	result := r.Execute(context.Background(), cmd)
	if !result.OK {
		t.Fatalf("替换数据盘清单的重装应成功: %+v", result)
	}
	dir, _ := r.instanceDir("srv-re-resize")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make(map[string]bool, len(entries))
	for _, entry := range entries {
		names[entry.Name()] = true
	}
	for _, want := range []string{instanceDiskName, "data-1.qcow2", "data-2.qcow2", cloudInitISOName, "user-data", "meta-data", "network-config"} {
		if !names[want] {
			t.Fatalf("重装后缺少文件 %s: %v", want, names)
		}
	}
	for _, stale := range []string{"data-3.qcow2", "data-9.qcow2"} {
		if names[stale] {
			t.Fatalf("规格外的旧数据盘应被清理: %s", stale)
		}
	}
	creates := f.callsWith("qemu-img create")
	if len(creates) != 3 || !strings.HasSuffix(creates[0], "system.qcow2 40G") ||
		!strings.HasSuffix(creates[1], "data-1.qcow2 30G") || !strings.HasSuffix(creates[2], "data-2.qcow2 30G") {
		t.Fatalf("应按新数据盘清单重建 40G 系统盘 + 30G + 30G: %v", creates)
	}
	if strings.Contains(creates[1], " -b ") || strings.Contains(creates[2], " -b ") {
		t.Fatalf("数据盘必须是不挂母镜像的独立空盘: %v", creates)
	}
	installs := f.callsWith("virt-install")
	if len(installs) != 1 || strings.Count(installs[0], "--disk") != 4 || strings.Count(installs[0], "--network") != 2 {
		t.Fatalf("应挂载系统盘、2 块数据盘、ISO 与两张网卡: %v", installs)
	}
	got, err := r.metadata.Record("srv-re-resize")
	if err != nil {
		t.Fatal(err)
	}
	if got.Params.TotalDiskGB != 100 || !reflect.DeepEqual(got.Params.DataDisks, []int64{30, 30}) || len(got.Params.IPs) != 2 {
		t.Fatalf("重装后元数据应记录新盘清单与原有地址: %+v", got.Params)
	}
	want := &protocol.DeliveredResources{
		Disks: []protocol.DeliveredDisk{
			{Name: "system.qcow2", Role: "system", SizeGB: 40},
			{Name: "data-1.qcow2", Role: "data", SizeGB: 30},
			{Name: "data-2.qcow2", Role: "data", SizeGB: 30},
		},
		IPs: multiResources().IPs,
	}
	status := r.Execute(context.Background(), protocol.Command{CmdID: "cmd-re-resize-status-01", Action: "status", Instance: "srv-re-resize"})
	if !status.OK || resourcesJSON(t, status.Data) != mustJSON(t, want) {
		t.Fatalf("重装后 resources 应反映新盘清单: %+v", status)
	}
	states := r.InstanceStates(context.Background())
	if len(states) != 1 || !reflect.DeepEqual(states[0].Resources, want) {
		t.Fatalf("重装后心跳 resources 应反映新盘清单: %+v", states)
	}
}

// 重装参数校验失败时必须在停机前拒绝，原机、旧盘与元数据保持不变。
func TestReinstallRejectsInvalidResourcesKeepsOriginal(t *testing.T) {
	f := newFakeHost()
	r, _ := newFakeRunner(t, f, nil)
	rec := managedMultiInstance(t, r, f, "srv-re-bad", true)
	writeFakeImage(t, r.cfg.ImageDir, rec.Params.ImagePath)
	override := CreateParams{InstanceNo: "srv-re-bad", TotalDiskGB: 90}
	raw, err := json.Marshal(override)
	if err != nil {
		t.Fatal(err)
	}
	cmd := protocol.Command{CmdID: "cmd-re-bad-01", Action: "reinstall", Instance: "srv-re-bad", Params: raw}
	result := r.Execute(context.Background(), cmd)
	if result.OK || !strings.Contains(result.Error, "total_disk_gb") {
		t.Fatalf("容量清单不一致应拒绝重装: %+v", result)
	}
	if f.called("virsh destroy") != 0 || f.called("virsh undefine") != 0 || f.called("qemu-img create") != 0 {
		t.Fatal("校验失败前不能停机、删除旧机或创建新盘")
	}
	if domain, ok := f.domain("srv-re-bad"); !ok || !domain.running {
		t.Fatal("原机必须保持运行")
	}
	for _, name := range []string{instanceDiskName, "data-1.qcow2", "data-9.qcow2"} {
		if body, err := os.ReadFile(filepath.Join(rec.DiskPath, name)); err != nil || string(body) != "OLD-"+name {
			t.Fatalf("旧盘 %s 必须保持原样: %v %q", name, err, body)
		}
	}
	if got, err := r.metadata.Record("srv-re-bad"); err != nil || got.DomainUUID != rec.DomainUUID {
		t.Fatalf("元数据应保持原样: %+v %v", got, err)
	}
}
