package protocol

import "encoding/json"

type Message struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

type Hello struct {
	AgentVersion string `json:"agent_version"`
	Hostname     string `json:"hostname"`
	PublicIP     string `json:"public_ip"`
	CPUCores     int    `json:"cpu_cores"`
	MemMB        int64  `json:"mem_mb"`
	DiskGB       int64  `json:"disk_gb"`
	MaxInstances int    `json:"max_instances"`
	Hypervisor   string `json:"hypervisor"`
}

type InstanceState struct {
	InstanceNo string `json:"instance_no"`
	State      string `json:"state"`
	PublicIP   string `json:"public_ip,omitempty"`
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
