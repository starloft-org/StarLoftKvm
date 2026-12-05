package runner

import (
	"encoding/json"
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
		"chpasswd:\n  expire: false\n  users:\n    - name: " + quote(p.Username) + "\n      password: " + quote(p.Password) + "\n      type: text\n"
}

func metaData(p CreateParams) string {
	return "instance-id: " + quote(p.InstanceNo) + "\nlocal-hostname: " + quote(p.Hostname) + "\n"
}

func networkConfig(p CreateParams) string {
	var b strings.Builder
	b.WriteString("version: 2\nethernets:\n  eth0:\n    match:\n      macaddress: ")
	b.WriteString(quote(strings.ToLower(p.MACAddress)))
	b.WriteString("\n    set-name: eth0\n    addresses: [")
	b.WriteString(quote(p.CIDR()))
	b.WriteString("]\n    routes:\n      - to: default\n        via: ")
	b.WriteString(quote(p.Gateway))
	b.WriteString("\n    nameservers:\n      addresses: [")
	for i, dns := range p.DNS {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(quote(dns))
	}
	b.WriteString("]\n")
	return b.String()
}
