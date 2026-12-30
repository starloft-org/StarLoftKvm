package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/starloft/starloft-server-agent/internal/config"
	"github.com/starloft/starloft-server-agent/internal/protocol"
)

type Runner struct {
	cfg        config.Config
	metadata   *Metadata
	logger     *log.Logger
	locks      sync.Map
	imageLocks sync.Map
	createCh   chan struct{}
}

func New(cfg config.Config, metadata *Metadata, logger *log.Logger) *Runner {
	return &Runner{cfg: cfg, metadata: metadata, logger: logger, createCh: make(chan struct{}, cfg.CreateConcurrency)}
}

// Execute 执行一条主控指令。返回值必须经 defer 修正后再返回：Go 在求值返回值
// 之后就拷贝结果，defer 里对具名返回值之外的结构体所做的修改会丢失。
func (r *Runner) Execute(ctx context.Context, cmd protocol.Command) (result protocol.CommandResult) {
	result = protocol.CommandResult{CmdID: cmd.CmdID, Action: cmd.Action, Data: map[string]interface{}{}}
	if !idPattern.MatchString(cmd.CmdID) || cmd.Instance != "" && !instancePattern.MatchString(cmd.Instance) {
		result.Error = "cmd_id 或 instance 格式无效"
		return result
	}
	if cmd.Action == "sync" {
		if cmd.Instance != "" {
			result.Error = "sync 指令不需要 instance"
			return result
		}
		result.Data = map[string]interface{}{"instances": r.Instances()}
		result.OK = true
		return result
	}
	if cmd.Action == "pull-image" {
		if cmd.Instance != "" {
			result.Error = "pull-image 指令不需要 instance"
			return result
		}
		if cached, ok := r.metadata.CachedResult(cmd.CmdID); ok {
			var cachedResult protocol.CommandResult
			if json.Unmarshal(cached, &cachedResult) == nil {
				return cachedResult
			}
		}
		result.Data, result.Error = r.pullImage(ctx, cmd)
		result.OK = result.Error == ""
		if body, err := json.Marshal(result); err == nil {
			if err := r.metadata.SaveResult(cmd.CmdID, body); err != nil {
				r.logger.Printf("保存指令回执失败 cmd=%s: %v", cmd.CmdID, err)
			}
		}
		return result
	}
	if cmd.Instance == "" {
		result.Error = "缺少 instance"
		return result
	}
	if cmd.Action != "create" && cmd.Action != "delete" {
		if _, err := r.metadata.Instance(cmd.Instance); err != nil {
			result.Error = "实例不属于本 Agent 管理"
			return result
		}
	}
	if cached, ok := r.metadata.CachedResult(cmd.CmdID); ok {
		var cachedResult protocol.CommandResult
		if json.Unmarshal(cached, &cachedResult) == nil {
			return cachedResult
		}
	}
	lockValue, _ := r.locks.LoadOrStore(cmd.Instance, &sync.Mutex{})
	lock := lockValue.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()
	if cached, ok := r.metadata.CachedResult(cmd.CmdID); ok {
		var cachedResult protocol.CommandResult
		if json.Unmarshal(cached, &cachedResult) == nil {
			return cachedResult
		}
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			result.OK = false
			result.Error = "内部执行异常"
			r.logger.Printf("panic cmd=%s: %v", cmd.CmdID, recovered)
		}
		if result.Error != "" {
			result.OK = false
		}
		if len(result.Error) > 1000 {
			result.Error = result.Error[:1000]
		}
		if body, err := json.Marshal(result); err == nil {
			if err := r.metadata.SaveResult(cmd.CmdID, body); err != nil {
				r.logger.Printf("保存指令回执失败 cmd=%s: %v", cmd.CmdID, err)
			}
		}
	}()
	switch cmd.Action {
	case "create":
		result.Data, result.Error = r.create(ctx, cmd)
	case "start", "stop", "reboot", "destroy":
		result.Data, result.Error = r.power(ctx, cmd)
	case "delete":
		result.Data, result.Error = r.delete(ctx, cmd.Instance)
	case "status":
		result.Data, result.Error = r.status(cmd.Instance)
	case "reinstall":
		result.Data, result.Error = r.reinstall(ctx, cmd)
	case "reset-password":
		result.Error = "cloud-init 不支持直接重置已交付虚拟机密码，请使用重装或后台救援流程"
	default:
		result.Error = "不支持的操作: " + cmd.Action
	}
	result.OK = result.Error == ""
	return result
}

