package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"sync"
	"time"

	"golang.org/x/net/websocket"

	"github.com/starloft/starloft-server-agent/internal/config"
	"github.com/starloft/starloft-server-agent/internal/protocol"
	"github.com/starloft/starloft-server-agent/internal/runner"
)

type Agent struct {
	cfg    config.Config
	runner *runner.Runner
	logger *log.Logger
}

func New(cfg config.Config, runner *runner.Runner, logger *log.Logger) *Agent {
	return &Agent{cfg: cfg, runner: runner, logger: logger}
}

func (a *Agent) Run(ctx context.Context) error {
	backoff := 2 * time.Second
	for {
		err := a.connect(ctx)
		if ctx.Err() != nil {
			return nil
		}
		a.logger.Printf("主控连接断开: %v；%s 后重连", err, backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		if backoff < 60*time.Second {
			backoff *= 2
			if backoff > 60*time.Second {
				backoff = 60 * time.Second
			}
		}
	}
}

func (a *Agent) connect(ctx context.Context) error {
	u, err := url.Parse(a.cfg.MasterURL)
	if err != nil {
		return err
	}
	// host_code 由主控按查询参数读取；token 只走 Authorization 头，不进 URL 与访问日志。
	u.RawQuery = url.Values{"host_code": {a.cfg.HostCode}}.Encode()
	wsCfg, err := websocket.NewConfig(u.String(), "http://localhost/")
	if err != nil {
		return err
	}
	wsCfg.Header = http.Header{"Authorization": []string{"Bearer " + a.cfg.AgentToken}}
	wsCfg.Dialer = &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	conn, err := websocket.DialConfig(wsCfg)
	if err != nil {
		return fmt.Errorf("WebSocket 接入: %w", err)
	}
	defer conn.Close()
	ws := conn
	ws.PayloadType = websocket.TextFrame
	hostname, _ := osHostname()
	stats := a.runner.HostStats()
	hello := protocol.Hello{
		AgentVersion: "1.0.0", Hostname: hostname, PublicIP: a.cfg.PublicIP,
		CPUCores: runtime.NumCPU(), MemMB: stats.MemTotalMB, DiskGB: stats.DiskTotalGB,
		MaxInstances: a.cfg.MaxInstances, Hypervisor: "KVM/QEMU (libvirt/virsh)",
	}
	var writeMu sync.Mutex
	send := func(kind string, payload interface{}) error {
		body, err := json.Marshal(protocol.Message{Type: kind, Payload: mustJSON(payload)})
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = ws.SetWriteDeadline(time.Now().Add(15 * time.Second))
		_, err = ws.Write(append(body, '\n'))
		return err
	}
	if err := send("hello", hello); err != nil {
		return err
	}
	if err := send("heartbeat", stats); err != nil {
		return err
	}
	a.logger.Printf("已连接主控 host=%s bridge=%s", a.cfg.HostCode, a.cfg.Bridge)
	connectionCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errCh := make(chan error, 2)
	go func() {
		ticker := time.NewTicker(a.cfg.Heartbeat())
		defer ticker.Stop()
		for {
			select {
			case <-connectionCtx.Done():
				errCh <- nil
				return
			case <-ticker.C:
				if err := send("heartbeat", a.runner.HostStats()); err != nil {
					errCh <- err
					return
				}
			}
		}
	}()
	go func() {
		// 读超时只在空闲时生效：主控没有指令时靠心跳维持连接，超过两个心跳周期加 30 秒
		// 仍收不到任何帧（含 pong）即视为断线重连。
		_ = ws.SetReadDeadline(time.Now().Add(2*a.cfg.Heartbeat() + 30*time.Second))
		decoder := json.NewDecoder(ws)
		for {
			var message protocol.Message
			if err := decoder.Decode(&message); err != nil {
				errCh <- err
				return
			}
			_ = ws.SetReadDeadline(time.Now().Add(2*a.cfg.Heartbeat() + 30*time.Second))
			if message.Type != "command" {
				continue
			}
			var cmd protocol.Command
			if err := json.Unmarshal(message.Payload, &cmd); err != nil {
				a.logger.Printf("忽略无效指令: %v", err)
				continue
			}
			go func() {
				timeout := 3 * time.Minute
				if cmd.Action == "create" || cmd.Action == "reinstall" {
					timeout = 20 * time.Minute
				} else if cmd.Action == "pull-image" {
					timeout = 60 * time.Minute
				}
				commandCtx, commandCancel := context.WithTimeout(ctx, timeout)
				defer commandCancel()
				result := a.runner.Execute(commandCtx, cmd)
				if result.Error != "" {
					a.logger.Printf("指令失败 action=%s instance=%s cmd=%s err=%s", cmd.Action, cmd.Instance, cmd.CmdID, result.Error)
				}
				if err := send("cmd_result", result); err != nil {
					a.logger.Printf("回执发送失败 cmd=%s err=%v；等待主控补发后返回本地缓存", cmd.CmdID, err)
				}
			}()
		}
	}()
	select {
	case err := <-errCh:
		if err == nil || errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	case <-ctx.Done():
		return nil
	}
}

func mustJSON(v interface{}) json.RawMessage {
	body, _ := json.Marshal(v)
	return body
}
