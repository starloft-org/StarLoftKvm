package runner

import (
	"encoding/json"
	"strconv"
	"strings"
)

func quote(value string) string {
	body, _ := json.Marshal(value)
	return string(body)
}

func userData(p CreateParams) string {
	return "#cloud-config\n" +
		"hostname: " + quote(p.Hostname) + "\n" +
		"fqdn: " + quote(p.Hostname) + "\n" +
		"manage_etc_hosts: true\n" +
		"ssh_pwauth: true\n" +
		"disable_root: false\n" +
		"chpasswd:\n  expire: false\n  users:\n    - name: " + quote(p.Username) + "\n      password: " + quote(p.Password) + "\n      type: text\n" +
		// cloud-init < 22.3（Debian 10/11、CentOS 7 等）不认识 users，只认旧版 list；
		// 新版 cloud-init 仍兼容 list（仅 deprecation 提示），所以两段都写，保证新旧镜像都能设置密码。
		"  list: " + quote(p.Username+":"+p.Password+"\n")
}

func metaData(p CreateParams) string {
	return "instance-id: " + quote(p.InstanceNo) + "\nlocal-hostname: " + quote(p.Hostname) + "\n"
}

// networkConfig 按 MAC 为每个公网地址生成一张网卡（eth0、eth1…）；
// 仅主网卡配置默认路由与 DNS，其余网卡只配置地址。
func networkConfig(p CreateParams) string {
	var b strings.Builder
	b.WriteString("version: 2\nethernets:\n")
	for i, item := range p.ipList() {
		name := "eth" + strconv.Itoa(i)
		b.WriteString("  " + name + ":\n    match:\n      macaddress: ")
		b.WriteString(quote(strings.ToLower(item.MACAddress)))
		b.WriteString("\n    set-name: " + name + "\n    addresses: [")
		b.WriteString(quote(item.CIDR()))
		b.WriteString("]\n")
		if item.Primary || i == 0 {
			b.WriteString("    routes:\n      - to: 0.0.0.0/0\n        via: ")
			b.WriteString(quote(item.Gateway))
			b.WriteString("\n    nameservers:\n      addresses: [")
			for j, dns := range item.DNS {
				if j > 0 {
					b.WriteString(", ")
				}
				b.WriteString(quote(dns))
			}
			b.WriteString("]\n")
		}
	}
	return b.String()
}