func (r *Runner) create(ctx context.Context, cmd protocol.Command) (interface{}, string) {
	select {
	case r.createCh <- struct{}{}:
		defer func() { <-r.createCh }()
	case <-ctx.Done():
		return nil, "等待建机队列超时"
	}
	var p CreateParams
	if err := json.Unmarshal(cmd.Params, &p); err != nil {
		return nil, "create 参数不是有效 JSON"
	}
	p.InstanceNo = cmd.Instance
	if p.Bridge == "" {
		p.Bridge = r.cfg.Bridge
	}
	if p.Bridge != r.cfg.Bridge {
		return nil, "bridge 必须为宿主机配置的 " + r.cfg.Bridge
	}
	if err := p.Validate(r.cfg.PublicIP); err != nil {
		return nil, err.Error()
	}
	if err := r.checkCapacity(); err != nil {
		return nil, err.Error()
	}
	if active, err := r.exists(p.InstanceNo); err != nil {
		return nil, err.Error()
	} else if active {
		return nil, "虚拟机已存在，使用新 cmd_id 重试前请先检查原指令结果"
	}
	imagePath, err := r.imagePath(p.ImagePath)
	if err != nil {
		return nil, err.Error()
	}
	if info, err := os.Stat(imagePath); err != nil || !info.Mode().IsRegular() {
		return nil, "母镜像不存在或不是普通文件"
	}
	if !p.SkipIPCheck {
		if err := r.checkIPAvailable(ctx, p.PublicIP); err != nil {
			return nil, err.Error()
		}
	}
	diskDir, err := r.instanceDir(p.InstanceNo)
	if err != nil {
		return nil, err.Error()
	}
	if err := os.MkdirAll(diskDir, 0700); err != nil {
		return nil, "创建实例目录: " + err.Error()
	}
	complete := false
	defer func() {
		if !complete {
			_, _ = run(context.Background(), "virsh", "destroy", p.InstanceNo)
			_, _ = run(context.Background(), "virsh", "undefine", p.InstanceNo)
			if err := os.RemoveAll(diskDir); err != nil {
				r.logger.Printf("清理失败实例目录失败 instance=%s err=%v", p.InstanceNo, err)
			}
		}
	}()
	disk := filepath.Join(diskDir, "system.qcow2")
	var imageInfo struct {
		Format       string `json:"format"`
		VirtualBytes int64  `json:"virtual-size"`
	}
	if out, err := run(ctx, "qemu-img", "info", "--output=json", imagePath); err != nil {
		return nil, "读取母镜像规格: " + err.Error()
	} else if err := json.Unmarshal([]byte(out), &imageInfo); err != nil || imageInfo.Format != "qcow2" || imageInfo.VirtualBytes <= 0 {
		return nil, "母镜像必须是有效的 qcow2 文件"
	}
	if p.DiskGB*1024*1024*1024 < imageInfo.VirtualBytes {
		return nil, "所选系统盘小于母镜像的虚拟磁盘容量"
	}
	if _, err := run(ctx, "qemu-img", "create", "-f", "qcow2", "-F", "qcow2", "-b", imagePath, disk, strconv.FormatInt(p.DiskGB, 10)+"G"); err != nil {
		return nil, "创建系统盘: " + err.Error()
	}
	if err := r.cloudInit(ctx, p, diskDir); err != nil {
		return nil, err.Error()
	}
	if err := r.define(ctx, p, diskDir); err != nil {
		return nil, err.Error()
	}
	if _, err := run(ctx, "virsh", "start", p.InstanceNo); err != nil {
		return nil, "启动虚拟机: " + err.Error()
	}
	if err := r.metadata.SaveInstance(p); err != nil {
		return nil, "保存实例元数据: " + err.Error()
	}
	complete = true
	return r.status(p.InstanceNo)
}

