package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func validConfig() Config {
	return Config{MasterURL: "wss://example.com/api/v1/server/agent/ws", HostCode: "kvm-01", AgentToken: "secret", PublicIP: "192.0.2.10", Bridge: "br-public", DiskDir: "/var/lib/starloft/instances", ImageDir: "/var/lib/starloft/images", StateDir: "/var/lib/starloft/state", MaxInstances: 20, HeartbeatSeconds: 15, CreateConcurrency: 1, StopTimeoutSeconds: 90}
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
