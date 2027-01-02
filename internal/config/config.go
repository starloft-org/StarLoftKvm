package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

type Config struct {
	MasterURL          string `json:"master_url"`
	HostCode           string `json:"host_code"`
	AgentToken         string `json:"agent_token"`
	PublicIP           string `json:"public_ip"`
	Bridge             string `json:"bridge"`
	DiskDir            string `json:"disk_dir"`
	ImageDir           string `json:"image_dir"`
	StateDir           string `json:"state_dir"`
	MaxInstances       int    `json:"max_instances"`
	HeartbeatSeconds   int    `json:"heartbeat_seconds"`
	CreateConcurrency  int    `json:"create_concurrency"`
	StopTimeoutSeconds int    `json:"stop_timeout_seconds"`
}

var hostCodePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)

// MasterDomain 被控端只允许连接 StarLoft 主控域名（含其子域）；主控地址已锁定，不能指向其它域名。
const MasterDomain = "starloft.cn"

func Load(path string) (Config, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("读取配置: %w", err)
	}
	var c Config
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("解析配置: %w", err)
	}
	if err := validateMasterURL(c.MasterURL); err != nil {
		return Config{}, err
	}
	if !hostCodePattern.MatchString(c.HostCode) {
		return Config{}, errors.New("host_code 只能包含字母、数字、点、下划线和连字符，最长 63 字符")
	}
	if strings.TrimSpace(c.AgentToken) == "" {
		return Config{}, errors.New("agent_token 不能为空")
	}
	if net.ParseIP(c.PublicIP) == nil || net.ParseIP(c.PublicIP).To4() == nil {
		return Config{}, errors.New("public_ip 必须是宿主机独立配置的 IPv4 地址")
	}
	if !hostCodePattern.MatchString(c.Bridge) {
		return Config{}, errors.New("bridge 格式无效")
	}
	for name, value := range map[string]string{"disk_dir": c.DiskDir, "image_dir": c.ImageDir, "state_dir": c.StateDir} {
		if !strings.HasPrefix(value, "/") || strings.ContainsRune(value, '\x00') {
			return Config{}, fmt.Errorf("%s 必须是绝对路径", name)
		}
	}
	if c.MaxInstances <= 0 || c.MaxInstances > 10000 {
		return Config{}, errors.New("max_instances 必须在 1-10000 之间")
	}
	if c.HeartbeatSeconds < 5 || c.HeartbeatSeconds > 60 {
		return Config{}, errors.New("heartbeat_seconds 必须在 5-60 之间")
	}
	if c.CreateConcurrency < 1 || c.CreateConcurrency > 8 {
		return Config{}, errors.New("create_concurrency 必须在 1-8 之间")
	}
	if c.StopTimeoutSeconds < 1 || c.StopTimeoutSeconds > 3600 {
		return Config{}, errors.New("stop_timeout_seconds 必须在 1-3600 之间")
	}
	return c, nil
}

// validateMasterURL 校验主控地址：必须 wss://、无查询参数/凭据，且主机名属于 starloft.cn。
func validateMasterURL(raw string) error {
	if !strings.HasPrefix(raw, "wss://") {
		return errors.New("master_url 必须使用 wss://")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("master_url 无效，不能带查询参数或凭据")
	}
	host := strings.ToLower(u.Hostname())
	if host != MasterDomain && !strings.HasSuffix(host, "."+MasterDomain) {
		return fmt.Errorf("master_url 的主控域名必须属于 %s（已锁定），当前为 %q", MasterDomain, host)
	}
	return nil
}

// Heartbeat 心跳发送周期。主控据此计算离线阈值 max(90s, 3*interval+30s)。
func (c Config) Heartbeat() time.Duration { return time.Duration(c.HeartbeatSeconds) * time.Second }
func (c Config) StopTimeout() time.Duration {
	return time.Duration(c.StopTimeoutSeconds) * time.Second
}
