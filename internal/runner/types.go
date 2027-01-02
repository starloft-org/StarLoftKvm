package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
)

const (
	// maxDataDisks 是单实例允许挂载的数据盘数量上限。
	maxDataDisks = 10
	// maxInstanceIPs 是单实例允许配置的公网 IPv4 数量上限。
	maxInstanceIPs = 10
	// maxTotalDiskGB 是系统盘与数据盘容量之和的上限。
	maxTotalDiskGB = 65536
)

// IPConfig 是实例单张网卡的公网地址配置，字段名与主控下发一致。
type IPConfig struct {
	IP         string   `json:"ip"`
	PrefixLen  int      `json:"prefix_length"`
	Gateway    string   `json:"gateway"`
	DNS        []string `json:"dns"`
	MACAddress string   `json:"mac_address"`
	Primary    bool     `json:"primary"`
}

type CreateParams struct {
	InstanceNo  string     `json:"instance_no"`
	Hostname    string     `json:"hostname"`
	VCPU        int        `json:"vcpu"`
	MemMB       int64      `json:"mem_mb"`
	DiskGB      int64      `json:"disk_gb"`
	TotalDiskGB int64      `json:"total_disk_gb"`
	DataDisks   []int64    `json:"data_disks"`
	IPCount     int        `json:"ip_count"`
	IPs         []IPConfig `json:"ips"`
	ImagePath   string     `json:"image_path"`
	Bridge      string     `json:"bridge"`
	PublicIP    string     `json:"public_ip"`
	PrefixLen   int        `json:"prefix_length"`
	Gateway     string     `json:"gateway"`
	DNS         []string   `json:"dns"`
	MACAddress  string     `json:"mac_address"`
	Username    string     `json:"username"`
	Password    string     `json:"password"`
	SkipIPCheck bool       `json:"skip_ip_check"`
	// DomainUUID 建机时记录的 libvirt 域 UUID，删除/重装前用于核对同名域归属。
	DomainUUID string `json:"domain_uuid,omitempty"`
}

