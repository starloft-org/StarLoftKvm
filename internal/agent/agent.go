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
	"sync/atomic"
	"time"

	"golang.org/x/net/websocket"

	"github.com/starloft/starloft-server-agent/internal/buildinfo"
	"github.com/starloft/starloft-server-agent/internal/config"
	"github.com/starloft/starloft-server-agent/internal/protocol"
	"github.com/starloft/starloft-server-agent/internal/runner"
)

const (
	// backoffInitial 是连接稳定后的重连间隔（契约 P1：稳定后回到 2 秒）。
	backoffInitial = 2 * time.Second
	backoffMax     = 60 * time.Second
	// stableAfter 表示连接维持超过该时长也视为稳定，下次断线从初始间隔重连。
	stableAfter = 10 * time.Second
	// readIdleFactor / readIdleExtra 决定读超时：容忍空闲 2 个心跳周期 + 30 秒，
	// 任何成功解码的帧（含 heartbeat_ack）都会刷新。
	readIdleFactor = 2
	readIdleExtra  = 30 * time.Second
)

type Agent struct {
	cfg    config.Config
	runner *runner.Runner
	logger *log.Logger

	// states 缓存最近一次实例状态快照，心跳直接发送它，不等待状态采集。
	states atomic.Value
}

func New(cfg config.Config, runner *runner.Runner, logger *log.Logger) *Agent {
	a := &Agent{cfg: cfg, runner: runner, logger: logger}
	a.states.Store([]protocol.InstanceState{})
	return a
}

// HostStats 返回最近一次采集的实例状态快照。
func (a *Agent) instanceSnapshot() []protocol.InstanceState {
	states, _ := a.states.Load().([]protocol.InstanceState)
	if states == nil {
		return []protocol.InstanceState{}
	}
	return states
}

func (a *Agent) readTimeout() time.Duration {
	return time.Duration(readIdleFactor)*a.cfg.Heartbeat() + readIdleExtra
}

