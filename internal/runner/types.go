package runner

import (
	"encoding/json"
	"errors"
	"net"
	"regexp"
	"strconv"
	"strings"
)

type CreateParams struct {
	InstanceNo  string   `json:"instance_no"`
	Hostname    string   `json:"hostname"`
	VCPU        int      `json:"vcpu"`
	MemMB       int64    `json:"mem_mb"`
	DiskGB      int64    `json:"disk_gb"`
	ImagePath   string   `json:"image_path"`
	Bridge      string   `json:"bridge"`
	PublicIP    string   `json:"public_ip"`
	PrefixLen   int      `json:"prefix_length"`
	Gateway     string   `json:"gateway"`
	DNS         []string `json:"dns"`
	MACAddress  string   `json:"mac_address"`
	Username    string   `json:"username"`
	Password    string   `json:"password"`
	SkipIPCheck bool     `json:"skip_ip_check"`
	// DomainUUID 建机时记录的 libvirt 域 UUID，删除/重装前用于核对同名域归属。
	DomainUUID string `json:"domain_uuid,omitempty"`
}

var instancePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)
var hostnamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,62}$`)

func (p *CreateParams) Validate(hostPublicIP string) error {
	if !instancePattern.MatchString(p.InstanceNo) {
		return errors.New("instance_no 格式无效：须以小写字母开头，仅包含小写字母、数字、连字符，最长48字符")
	}
	if p.Hostname == "" {
		p.Hostname = p.InstanceNo
	}
	if !hostnamePattern.MatchString(p.Hostname) {
		return errors.New("hostname 格式无效")
	}
	if p.VCPU < 1 || p.VCPU > 256 || p.MemMB < 128 || p.MemMB > 4194304 || p.DiskGB < 1 || p.DiskGB > 65536 {
		return errors.New("vcpu、mem_mb 或 disk_gb 超出允许范围")
	}
	ip := net.ParseIP(p.PublicIP)
	if ip == nil || ip.To4() == nil || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLoopback() {
		return errors.New("public_ip 必须是有效的公网实例 IPv4")
	}
	if p.PublicIP == hostPublicIP || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return errors.New("实例 IP 不能与宿主机 public_ip 相同，也不能使用私网或链路本地地址")
	}
	if p.PrefixLen < 1 || p.PrefixLen > 30 {
		return errors.New("prefix_length 必须在 1-30 之间")
	}
	gw := net.ParseIP(p.Gateway)
	if gw == nil || gw.To4() == nil {
		return errors.New("gateway 必须是 IPv4")
	}
	if !(&net.IPNet{IP: ip.Mask(net.CIDRMask(p.PrefixLen, 32)), Mask: net.CIDRMask(p.PrefixLen, 32)}).Contains(gw) {
		return errors.New("gateway 与实例 IP 不在同一网段")
	}
	mac, err := net.ParseMAC(p.MACAddress)
	if err != nil || len(mac) != 6 || mac[0]&1 != 0 {
		return errors.New("mac_address 必须是合法的单播 MAC")
	}
	p.MACAddress = mac.String()
	if len(p.DNS) == 0 || len(p.DNS) > 4 {
		return errors.New("dns 必须提供 1-4 个 IPv4 地址")
	}
	for _, dns := range p.DNS {
		if net.ParseIP(dns) == nil || net.ParseIP(dns).To4() == nil {
			return errors.New("dns 必须是 IPv4: " + dns)
		}
	}
	if p.Username == "" || len(p.Username) > 32 || strings.ContainsAny(p.Username, ":\n\r/") {
		return errors.New("username 无效")
	}
	if len(p.Password) < 8 || len(p.Password) > 128 || strings.ContainsAny(p.Password, "\x00\r\n") {
		return errors.New("password 必须为 8-128 字符且不能包含换行")
	}
	return nil
}

func (p CreateParams) CIDR() string { return p.PublicIP + "/" + strconv.Itoa(p.PrefixLen) }
func (p CreateParams) Marshal() string {
	b, _ := json.Marshal(p)
	return string(b)
}