// 允许纯数字实例号（主控新格式），同时兼容历史 srv 开头实例号。
var instancePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
var hostnamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,62}$`)

// Validate 校验建机参数并把多盘、多地址归一为后续建盘与组网唯一使用的来源：
// 主地址排在 ips 首位，顶层 public_ip/mac_address/prefix_length/gateway/dns 取自主地址。
func (p *CreateParams) Validate(hostPublicIP string) error {
	if !instancePattern.MatchString(p.InstanceNo) {
		return errors.New("instance_no 格式无效：须以小写字母或数字开头，仅包含小写字母、数字、连字符，最长48字符")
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
	if err := p.normalizeDisks(); err != nil {
		return err
	}
	if err := p.normalizeIPs(hostPublicIP); err != nil {
		return err
	}
	if p.Username == "" || len(p.Username) > 32 || strings.ContainsAny(p.Username, ":\n\r/") {
		return errors.New("username 无效")
	}
	if len(p.Password) < 8 || len(p.Password) > 128 || strings.ContainsAny(p.Password, "\x00\r\n") {
		return errors.New("password 必须为 8-128 字符且不能包含换行")
	}
	return nil
}

// normalizeDisks 校验数据盘清单并核对系统盘与数据盘容量之和等于 total_disk_gb。
func (p *CreateParams) normalizeDisks() error {
	if p.TotalDiskGB < 0 {
		return errors.New("total_disk_gb 不能为负数")
	}
	if len(p.DataDisks) > maxDataDisks {
		return fmt.Errorf("data_disks 最多 %d 块", maxDataDisks)
	}
	total := p.DiskGB
	for i, size := range p.DataDisks {
		if size <= 0 || size > maxTotalDiskGB {
			return fmt.Errorf("data_disks[%d] 容量必须在 1-%d GB 之间", i, maxTotalDiskGB)
		}
		total += size
	}
	if total > maxTotalDiskGB {
		return fmt.Errorf("系统盘与数据盘容量之和 %d GB 超过上限 %d GB", total, maxTotalDiskGB)
	}
	if p.TotalDiskGB > 0 && p.TotalDiskGB != total {
		return fmt.Errorf("系统盘与数据盘容量之和 %d GB 与 total_disk_gb=%d 不一致", total, p.TotalDiskGB)
	}
	p.TotalDiskGB = total
	return nil
}

// normalizeIPs 校验公网地址清单；未提供 ips 时由顶层主地址合成单个地址，兼容旧请求。
func (p *CreateParams) normalizeIPs(hostPublicIP string) error {
	explicit := len(p.IPs) > 0
	if !explicit {
		if p.IPCount > 1 {
			return fmt.Errorf("ip_count=%d 但未提供 ips 地址清单", p.IPCount)
		}
		p.IPs = []IPConfig{{
			IP: p.PublicIP, PrefixLen: p.PrefixLen, Gateway: p.Gateway,
			DNS: append([]string(nil), p.DNS...), MACAddress: p.MACAddress, Primary: true,
		}}
	}
	if len(p.IPs) > maxInstanceIPs {
		return fmt.Errorf("ips 最多 %d 个公网地址", maxInstanceIPs)
	}
	if p.IPCount != 0 && p.IPCount != len(p.IPs) {
		return fmt.Errorf("ip_count=%d 与 ips 地址数量 %d 不一致", p.IPCount, len(p.IPs))
	}
	primaryIndex := -1
	for i := range p.IPs {
		if !p.IPs[i].Primary {
			continue
		}
		if primaryIndex >= 0 {
			return errors.New("ips 中只能有一个 primary 主地址")
		}
		primaryIndex = i
	}
	if primaryIndex < 0 {
		return errors.New("ips 中必须指定一个 primary 主地址")
	}
	seenIP := make(map[string]bool, len(p.IPs))
	seenMAC := make(map[string]bool, len(p.IPs))
	for i := range p.IPs {
		item := &p.IPs[i]
		if err := validateIPEntry(item, i, explicit, hostPublicIP); err != nil {
			return err
		}
		if seenIP[item.IP] {
			return fmt.Errorf("ips 中地址 %s 重复", item.IP)
		}
		seenIP[item.IP] = true
		if seenMAC[item.MACAddress] {
			return fmt.Errorf("ips 中 mac_address %s 重复", item.MACAddress)
		}
		seenMAC[item.MACAddress] = true
	}
	primary := p.IPs[primaryIndex]
	if explicit {
		if p.PublicIP != "" {
			ip := net.ParseIP(p.PublicIP)
			if ip == nil || ip.To4() == nil || ip.To4().String() != primary.IP {
				return fmt.Errorf("public_ip=%s 与 ips 主地址 %s 不一致", p.PublicIP, primary.IP)
			}
		}
		if p.MACAddress != "" {
			mac, err := net.ParseMAC(p.MACAddress)
			if err != nil || len(mac) != 6 || mac[0]&1 != 0 {
				return errors.New("mac_address 必须是合法的单播 MAC")
			}
			if mac.String() != primary.MACAddress {
				return fmt.Errorf("mac_address=%s 与 ips 主地址的 mac_address %s 不一致", p.MACAddress, primary.MACAddress)
			}
		}
	}
	p.PublicIP = primary.IP
	p.PrefixLen = primary.PrefixLen
	p.Gateway = primary.Gateway
	p.DNS = append([]string(nil), primary.DNS...)
	p.MACAddress = primary.MACAddress
	p.IPCount = len(p.IPs)
	// 主地址固定排第一，作为 eth0 与默认路由网卡。
	ordered := make([]IPConfig, 0, len(p.IPs))
	ordered = append(ordered, primary)
	for i, item := range p.IPs {
		if i != primaryIndex {
			ordered = append(ordered, item)
		}
	}
	p.IPs = ordered
	return nil
}

// validateIPEntry 校验单个公网地址与网卡配置，并把地址、网关、DNS、MAC 归一为规范形式。
func validateIPEntry(item *IPConfig, index int, explicit bool, hostPublicIP string) error {
	ipField, prefixField, gatewayField, macField, dnsField := "public_ip", "prefix_length", "gateway", "mac_address", "dns"
	if explicit {
		base := fmt.Sprintf("ips[%d].", index)
		ipField, prefixField, gatewayField, macField, dnsField = base+"ip", base+"prefix_length", base+"gateway", base+"mac_address", base+"dns"
	}
	ip := net.ParseIP(strings.TrimSpace(item.IP))
	if ip == nil || ip.To4() == nil || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLoopback() {
		return errors.New(ipField + " 必须是有效的公网实例 IPv4")
	}
	ip4 := ip.To4()
	host := net.ParseIP(hostPublicIP)
	if (host != nil && ip4.Equal(host)) || ip4.IsPrivate() || ip4.IsLinkLocalUnicast() {
		return errors.New(ipField + " 不能与宿主机 public_ip 相同，也不能使用私网或链路本地地址")
	}
	item.IP = ip4.String()
	if item.PrefixLen < 1 || item.PrefixLen > 30 {
		return errors.New(prefixField + " 必须在 1-30 之间")
	}
	gw := net.ParseIP(strings.TrimSpace(item.Gateway))
	if gw == nil || gw.To4() == nil {
		return errors.New(gatewayField + " 必须是 IPv4")
	}
	gw4 := gw.To4()
	mask := net.CIDRMask(item.PrefixLen, 32)
	if !(&net.IPNet{IP: ip4.Mask(mask), Mask: mask}).Contains(gw4) {
		return errors.New(gatewayField + " 与实例 IP 不在同一网段")
	}
	item.Gateway = gw4.String()
	mac, err := net.ParseMAC(strings.TrimSpace(item.MACAddress))
	if err != nil || len(mac) != 6 || mac[0]&1 != 0 {
		return errors.New(macField + " 必须是合法的单播 MAC")
	}
	item.MACAddress = mac.String()
	if len(item.DNS) == 0 || len(item.DNS) > 4 {
		return errors.New(dnsField + " 必须提供 1-4 个 IPv4 地址")
	}
	dns := make([]string, 0, len(item.DNS))
	for _, raw := range item.DNS {
		addr := net.ParseIP(strings.TrimSpace(raw))
		if addr == nil || addr.To4() == nil {
			return errors.New(dnsField + " 必须是 IPv4: " + raw)
		}
		dns = append(dns, addr.To4().String())
	}
	item.DNS = dns
	return nil
}

// ipList 返回实例网卡清单，主地址固定在前；旧参数或旧元数据由顶层字段合成单个主地址。
func (p CreateParams) ipList() []IPConfig {
	if len(p.IPs) == 0 {
		return []IPConfig{{
			IP: p.PublicIP, PrefixLen: p.PrefixLen, Gateway: p.Gateway,
			DNS: append([]string(nil), p.DNS...), MACAddress: p.MACAddress, Primary: true,
		}}
	}
	ordered := make([]IPConfig, 0, len(p.IPs))
	foundPrimary := false
	for _, item := range p.IPs {
		if item.Primary {
			ordered = append(ordered, item)
			foundPrimary = true
			break
		}
	}
	if !foundPrimary {
		return append([]IPConfig(nil), p.IPs...)
	}
	for _, item := range p.IPs {
		if !item.Primary {
			ordered = append(ordered, item)
		}
	}
	return ordered
}

func (p CreateParams) CIDR() string { return p.PublicIP + "/" + strconv.Itoa(p.PrefixLen) }

func (c IPConfig) CIDR() string { return c.IP + "/" + strconv.Itoa(c.PrefixLen) }

func (p CreateParams) Marshal() string {
	b, _ := json.Marshal(p)
	return string(b)
}
