package runner

import (
	"encoding/json"
	"strings"
	"testing"
)

func params() CreateParams {
	return CreateParams{InstanceNo: "srv-01", Hostname: "srv-01", VCPU: 2, MemMB: 2048, DiskGB: 40, PublicIP: "203.0.113.20", PrefixLen: 24, Gateway: "203.0.113.1", DNS: []string{"223.5.5.5"}, MACAddress: "52:54:00:12:34:56", Username: "root", Password: "test-password"}
}

func TestValidate(t *testing.T) {
	p := params()
	if err := p.Validate("192.0.2.10"); err != nil {
		t.Fatal(err)
	}
	p.PublicIP = "192.0.2.10"
	if err := p.Validate("192.0.2.10"); err == nil {
		t.Fatal("实例不应能使用宿主机 IP")
	}
	p = params()
	p.PublicIP = "../bad"
	if err := p.Validate("192.0.2.10"); err == nil {
		t.Fatal("非法 IP 应被拒绝")
	}
}

func TestValidateAllowsNumericInstanceNo(t *testing.T) {
	p := params()
	p.InstanceNo = "1767348199123456"
	p.Hostname = ""
	if err := p.Validate("192.0.2.10"); err != nil {
		t.Fatal(err)
	}
	if p.Hostname != p.InstanceNo {
		t.Fatalf("hostname = %q, want instance_no %q", p.Hostname, p.InstanceNo)
	}
}

func TestCloudInit(t *testing.T) {
	p := params()
	nc := networkConfig(p)
	if !strings.Contains(nc, `"203.0.113.20/24"`) || !strings.Contains(nc, `"203.0.113.1"`) {
		t.Fatal("cloud-init 必须配置实例自己的固定公网 IP 和网关")
	}
	if !strings.Contains(nc, "to: 0.0.0.0/0") {
		t.Fatal("默认路由目标必须使用旧版 cloud-init 也能识别的 0.0.0.0/0")
	}
	ud := userData(p)
	if strings.Contains(ud, "password: "+p.Password) || !strings.Contains(ud, `password: "`+p.Password+`"`) {
		t.Fatal("密码必须经过 YAML 双引号转义")
	}
	if !strings.Contains(ud, `list: "root:test-password\n"`) {
		t.Fatal("必须同时写入旧版 cloud-init 支持的 chpasswd.list（Debian 10/11 等）")
	}
}

func TestMetadataRoundTripAndIdempotency(t *testing.T) {
	m, err := NewMetadata(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := params()
	if err := m.SaveInstance(p); err != nil {
		t.Fatal(err)
	}
	got, err := m.Instance(p.InstanceNo)
	if err != nil || got.PublicIP != p.PublicIP {
		t.Fatalf("元数据读取失败: %+v %v", got, err)
	}
	if err := m.SaveResult("cmd-1", []byte(`{"cmd_id":"cmd-1","ok":true,"data":{}}`)); err != nil {
		t.Fatal(err)
	}
	cached, ok := m.CachedResult("cmd-1")
	if !ok || !json.Valid(cached) {
		t.Fatal("回执缓存无效")
	}
	if err := m.DeleteInstance(p.InstanceNo); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Instance(p.InstanceNo); err == nil {
		t.Fatal("删除元数据后不应再可读取")
	}
}
