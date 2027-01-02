package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func validConfig() Config {
	return Config{MasterURL: "wss://api.starloft.cn/api/v1/server/agent/ws", HostCode: "kvm-01", AgentToken: "secret", PublicIP: "192.0.2.10", Bridge: "br-public", DiskDir: "/home/instance", ImageDir: "/home/images", StateDir: "/home/agent/state", MaxInstances: 20, HeartbeatSeconds: 15, CreateConcurrency: 1, StopTimeoutSeconds: 90}
}

func TestLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body, _ := json.Marshal(validConfig())
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatalf("合法配置被拒绝: %v", err)
	}
}

func TestRejectsInvalidMasterURL(t *testing.T) {
	cfg := validConfig()
	cfg.MasterURL = "https://example.com/ws"
	path := filepath.Join(t.TempDir(), "config.json")
	body, _ := json.Marshal(cfg)
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("非 WebSocket 地址应被拒绝")
	}
}

func TestMasterURLDomainLockedToStarloft(t *testing.T) {
	cases := []struct {
		url    string
		wantOK bool
	}{
		{"wss://api.starloft.cn/api/v1/server/agent/ws", true},
		{"wss://starloft.cn/api/v1/server/agent/ws", true},
		{"wss://example.com/api/v1/server/agent/ws", false},
		{"wss://api.starloft.cn.evil.com/api/v1/server/agent/ws", false},
		{"wss://evil-starloft.cn/api/v1/server/agent/ws", false},
		{"ws://api.starloft.cn/api/v1/server/agent/ws", false},
	}
	for _, tc := range cases {
		cfg := validConfig()
		cfg.MasterURL = tc.url
		path := filepath.Join(t.TempDir(), "config.json")
		body, _ := json.Marshal(cfg)
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
		_, err := Load(path)
		if tc.wantOK && err != nil {
			t.Errorf("master_url=%q 应接受: %v", tc.url, err)
		}
		if !tc.wantOK && err == nil {
			t.Errorf("master_url=%q 应被拒绝（主控域名锁定 starloft.cn）", tc.url)
		}
	}
}

// 19：心跳周期只允许 5-60 秒，与主控离线阈值 max(90s, 3*interval+30s) 对齐。
func TestHeartbeatSecondsRange(t *testing.T) {
	cases := []struct {
		seconds int
		wantErr bool
	}{
		{seconds: 4, wantErr: true},
		{seconds: 5, wantErr: false},
		{seconds: 15, wantErr: false},
		{seconds: 60, wantErr: false},
		{seconds: 61, wantErr: true},
	}
	for _, item := range cases {
		cfg := validConfig()
		cfg.HeartbeatSeconds = item.seconds
		path := filepath.Join(t.TempDir(), "config.json")
		body, _ := json.Marshal(cfg)
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
		_, err := Load(path)
		if item.wantErr && err == nil {
			t.Errorf("heartbeat_seconds=%d 应被拒绝", item.seconds)
		}
		if !item.wantErr && err != nil {
			t.Errorf("heartbeat_seconds=%d 应被接受: %v", item.seconds, err)
		}
	}
}