func (r *Runner) define(ctx context.Context, p CreateParams, dir string) error {
	cpuModel := "host-model"
	args := []string{
		"--connect", "qemu:///system", "--name", p.InstanceNo, "--memory", strconv.FormatInt(p.MemMB, 10),
		"--vcpus", strconv.Itoa(p.VCPU), "--cpu", cpuModel, "--machine", "q35", "--import",
		"--disk", "path=" + filepath.Join(dir, "system.qcow2") + ",format=qcow2,bus=virtio",
		"--disk", "path=" + filepath.Join(dir, "cloud-init.iso") + ",device=cdrom,bus=sata,readonly=on",
		"--network", "bridge=" + p.Bridge + ",model=virtio,mac=" + p.MACAddress,
		"--graphics", "none", "--noautoconsole", "--boot", "hd",
	}
	if _, err := run(ctx, "virt-install", args...); err != nil {
		return fmt.Errorf("定义虚拟机: %w", err)
	}
	return nil
}

func (r *Runner) cloudInit(ctx context.Context, p CreateParams, dir string) error {
	files := map[string]string{"user-data": userData(p), "meta-data": metaData(p), "network-config": networkConfig(p)}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			return fmt.Errorf("写入 cloud-init: %w", err)
		}
	}
	_, err := run(ctx, "cloud-localds", "-N", filepath.Join(dir, "network-config"), filepath.Join(dir, "cloud-init.iso"), filepath.Join(dir, "user-data"), filepath.Join(dir, "meta-data"))
	if err != nil {
		return fmt.Errorf("生成 cloud-init ISO: %w", err)
	}
	return nil
}

func (r *Runner) power(ctx context.Context, cmd protocol.Command) (interface{}, string) {
	if active, err := r.exists(cmd.Instance); err != nil || !active {
		if err != nil {
			return nil, err.Error()
		}
		return nil, "虚拟机不存在"
	}
	var args []string
	switch cmd.Action {
	case "start":
		args = []string{"start", cmd.Instance}
	case "stop":
		if _, err := run(ctx, "virsh", "shutdown", cmd.Instance); err != nil {
			return nil, "正常关机: " + err.Error()
		}
		deadline := time.Now().Add(r.cfg.StopTimeout())
		for time.Now().Before(deadline) {
			state, err := r.state(cmd.Instance)
			if err == nil && state == "stopped" {
				return r.status(cmd.Instance)
			}
			select {
			case <-ctx.Done():
				return nil, "等待正常关机超时，可执行 destroy 强制停止"
			case <-time.After(2 * time.Second):
			}
		}
		return nil, "正常关机超时，可执行 destroy 强制停止"
	case "reboot":
		args = []string{"reboot", cmd.Instance}
	case "destroy":
		args = []string{"destroy", cmd.Instance}
	}
	if _, err := run(ctx, "virsh", args...); err != nil {
		return nil, "电源操作: " + err.Error()
	}
	return r.status(cmd.Instance)
}

func (r *Runner) delete(ctx context.Context, instance string) (interface{}, string) {
	// 孤儿实例：元数据存在但虚拟机已不在（例如管理员在宿主机上手工删除）。
	// 磁盘目录可能仍占着空间，undefine 不存在时也要继续清理目录与元数据。
	_, _ = run(ctx, "virsh", "destroy", instance)
	if _, err := run(ctx, "virsh", "undefine", instance); err != nil && !strings.Contains(err.Error(), "Domain not found") && !strings.Contains(err.Error(), "找不到") {
		return nil, "删除虚拟机定义: " + err.Error()
	}
	dir, err := r.instanceDir(instance)
	if err != nil {
		return nil, err.Error()
	}
	if err := os.RemoveAll(dir); err != nil {
		return nil, "删除实例磁盘: " + err.Error()
	}
	if err := r.metadata.DeleteInstance(instance); err != nil {
		return nil, "删除实例元数据: " + err.Error()
	}
	return map[string]interface{}{"instance_no": instance, "state": "deleted"}, ""
}

