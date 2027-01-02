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

// UsageMetrics 是宿主机或单个实例一次采样的用量指标。
// 磁盘与网络同时保留累计字节/次数（便于核对）和采样区间速率（便于展示）。
type UsageMetrics struct {
	CPUUsage       float64 `json:"cpu_usage"`
	MemUsedMB      int64   `json:"mem_used_mb"`
	MemTotalMB     int64   `json:"mem_total_mb"`
	DiskReadBytes  int64   `json:"disk_read_bytes"`
	DiskWriteBytes int64   `json:"disk_write_bytes"`
	DiskReadOps    int64   `json:"disk_read_ops"`
	DiskWriteOps   int64   `json:"disk_write_ops"`
	DiskReadBps    float64 `json:"disk_read_bps"`
	DiskWriteBps   float64 `json:"disk_write_bps"`
	DiskReadIops   float64 `json:"disk_read_iops"`
	DiskWriteIops  float64 `json:"disk_write_iops"`
	NetRxBytes     int64   `json:"net_rx_bytes"`
	NetTxBytes     int64   `json:"net_tx_bytes"`
	NetRxBps       float64 `json:"net_rx_bps"`
	NetTxBps       float64 `json:"net_tx_bps"`
}

// HostUsage 是宿主机级用量采样。
type HostUsage struct {
	UsageMetrics
}

// InstanceUsage 是单个实例的用量采样。
type InstanceUsage struct {
	InstanceNo string `json:"instance_no"`
	UsageMetrics
}

// ActionUsageQuery 是主控按需读取被控端本地用量历史的指令。
const ActionUsageQuery = "usage-query"

// UsageQuery 是主控查询本地用量历史的参数；scope=host 或 instance，from/to 为 Unix 秒。
type UsageQuery struct {
	Scope      string `json:"scope"`
	InstanceNo string `json:"instance_no,omitempty"`
	From       int64  `json:"from"`
	To         int64  `json:"to"`
	Live       bool   `json:"live,omitempty"`
}

// StoredHostUsage 是被控端本地保存的一条宿主机用量。
type StoredHostUsage struct {
	Timestamp int64 `json:"timestamp"`
	UsageMetrics
}

// StoredInstanceUsage 是被控端本地保存的一条实例用量。
type StoredInstanceUsage struct {
	Timestamp  int64  `json:"timestamp"`
	InstanceNo string `json:"instance_no"`
	UsageMetrics
}

// UsageQueryResult 是 usage-query 指令的回执数据。
type UsageQueryResult struct {
	Host      []StoredHostUsage     `json:"host,omitempty"`
	Instances []StoredInstanceUsage `json:"instances,omitempty"`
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
