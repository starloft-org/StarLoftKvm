package runner

import (
	"net"
	"strconv"
	"strings"

	"github.com/starloft/starloft-server-agent/internal/protocol"
)

// dataDiskName 返回第 index 块数据盘的稳定文件名（从 1 开始）。
func dataDiskName(index int) string {
	return "data-" + strconv.Itoa(index) + ".qcow2"
}

// instanceDisks 返回实例实际交付的磁盘清单：系统盘在前，数据盘按序在后。
func (p CreateParams) instanceDisks() []protocol.DeliveredDisk {
	disks := []protocol.DeliveredDisk{{Name: instanceDiskName, Role: "system", SizeGB: p.DiskGB}}
	for i, size := range p.DataDisks {
		disks = append(disks, protocol.DeliveredDisk{Name: dataDiskName(i + 1), Role: "data", SizeGB: size})
	}
	return disks
}

// resourcesForParams 由实例元数据推导实际交付清单；数据不完整时返回 nil，不上报虚假清单。
func resourcesForParams(p CreateParams) *protocol.DeliveredResources {
	disks := p.instanceDisks()
	for _, disk := range disks {
		if disk.SizeGB <= 0 {
			return nil
		}
	}
	ips := make([]protocol.DeliveredIP, 0, len(p.IPs)+1)
	primaryCount := 0
	for _, item := range p.ipList() {
		ip := net.ParseIP(strings.TrimSpace(item.IP))
		if ip == nil || ip.To4() == nil {
			return nil
		}
		mac, err := net.ParseMAC(strings.TrimSpace(item.MACAddress))
		if err != nil || len(mac) != 6 || mac[0]&1 != 0 {
			return nil
		}
		if item.Primary {
			primaryCount++
		}
		ips = append(ips, protocol.DeliveredIP{IP: ip.To4().String(), MACAddress: mac.String(), Primary: item.Primary})
	}
	if len(ips) == 0 || primaryCount != 1 {
		return nil
	}
	return &protocol.DeliveredResources{Disks: disks, IPs: ips}
}
