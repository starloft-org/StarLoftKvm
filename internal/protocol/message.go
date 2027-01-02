package protocol

import "encoding/json"

// 帧类型。主控与被控端共用；除 command 外，读循环收到的其他已解码帧都只视为链路存活。
const (
	TypeHello        = "hello"
	TypeHeartbeat    = "heartbeat"
	TypeHeartbeatAck = "heartbeat_ack"
	TypeCommand      = "command"
	TypeCmdResult    = "cmd_result"
	TypeCmdAck       = "cmd_ack"
)

type Message struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

type Hello struct {
	AgentVersion         string `json:"agent_version"`
	Hostname             string `json:"hostname"`
	PublicIP             string `json:"public_ip"`
	CPUCores             int    `json:"cpu_cores"`
	MemMB                int64  `json:"mem_mb"`
	DiskGB               int64  `json:"disk_gb"`
	MaxInstances         int    `json:"max_instances"`
	Hypervisor           string `json:"hypervisor"`
	HeartbeatIntervalSec int    `json:"heartbeat_interval_sec"`
}

type InstanceState struct {
	InstanceNo string `json:"instance_no"`
	State      string `json:"state"`
	PublicIP   string `json:"public_ip,omitempty"`
	// Resources 是由实例元数据推导的实际交付清单；没有清单的历史实例不带该字段。
	Resources *DeliveredResources `json:"resources,omitempty"`
}

// DeliveredDisk 是实例实际创建的一块磁盘。
type DeliveredDisk struct {
	Name   string `json:"name"`
	Role   string `json:"role"`
	SizeGB int64  `json:"size_gb"`
}

// DeliveredIP 是实例实际配置的一个公网地址与网卡 MAC。
type DeliveredIP struct {
	IP         string `json:"ip"`
	MACAddress string `json:"mac_address"`
	Primary    bool   `json:"primary"`
}

// DeliveredResources 是 create 成功回执、status 回执与心跳共用的实际交付清单。
type DeliveredResources struct {
	Disks []DeliveredDisk `json:"disks"`
	IPs   []DeliveredIP   `json:"ips"`
}

type Heartbeat struct {
	Timestamp   int64           `json:"ts"`
	CPUUsage    float64         `json:"cpu_usage"`
	MemTotalMB  int64           `json:"mem_total_mb"`
	MemUsedMB   int64           `json:"mem_used_mb"`
	DiskTotalGB int64           `json:"disk_total_gb"`
	DiskUsedGB  int64           `json:"disk_used_gb"`
	Instances   []InstanceState `json:"instances"`
}

// HeartbeatAck 主控收到 heartbeat 后的确认帧。
type HeartbeatAck struct {
	Ts int64 `json:"ts"`
}

// CmdAck 主控收到 cmd_result 后的确认帧；被控端据此删除待确认回执。
type CmdAck struct {
	CmdID string `json:"cmd_id"`
}

type Command struct {
	CmdID    string          `json:"cmd_id"`
	Action   string          `json:"action"`
	Instance string          `json:"instance"`
	Params   json.RawMessage `json:"params"`
}

type CommandResult struct {
	CmdID  string      `json:"cmd_id"`
	Action string      `json:"action"`
	OK     bool        `json:"ok"`
	Error  string      `json:"error,omitempty"`
	Data   interface{} `json:"data"`
}