func (a *Agent) Run(ctx context.Context) error {
	// 用量采集独立于主控连接：断线期间仍按计划写入本地，主控访问时再按需读取。
	go a.collectUsage(ctx)
	backoff := backoffInitial
	for {
		startedAt := time.Now()
		stable, err := a.connect(ctx)
		if ctx.Err() != nil {
			return nil
		}
		backoff = nextBackoff(stable, time.Since(startedAt), backoff)
		a.logger.Printf("主控连接断开: %v；%s 后重连", err, backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
	}
}

// nextBackoff 计算下一次重连间隔：收到主控确认帧或连接已稳定超过 10 秒时回到初始 2 秒，
// 否则指数退避到上限 60 秒。
func nextBackoff(stable bool, elapsed, current time.Duration) time.Duration {
	if stable || elapsed >= stableAfter {
		return backoffInitial
	}
	next := current * 2
	if next < backoffInitial {
		next = backoffInitial
	}
	if next > backoffMax {
		next = backoffMax
	}
	return next
}

// connect 建立一次连接并服务到断开。返回值 stable 表示本次连接已收到主控确认帧，
// 调用方据此把重连间隔重置为初始值。
func (a *Agent) connect(ctx context.Context) (bool, error) {
	u, err := url.Parse(a.cfg.MasterURL)
	if err != nil {
		return false, err
	}
	// host_code 由主控按查询参数读取；token 只走 Authorization 头，不进 URL 与访问日志。
	u.RawQuery = url.Values{"host_code": {a.cfg.HostCode}}.Encode()
	wsCfg, err := websocket.NewConfig(u.String(), "http://localhost/")
	if err != nil {
		return false, err
	}
	wsCfg.Header = http.Header{"Authorization": []string{"Bearer " + a.cfg.AgentToken}}
	wsCfg.Dialer = &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	conn, err := websocket.DialConfig(wsCfg)
	if err != nil {
		return false, fmt.Errorf("WebSocket 接入: %w", err)
	}
	defer conn.Close()
	ws := conn
	ws.PayloadType = websocket.TextFrame
	hostname, _ := osHostname()
	stats := a.runner.HostStats()
	hello := protocol.Hello{
		AgentVersion: buildinfo.Version, Hostname: hostname, PublicIP: a.cfg.PublicIP,
		CPUCores: runtime.NumCPU(), MemMB: stats.MemTotalMB, DiskGB: stats.DiskTotalGB,
		MaxInstances: a.cfg.MaxInstances, Hypervisor: "KVM/QEMU (libvirt/virsh)",
		HeartbeatIntervalSec: a.cfg.HeartbeatSeconds,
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
	if err := send(protocol.TypeHello, hello); err != nil {
		return false, err
	}
	if err := send(protocol.TypeHeartbeat, a.heartbeatFrame(stats)); err != nil {
		return false, err
	}
	// P2：重连后先补送所有未确认回执，主控按 cmd_id 幂等去重。
	a.resendPending(send)
	a.logger.Printf("已连接主控 host=%s bridge=%s", a.cfg.HostCode, a.cfg.Bridge)

	var stable atomic.Bool
	connectionCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errCh := make(chan error, 3)

	// 实例状态采集独立于心跳上报：并发采集 + 单台超时，慢查询不阻塞心跳。
	go a.collectStates(connectionCtx)
	go func() {
		ticker := time.NewTicker(a.cfg.Heartbeat())
		defer ticker.Stop()
		for {
			select {
			case <-connectionCtx.Done():
				errCh <- nil
				return
			case <-ticker.C:
				if err := send(protocol.TypeHeartbeat, a.heartbeatFrame(a.runner.HostStats())); err != nil {
					errCh <- err
					return
				}
			}
		}
	}()
	go func() {
		decoder := json.NewDecoder(ws)
		for {
			// 任何成功解码的帧都会走到下一轮循环，等价于“收到帧即刷新读期限”。
			_ = ws.SetReadDeadline(time.Now().Add(a.readTimeout()))
			var message protocol.Message
			if err := decoder.Decode(&message); err != nil {
				errCh <- err
				return
			}
			switch message.Type {
			case protocol.TypeHeartbeatAck, protocol.TypeCmdAck:
				// 主控确认帧说明链路双向可用，可作为连接稳定的依据。
				stable.Store(true)
				if message.Type == protocol.TypeCmdAck {
					var ack protocol.CmdAck
					if err := json.Unmarshal(message.Payload, &ack); err != nil || ack.CmdID == "" {
						a.logger.Printf("忽略无效 cmd_ack: %v", err)
						continue
					}
					// 回执已确认，不再补送；保留本地内容供实例删除后重放。
					a.runner.AckReceipt(ack.CmdID)
				}
			case protocol.TypeCommand:
				var cmd protocol.Command
				if err := json.Unmarshal(message.Payload, &cmd); err != nil {
					a.logger.Printf("忽略无效指令: %v", err)
					continue
				}
				go a.executeCommand(ctx, cmd, send)
			default:
				continue
			}
		}
	}()
	select {
	case err := <-errCh:
		if err == nil || errors.Is(err, context.Canceled) {
			return stable.Load(), nil
		}
		return stable.Load(), err
	case <-ctx.Done():
		return stable.Load(), nil
	}
}

func (a *Agent) heartbeatFrame(stats protocol.Heartbeat) protocol.Heartbeat {
	stats.Instances = a.instanceSnapshot()
	return stats
}

// executeCommand 执行单条指令。回执由 runner.Execute 持久化为待确认回执，
// 发送失败时不会丢：重连后由 resendPending 补送。
func (a *Agent) executeCommand(ctx context.Context, cmd protocol.Command, send func(string, interface{}) error) {
	timeout := 3 * time.Minute
	switch cmd.Action {
	case "create", "reinstall":
		timeout = 20 * time.Minute
	case "pull-image":
		timeout = 60 * time.Minute
	}
	commandCtx, commandCancel := context.WithTimeout(ctx, timeout)
	defer commandCancel()
	result := a.runner.Execute(commandCtx, cmd)
	if result.Error != "" {
		a.logger.Printf("指令失败 action=%s instance=%s cmd=%s err=%s", cmd.Action, cmd.Instance, cmd.CmdID, result.Error)
	}
	if err := send(protocol.TypeCmdResult, result); err != nil {
		a.logger.Printf("回执发送失败 cmd=%s err=%v；重连后补送", cmd.CmdID, err)
	}
}

// resendPending 补送所有待确认回执，并使用原 cmd_id 让主控去重。
func (a *Agent) resendPending(send func(string, interface{}) error) {
	pending := a.runner.PendingReceipts()
	if len(pending) == 0 {
		return
	}
	a.logger.Printf("补送未确认回执 %d 条", len(pending))
	for _, body := range pending {
		var result protocol.CommandResult
		if err := json.Unmarshal(body, &result); err != nil || result.CmdID == "" {
			continue
		}
		if err := send(protocol.TypeCmdResult, result); err != nil {
			a.logger.Printf("补送回执失败 cmd=%s err=%v", result.CmdID, err)
			return
		}
	}
}

// collectStates 周期性刷新实例状态快照，采集超时不会影响心跳发送。
func (a *Agent) collectStates(ctx context.Context) {
	refresh := func() {
		collectCtx, cancel := context.WithTimeout(ctx, 3*a.cfg.Heartbeat())
		defer cancel()
		a.states.Store(a.runner.InstanceStates(collectCtx))
	}
	refresh()
	ticker := time.NewTicker(a.cfg.Heartbeat())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			refresh()
		}
	}
}

// collectUsage 在每个 5 分钟边界采集宿主机与全部实例并写入本地用量文件。
func (a *Agent) collectUsage(ctx context.Context) {
	for {
		timer := time.NewTimer(runner.NextFiveMinuteDelay(time.Now()))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		now := time.Now()
		collectCtx, cancel := context.WithTimeout(ctx, 50*time.Second)
		err := a.runner.RecordUsage(collectCtx, now)
		cancel()
		if err != nil {
			a.logger.Printf("用量采集保存失败: %v", err)
		}
	}
}

func mustJSON(v interface{}) json.RawMessage {
	body, _ := json.Marshal(v)
	return body
}
