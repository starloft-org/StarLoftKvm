package agent

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/starloft/starloft-server-agent/internal/buildinfo"
	"github.com/starloft/starloft-server-agent/internal/config"
	"github.com/starloft/starloft-server-agent/internal/protocol"
	"github.com/starloft/starloft-server-agent/internal/runner"
)

func testLogger() *log.Logger { return log.New(io.Discard, "", 0) }

func testConfig(t *testing.T, serverURL string) config.Config {
	t.Helper()
	return config.Config{
		MasterURL: strings.Replace(serverURL, "http://", "ws://", 1), HostCode: "kvm-01", AgentToken: "token",
		PublicIP: "192.0.2.10", Bridge: "br0", DiskDir: t.TempDir(), ImageDir: t.TempDir(), StateDir: t.TempDir(),
		MaxInstances: 10, HeartbeatSeconds: 5, CreateConcurrency: 1, StopTimeoutSeconds: 90,
	}
}

func receive(t *testing.T, ws *websocket.Conn) (protocol.Message, bool) {
	t.Helper()
	ws.PayloadType = websocket.TextFrame
	var message protocol.Message
	if err := websocket.JSON.Receive(ws, &message); err != nil {
		return protocol.Message{}, false
	}
	return message, true
}

func send(t *testing.T, ws *websocket.Conn, kind string, payload interface{}) bool {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Error(err)
		return false
	}
	message := protocol.Message{Type: kind, Payload: body}
	ws.PayloadType = websocket.TextFrame
	if err := websocket.JSON.Send(ws, message); err != nil {
		return false
	}
	return true
}

// 19：hello 必须带上心跳周期，主控据此计算离线阈值。
func TestHelloCarriesHeartbeatInterval(t *testing.T) {
	helloCh := make(chan protocol.Hello, 1)
	server := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
		message, ok := receive(t, ws)
		if !ok || message.Type != protocol.TypeHello {
			return
		}
		var hello protocol.Hello
		if json.Unmarshal(message.Payload, &hello) == nil {
			helloCh <- hello
		}
		send(t, ws, protocol.TypeHeartbeatAck, protocol.HeartbeatAck{Ts: time.Now().Unix()})
		time.Sleep(200 * time.Millisecond)
	}))
	defer server.Close()

	cfg := testConfig(t, server.URL)
	cfg.HeartbeatSeconds = 17
	agent := New(cfg, runner.New(cfg, mustMetadata(t), testLogger()), testLogger())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = agent.Run(ctx) }()

	select {
	case hello := <-helloCh:
		if hello.HeartbeatIntervalSec != 17 {
			t.Fatalf("hello.heartbeat_interval_sec = %d，期望 17", hello.HeartbeatIntervalSec)
		}
		if hello.AgentVersion != buildinfo.Version || hello.AgentVersion == "1.0.0" {
			t.Fatalf("hello.agent_version = %q，期望当前构建版本 %q", hello.AgentVersion, buildinfo.Version)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("未收到 hello 帧")
	}
}