func (r *Runner) reinstall(ctx context.Context, cmd protocol.Command) (interface{}, string) {
	p, err := r.metadata.Instance(cmd.Instance)
	if err != nil {
		return nil, "实例元数据不存在，不能重装"
	}
	if result, msg := r.delete(ctx, cmd.Instance); msg != "" {
		return result, msg
	}
	return r.create(ctx, protocol.Command{CmdID: cmd.CmdID, Action: "create", Instance: cmd.Instance, Params: json.RawMessage(p.Marshal())})
}

func (r *Runner) status(instance string) (interface{}, string) {
	state, err := r.state(instance)
	if err != nil {
		return nil, err.Error()
	}
	data := map[string]interface{}{"instance_no": instance, "state": state}
	if p, err := r.metadata.Instance(instance); err == nil {
		data["public_ip"] = p.PublicIP
		data["mac_address"] = p.MACAddress
	}
	return data, ""
}

func (r *Runner) state(instance string) (string, error) {
	ctx, cancel := commandContext(20)
	defer cancel()
	out, err := run(ctx, "virsh", "domstate", instance)
	if err != nil {
		return "", err
	}
	switch strings.ToLower(out) {
	case "running", "blocked":
		return "running", nil
	case "shut off", "shutoff", "stopped", "crashed":
		return "stopped", nil
	case "paused":
		return "paused", nil
	default:
		return strings.ToLower(out), nil
	}
}

func (r *Runner) exists(instance string) (bool, error) {
	ctx, cancel := commandContext(20)
	defer cancel()
	_, err := run(ctx, "virsh", "dominfo", instance)
	if err == nil {
		return true, nil
	}
	if strings.Contains(err.Error(), "Domain not found") || strings.Contains(err.Error(), "找不到") {
		return false, nil
	}
	return false, errors.New("查询虚拟机: " + err.Error())
}

func (r *Runner) Instances() []protocol.InstanceState {
	params := r.metadata.Instances()
	result := make([]protocol.InstanceState, 0, len(params))
	for _, p := range params {
		state, err := r.state(p.InstanceNo)
		if err != nil {
			continue
		}
		result = append(result, protocol.InstanceState{InstanceNo: p.InstanceNo, State: state, PublicIP: p.PublicIP})
	}
	return result
}

func (r *Runner) instanceDir(instance string) (string, error) {
	if !instancePattern.MatchString(instance) {
		return "", errors.New("实例编号非法")
	}
	root, err := filepath.Abs(r.cfg.DiskDir)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, instance)
	if filepath.Dir(dir) != root {
		return "", errors.New("实例目录越界")
	}
	return dir, nil
}

func (r *Runner) imagePath(path string) (string, error) {
	// 保留主控传入的镜像名；只接受安装目录下登记的 qcow2 母镜像。
	if path == "" || filepath.Base(path) != path || strings.HasPrefix(path, ".") || strings.ContainsAny(path, "\x00\r\n") {
		return "", errors.New("image_path 只能是镜像目录内的文件名")
	}
	clean := filepath.Join(r.cfg.ImageDir, path)
	info, err := os.Lstat(clean)
	if err != nil {
		return "", errors.New("镜像不存在: " + path)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", errors.New("镜像必须是镜像目录内的普通文件，不能是符号链接")
	}
	return clean, nil
}

func (r *Runner) checkIPAvailable(ctx context.Context, ip string) error {
	if err := exec.CommandContext(ctx, "arping", "-D", "-q", "-c", "3", "-w", "5", "-I", r.cfg.Bridge, ip).Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.ExitStatus() == 1 {
				return fmt.Errorf("实例 IP %s 在公网网桥上已有应答，拒绝创建", ip)
			}
		}
		return fmt.Errorf("IP 冲突检测失败（请检查 arping 和网桥），如机房禁止 ARP 检测可由主控显式传 skip_ip_check=true: %w", err)
	}
	return nil
}

func (r *Runner) checkCapacity() error {
	if len(r.metadata.Instances()) >= r.cfg.MaxInstances {
		return errors.New("已达到宿主机 max_instances 限制")
	}
	return nil
}