// 08：重连后先补送未确认回执；收到 cmd_ack 后不再补送。
func TestPendingReceiptsResentAndAcked(t *testing.T) {
	metadata := mustMetadata(t)
	pending := protocol.CommandResult{
		CmdID: "cmd-old", Action: "status", OK: true,
		Data: map[string]interface{}{"instance_no": "srv-old", "state": "running"},
	}
	if err := metadata.SaveReceipt(pending, "srv-old"); err != nil {
		t.Fatal(err)
	}

	received := make(chan protocol.CommandResult, 1)
	server := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
		// hello + 首个心跳之后才是补送的待确认回执。
		for i := 0; i < 2; i++ {
			if _, ok := receive(t, ws); !ok {
				return
			}
		}
		message, ok := receive(t, ws)
		if !ok || message.Type != protocol.TypeCmdResult {
			return
		}
		var result protocol.CommandResult
		if json.Unmarshal(message.Payload, &result) != nil {
			return
		}
		received <- result
		send(t, ws, protocol.TypeCmdAck, protocol.CmdAck{CmdID: result.CmdID})
		time.Sleep(300 * time.Millisecond)
	}))
	defer server.Close()

	cfg := testConfig(t, server.URL)
	agent := New(cfg, runner.New(cfg, metadata, testLogger()), testLogger())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = agent.Run(ctx) }()

	select {
	case result := <-received:
		if result.CmdID != pending.CmdID {
			t.Fatalf("补送回执 cmd_id = %s，期望 %s", result.CmdID, pending.CmdID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("重连后未补送待确认回执")
	}
	if !waitFor(2*time.Second, func() bool { return len(metadata.PendingReceipts()) == 0 }) {
		t.Fatal("收到 cmd_ack 后应标记回执已确认")
	}
}

// 07/08：心跳确认与 cmd_ack 都能被识别，指令照常执行并回执，回执在确认后出队。
func TestHeartbeatAckKeepsConnectionAndCommandRoundTrip(t *testing.T) {
	metadata := mustMetadata(t)
	resultCh := make(chan protocol.CommandResult, 1)
	server := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
		if message, ok := receive(t, ws); !ok || message.Type != protocol.TypeHello {
			return
		}
		// 先持续回心跳确认，再下发一条指令：确认帧被识别后读循环仍在工作。
		go func() {
			for i := 0; i < 3; i++ {
				if !send(t, ws, protocol.TypeHeartbeatAck, protocol.HeartbeatAck{Ts: time.Now().Unix()}) {
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
			send(t, ws, protocol.TypeCommand, protocol.Command{CmdID: "cmd-live", Action: "reset-password", Instance: "srv-live"})
		}()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case <-deadline:
				return
			default:
			}
			message, ok := receive(t, ws)
			if !ok {
				return
			}
			if message.Type != protocol.TypeCmdResult {
				continue
			}
			var result protocol.CommandResult
			if json.Unmarshal(message.Payload, &result) != nil {
				return
			}
			resultCh <- result
			send(t, ws, protocol.TypeCmdAck, protocol.CmdAck{CmdID: result.CmdID})
			time.Sleep(300 * time.Millisecond)
			return
		}
	}))
	defer server.Close()

	cfg := testConfig(t, server.URL)
	runnerInstance := runner.New(cfg, metadata, testLogger())
	agent := New(cfg, runnerInstance, testLogger())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = agent.Run(ctx) }()

	select {
	case result := <-resultCh:
		if result.CmdID != "cmd-live" {
			t.Fatalf("回执 cmd_id = %s", result.CmdID)
		}
		if result.Error == "" {
			t.Fatalf("reset-password 应返回不支持: %+v", result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("收到心跳确认后仍应能处理指令")
	}
	if !waitFor(2*time.Second, func() bool { return len(metadata.PendingReceipts()) == 0 }) {
		t.Fatal("指令回执确认后应出队")
	}
}

// 07：收到确认或连接稳定超过 10 秒后退避重置为 2 秒。
func TestNextBackoff(t *testing.T) {
	if got := nextBackoff(true, 0, 60*time.Second); got != backoffInitial {
		t.Fatalf("收到确认后应重置为 %v，实际 %v", backoffInitial, got)
	}
	if got := nextBackoff(false, 11*time.Second, 60*time.Second); got != backoffInitial {
		t.Fatalf("连接稳定超过 10 秒应重置，实际 %v", got)
	}
	if got := nextBackoff(false, time.Second, backoffInitial); got != 2*backoffInitial {
		t.Fatalf("未稳定时应指数退避，实际 %v", got)
	}
	if got := nextBackoff(false, time.Second, 40*time.Second); got != backoffMax {
		t.Fatalf("退避上限应为 %v，实际 %v", backoffMax, got)
	}
}

func mustMetadata(t *testing.T) *runner.Metadata {
	t.Helper()
	metadata, err := runner.NewMetadata(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return metadata
}

func waitFor(timeout time.Duration, condition func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return condition()
}
