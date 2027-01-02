package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/starloft/starloft-server-agent/internal/config"
	"github.com/starloft/starloft-server-agent/internal/protocol"
)

const (
	instanceDiskName = "system.qcow2"
	cloudInitISOName = "cloud-init.iso"

	// 宿主机命令的默认超时。查询类操作必须有限，避免 virsh 卡住拖死指令。
	stateQueryTimeout  = 20 * time.Second
	stopConfirmTimeout = 30 * time.Second
	rollbackTimeout    = 60 * time.Second

	// 实例状态采集的并发度与单台超时：心跳上报不能被慢查询拖住。
	instanceStateConcurrency = 8
)

// stopPollInterval 是等待域停机的轮询间隔，测试可调小。
var stopPollInterval = 2 * time.Second

// instanceStateTimeout 是单台实例状态查询的超时上限，测试可调小。
var instanceStateTimeout = 5 * time.Second

type Runner struct {
	cfg        config.Config
	metadata   *Metadata
	logger     *log.Logger
	locks      sync.Map
	imageLocks sync.Map
	createCh   chan struct{}

	// capacityMu 保护 reserved：建机名额的原子检查与预占（已建 + 创建中）。
	capacityMu sync.Mutex
	reserved   map[string]struct{}

	// inflight 让同一 cmd_id 的并发指令只执行一次，其余等待同一结果。
	inflightMu sync.Mutex
	inflight   map[string]*inflightCommand

	// arping 能力自检只在首次冲突检测时执行一次。
	arpingMu      sync.Mutex
	arpingChecked bool
	arpingErr     error

	// exec 可注入模拟宿主机命令，为空时使用 exec.go 的默认实现。
	exec func(ctx context.Context, name string, args ...string) (string, error)

	// usageMu 保护 usagePrev：定时用量采集用上一轮累计计数计算速率与 CPU 差值。
	usageMu   sync.Mutex
	usagePrev map[string]usageCounters
	// usageStoreMu 串行化本地用量文件的追加与查询读取。
	usageStoreMu sync.Mutex
}

type inflightCommand struct {
	done   chan struct{}
	result protocol.CommandResult
}

func New(cfg config.Config, metadata *Metadata, logger *log.Logger) *Runner {
	return &Runner{
		cfg:       cfg,
		metadata:  metadata,
		logger:    logger,
		createCh:  make(chan struct{}, cfg.CreateConcurrency),
		reserved:  make(map[string]struct{}),
		inflight:  make(map[string]*inflightCommand),
		usagePrev: make(map[string]usageCounters),
	}
}

// Execute 执行一条主控指令。返回值必须经 defer 修正后再返回：Go 在求值返回值
// 之后就拷贝结果，defer 里对具名返回值之外的结构体所做的修改会丢失。
func (r *Runner) Execute(ctx context.Context, cmd protocol.Command) (result protocol.CommandResult) {
	result = protocol.CommandResult{CmdID: cmd.CmdID, Action: cmd.Action, Data: map[string]interface{}{}}
	// 入口接受的长度必须能落盘并重放：cmd_id 与 instance 的格式边界统一在这里校验。
	if !cmdIDPattern.MatchString(cmd.CmdID) {
		result.Error = "cmd_id 格式无效"
		return result
	}
	if cmd.Instance != "" && !instancePattern.MatchString(cmd.Instance) {
		result.Error = "instance 格式无效"
		return result
	}
	// 同一 cmd_id 在途时等待同一结果，绝不重复执行。
	if shared, joined := r.joinCommand(cmd.CmdID); joined {
		return shared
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
		r.saveReceipt(cmd, result)
		r.finishCommand(cmd.CmdID, result)
	}()
	// 先查可验证回执缓存（实例元数据删除后仍能重放原结果），再查实例归属。
	if receipt, ok := r.metadata.Receipt(cmd.CmdID); ok {
		if receipt.Action != cmd.Action || receipt.Instance != cmd.Instance {
			result.Error = "cmd_id 已用于其他指令（action=" + receipt.Action + "），拒绝执行"
			return result
		}
		var cachedResult protocol.CommandResult
		if json.Unmarshal(receipt.Result, &cachedResult) == nil && cachedResult.CmdID == cmd.CmdID {
			return cachedResult
		}
	} else if cached, ok := r.metadata.LookupReceipt(cmd.CmdID, cmd.Action, cmd.Instance); ok {
		// 旧版 commands/<cmd_id>.json 回执没有实例字段，只按指令号与动作重放。
		var cachedResult protocol.CommandResult
		if json.Unmarshal(cached, &cachedResult) == nil && cachedResult.CmdID == cmd.CmdID {
			return cachedResult
		}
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
		result.Data, result.Error = r.pullImage(ctx, cmd)
		result.OK = result.Error == ""
		return result
	}
	if cmd.Action == protocol.ActionUsageQuery {
		if cmd.Instance != "" {
			result.Error = "usage-query 指令不需要 instance"
			return result
		}
		var query protocol.UsageQuery
		if err := json.Unmarshal(cmd.Params, &query); err != nil {
			result.Error = "usage-query 参数不是有效 JSON"
			return result
		}
		data, err := r.QueryUsage(ctx, query)
		if err != nil {
			result.Error = err.Error()
		} else {
			result.Data = data
			result.OK = true
		}
		return result
	}
	if cmd.Instance == "" {
		result.Error = "缺少 instance"
		return result
	}
	// delete 自己核对归属，允许“域与目录都已不存在”的幂等成功；其余操作必须先有本地元数据。
	if cmd.Action != "delete" && cmd.Action != "create" {
		if _, err := r.metadata.Record(cmd.Instance); err != nil {
			result.Error = "实例不属于本 Agent 管理"
			return result
		}
	}
	lockValue, _ := r.locks.LoadOrStore(cmd.Instance, &sync.Mutex{})
	lock := lockValue.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()
	switch cmd.Action {
	case "create":
		result.Data, result.Error = r.create(ctx, cmd)
	case "start", "stop", "reboot", "destroy":
		result.Data, result.Error = r.power(ctx, cmd)
	case "delete":
		result.Data, result.Error = r.delete(ctx, cmd.Instance)
	case "status":
		result.Data, result.Error = r.status(ctx, cmd.Instance)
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

// joinCommand 注册在途指令；同一 cmd_id 已有在途指令时等待并返回它的结果。
func (r *Runner) joinCommand(cmdID string) (protocol.CommandResult, bool) {
	r.inflightMu.Lock()
	defer r.inflightMu.Unlock()
	if current, ok := r.inflight[cmdID]; ok {
		r.inflightMu.Unlock()
		<-current.done
		r.inflightMu.Lock()
		return current.result, true
	}
	r.inflight[cmdID] = &inflightCommand{done: make(chan struct{})}
	return protocol.CommandResult{}, false
}

func (r *Runner) finishCommand(cmdID string, result protocol.CommandResult) {
	r.inflightMu.Lock()
	current, ok := r.inflight[cmdID]
	if ok {
		current.result = result
		delete(r.inflight, cmdID)
	}
	r.inflightMu.Unlock()
	if ok {
		close(current.done)
	}
}

// saveReceipt 把执行结果作为待确认回执落盘：重连后由连接层补送，收到 cmd_ack 再标记确认。
func (r *Runner) saveReceipt(cmd protocol.Command, result protocol.CommandResult) {
	if err := r.metadata.SaveReceipt(result, cmd.Instance); err != nil {
		r.logger.Printf("保存待确认回执失败 cmd=%s: %v", cmd.CmdID, err)
	}
}

// PendingReceipts 返回尚未被主控确认的回执（重连后补送）。
func (r *Runner) PendingReceipts() []json.RawMessage {
	return r.metadata.PendingReceipts()
}

// AckReceipt 标记回执已被主控确认，不再补送；回执内容保留供实例删除后重放。
func (r *Runner) AckReceipt(cmdID string) {
	if err := r.metadata.AckReceipt(cmdID); err != nil {
		r.logger.Printf("确认回执失败 cmd=%s: %v", cmdID, err)
	}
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
	dir, err := r.instanceDir(p.InstanceNo)
	if err != nil {
		return nil, err.Error()
	}
	// 01：同名元数据、同名目录、同名域都必须先核对归属并停止建机，绝不覆盖既有数据。
	if _, err := r.metadata.Record(p.InstanceNo); err == nil {
		return nil, "实例 " + p.InstanceNo + " 已有本地元数据，拒绝重复建机；请先核对原实例状态或删除后重试"
	}
	if _, err := os.Lstat(dir); err == nil {
		return nil, "实例目录 " + dir + " 已存在，拒绝建机以免覆盖既有磁盘；请先核对归属"
	} else if !os.IsNotExist(err) {
		return nil, "检查实例目录: " + err.Error()
	}
	if _, exists, err := r.domainState(ctx, p.InstanceNo); err != nil {
		return nil, "查询虚拟机: " + err.Error()
	} else if exists {
		return nil, "同名虚拟机已存在但没有本地元数据，判定为外部域，拒绝建机"
	}
	// 09：按宿主机原子检查并预占名额，统计已建 + 创建中实例。
	if err := r.reserveCapacity(p.InstanceNo); err != nil {
		return nil, err.Error()
	}
	defer r.releaseReservation(p.InstanceNo)
	// 01/03：母镜像预检失败时不创建任何新文件，旧盘与既有实例不受影响。
	imagePath, err := r.imagePath(p.ImagePath)
	if err != nil {
		return nil, err.Error()
	}
	spec, err := r.verifyQcow2(ctx, imagePath, 0)
	if err != nil {
		return nil, "母镜像校验失败: " + err.Error()
	}
	if p.DiskGB*1024*1024*1024 < spec.VirtualBytes {
		return nil, "所选系统盘小于母镜像的虚拟磁盘容量"
	}
	if !p.SkipIPCheck {
		// 全部公网地址都要通过冲突检测，不能只检查主地址。
		for _, item := range p.IPs {
			if err := r.checkIPAvailable(ctx, item.IP); err != nil {
				return nil, err.Error()
			}
		}
	}
	// 本次独占的新目录：所有检查通过后才创建，回滚只清理它。
	// 用 os.Mkdir 而不是 MkdirAll，残留同名目录（哪怕检查后被外部创建）都会立即失败。
	if err := os.Mkdir(dir, 0700); err != nil {
		return nil, "创建实例目录: " + err.Error()
	}
	complete := false
	defer func() {
		if !complete {
			r.rollbackCreate(p.InstanceNo, dir)
		}
	}()
	if err := r.buildDisk(ctx, p, imagePath, dir); err != nil {
		return nil, err.Error()
	}
	if err := r.cloudInit(ctx, p, dir); err != nil {
		return nil, err.Error()
	}
	if err := r.define(ctx, p, dir); err != nil {
		return nil, err.Error()
	}
	// 06：virt-install --import 已经启动域，这里核对状态并最多启动一次。
	if err := r.startOnce(ctx, p.InstanceNo); err != nil {
		return nil, err.Error()
	}
	uuid, err := r.domainUUID(ctx, p.InstanceNo)
	if err != nil {
		return nil, "读取域 UUID: " + err.Error()
	}
	p.DomainUUID = uuid
	rec := InstanceRecord{
		InstanceNo: p.InstanceNo, ManagedBy: managedMarker, DiskPath: dir,
		DomainUUID: uuid, CreatedAt: time.Now().Unix(), Params: p,
	}
	// 04：元数据落盘即视为建机完成，后续状态查询失败只回报“待确认”，不再回滚。
	if err := r.commitCapacity(rec); err != nil {
		return nil, "保存实例元数据: " + err.Error()
	}
	complete = true
	state, exists, stateErr := r.domainState(ctx, p.InstanceNo)
	switch {
	case stateErr != nil:
		r.logger.Printf("建机完成但状态查询失败 instance=%s err=%v", p.InstanceNo, stateErr)
		return pendingConfirm(p.InstanceNo), "实例已启动，状态待确认"
	case !exists:
		// 域在建机后消失属于确定失败：按失败回滚，让主控退款并释放 IP。
		complete = false
		return nil, "建机完成后虚拟机不存在"
	}
	return r.statusData(ctx, p.InstanceNo, state), ""
}

// pendingConfirm 是“已启动，状态待确认”的固定回执数据（契约 P3）。
func pendingConfirm(instance string) map[string]interface{} {
	return map[string]interface{}{"pending_confirm": true, "instance_no": instance}
}

// rollbackCreate 只清理本次建机创建的资源；任何一步无法确认都保留磁盘，等待人工核对。
func (r *Runner) rollbackCreate(instance, dir string) {
	ctx, cancel := commandContext(int(rollbackTimeout / time.Second))
	defer cancel()
	rec := InstanceRecord{InstanceNo: instance, DiskPath: dir}
	if err := r.stopAndUndefine(ctx, instance, rec); err != nil {
		r.logger.Printf("建机回滚未完成 instance=%s err=%v；保留磁盘目录等待人工核对", instance, err)
		return
	}
	if err := r.removeOwnedDir(instance, dir); err != nil {
		r.logger.Printf("建机回滚清理目录失败 instance=%s err=%v；保留元数据等待人工核对", instance, err)
		return
	}
	if err := r.metadata.DeleteInstance(instance); err != nil {
		r.logger.Printf("建机回滚清理元数据失败 instance=%s err=%v", instance, err)
	}
}

func (r *Runner) buildDisk(ctx context.Context, p CreateParams, imagePath, dir string) error {
	disk := filepath.Join(dir, instanceDiskName)
	if _, err := r.runHost(ctx, "qemu-img", "create", "-f", "qcow2", "-F", "qcow2", "-b", imagePath, disk, strconv.FormatInt(p.DiskGB, 10)+"G"); err != nil {
		return errors.New("创建系统盘: " + err.Error())
	}
	// 数据盘是独立空盘，不挂母镜像；文件名固定，重装与删除按实例目录整体覆盖。
	for i, size := range p.DataDisks {
		name := dataDiskName(i + 1)
		if _, err := r.runHost(ctx, "qemu-img", "create", "-f", "qcow2", filepath.Join(dir, name), strconv.FormatInt(size, 10)+"G"); err != nil {
			return fmt.Errorf("创建数据盘 %s: %w", name, err)
		}
	}
	return nil
}

func (r *Runner) define(ctx context.Context, p CreateParams, dir string) error {
	args := []string{
		"--connect", "qemu:///system", "--name", p.InstanceNo, "--memory", strconv.FormatInt(p.MemMB, 10),
		"--vcpus", strconv.Itoa(p.VCPU), "--cpu", "host-model", "--machine", "q35", "--import",
		"--disk", "path=" + filepath.Join(dir, instanceDiskName) + ",format=qcow2,bus=virtio",
	}
	for i := range p.DataDisks {
		args = append(args, "--disk", "path="+filepath.Join(dir, dataDiskName(i+1))+",format=qcow2,bus=virtio")
	}
	args = append(args, "--disk", "path="+filepath.Join(dir, cloudInitISOName)+",device=cdrom,bus=sata,readonly=on")
	// 每个公网地址一张独立 virtio 网卡，主地址在前对应 eth0。
	for _, item := range p.ipList() {
		args = append(args, "--network", "bridge="+p.Bridge+",model=virtio,mac="+item.MACAddress)
	}
	args = append(args, "--graphics", "none", "--noautoconsole", "--boot", "hd")
	if _, err := r.runHost(ctx, "virt-install", args...); err != nil {
		return fmt.Errorf("定义虚拟机: %w", err)
	}
	return nil
}

// startOnce 是建机唯一的启动步骤：virt-install --import 可能已经启动域，已运行就不再启动。
func (r *Runner) startOnce(ctx context.Context, instance string) error {
	state, exists, err := r.domainState(ctx, instance)
	if err != nil {
		return errors.New("查询虚拟机状态: " + err.Error())
	}
	if !exists {
		return errors.New("定义虚拟机后查不到域: " + instance)
	}
	if state == "running" {
		return nil
	}
	if _, startErr := r.runHost(ctx, "virsh", "start", instance); startErr != nil {
		if isAlreadyActiveError(startErr) {
			return nil
		}
		// 启动命令失败时再核对一次状态，避免把“已运行”误判为失败而回滚。
		if again, found, err := r.domainState(ctx, instance); err == nil && found && again == "running" {
			return nil
		}
		return errors.New("启动虚拟机: " + startErr.Error())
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
	_, err := r.runHost(ctx, "cloud-localds", "-N", filepath.Join(dir, "network-config"), filepath.Join(dir, cloudInitISOName), filepath.Join(dir, "user-data"), filepath.Join(dir, "meta-data"))
	if err != nil {
		return fmt.Errorf("生成 cloud-init ISO: %w", err)
	}
	return nil
}

func (r *Runner) power(ctx context.Context, cmd protocol.Command) (interface{}, string) {
	_, exists, err := r.domainState(ctx, cmd.Instance)
	if err != nil {
		return nil, err.Error()
	}
	if !exists {
		return nil, "虚拟机不存在"
	}
	var args []string
	switch cmd.Action {
	case "start":
		args = []string{"start", cmd.Instance}
	case "stop":
		if _, err := r.runHost(ctx, "virsh", "shutdown", cmd.Instance); err != nil {
			return nil, "正常关机: " + err.Error()
		}
		// 19：关机等待取 min(配置值, 指令剩余时间)，主控的指令等待不会被被控单方面拉长。
		deadline := time.Now().Add(remaining(ctx, r.cfg.StopTimeout()))
		for {
			current, found, err := r.domainState(ctx, cmd.Instance)
			if err == nil && (!found || current == "stopped") {
				return r.status(ctx, cmd.Instance)
			}
			if !time.Now().Before(deadline) {
				return nil, "正常关机超时，可执行 destroy 强制停止"
			}
			select {
			case <-ctx.Done():
				return nil, "正常关机超时，可执行 destroy 强制停止"
			case <-time.After(stopPollInterval):
			}
		}
	case "reboot":
		args = []string{"reboot", cmd.Instance}
	case "destroy":
		args = []string{"destroy", cmd.Instance}
	}
	if _, err := r.runHost(ctx, "virsh", args...); err != nil {
		return nil, "电源操作: " + err.Error()
	}
	return r.status(ctx, cmd.Instance)
}

func (r *Runner) delete(ctx context.Context, instance string) (interface{}, string) {
	rec, recErr := r.metadata.Record(instance)
	dir, err := r.instanceDir(instance)
	if err != nil {
		return nil, err.Error()
	}
	_, exists, stateErr := r.domainState(ctx, instance)
	if recErr != nil {
		// 没有本地元数据：不认识的同名域、同名目录都必须保留，避免删掉别人的虚拟机。
		if stateErr != nil {
			return nil, "查询虚拟机: " + stateErr.Error()
		}
		if exists {
			return nil, "同名虚拟机不属于本 Agent 管理，拒绝删除并保留数据与 IP"
		}
		if _, statErr := os.Lstat(dir); statErr == nil {
			return nil, "实例目录不属于本 Agent 管理，拒绝删除并保留数据与 IP"
		}
		return map[string]interface{}{"instance_no": instance, "state": "absent"}, ""
	}
	if stateErr != nil {
		// 查询超时同样保留数据与 IP，由主控重试。
		return nil, "查询虚拟机: " + stateErr.Error()
	}
	if exists {
		if err := r.stopAndUndefine(ctx, instance, rec); err != nil {
			return nil, err.Error()
		}
	}
	if err := r.removeOwnedDir(instance, dir); err != nil {
		return nil, err.Error()
	}
	if err := r.metadata.DeleteInstance(instance); err != nil {
		return nil, "删除实例元数据: " + err.Error()
	}
	return map[string]interface{}{"instance_no": instance, "state": "deleted"}, ""
}

// stopAndUndefine 是删除/重装的公共前置：核对归属、确认停机、删除定义。
// 任何一步无法确认都返回错误，调用方必须保留磁盘、元数据与 IP。
func (r *Runner) stopAndUndefine(ctx context.Context, instance string, rec InstanceRecord) error {
	state, exists, err := r.domainState(ctx, instance)
	if err != nil {
		return errors.New("查询虚拟机状态: " + err.Error())
	}
	if !exists {
		return nil
	}
	if rec.InstanceNo != "" {
		if err := r.verifyOwnership(ctx, instance, rec); err != nil {
			return err
		}
	}
	switch state {
	case "running", "paused":
		if _, err := r.runHost(ctx, "virsh", "destroy", instance); err != nil {
			return errors.New("停止虚拟机失败，保留磁盘与 IP: " + err.Error())
		}
		if err := r.waitStopped(ctx, instance); err != nil {
			return err
		}
	case "stopped":
	default:
		return errors.New("虚拟机状态为 " + state + "，未确认停机，保留磁盘与 IP")
	}
	if _, err := r.runHost(ctx, "virsh", "undefine", instance); err != nil && !isNotFoundError(err) {
		return errors.New("删除虚拟机定义: " + err.Error())
	}
	return nil
}

func (r *Runner) waitStopped(ctx context.Context, instance string) error {
	deadline := time.Now().Add(remaining(ctx, stopConfirmTimeout))
	for {
		state, exists, err := r.domainState(ctx, instance)
		if err == nil && (!exists || state == "stopped") {
			return nil
		}
		if !time.Now().Before(deadline) {
			return errors.New("等待虚拟机关机超时，未确认停机，保留磁盘与 IP")
		}
		select {
		case <-ctx.Done():
			return errors.New("等待虚拟机关机超时，未确认停机，保留磁盘与 IP")
		case <-time.After(stopPollInterval):
		}
	}
}

// verifyOwnership 核对同名域属于本 Agent：受管标记、域 UUID、磁盘路径都必须一致。
func (r *Runner) verifyOwnership(ctx context.Context, instance string, rec InstanceRecord) error {
	if !rec.Managed() {
		return errors.New("实例元数据缺少受管标记，拒绝操作并保留数据与 IP")
	}
	dir, err := r.instanceDir(instance)
	if err != nil {
		return err
	}
	if rec.DiskPath != "" && filepath.Clean(rec.DiskPath) != filepath.Clean(dir) {
		return errors.New("本地记录的磁盘路径与实例目录不一致，拒绝操作并保留数据与 IP")
	}
	uuid, err := r.domainUUID(ctx, instance)
	if err != nil {
		return fmt.Errorf("读取域 UUID: %w", err)
	}
	if rec.DomainUUID != "" && !strings.EqualFold(uuid, rec.DomainUUID) {
		return fmt.Errorf("同名域 UUID 与本地记录不一致（记录 %s，实际 %s），判定为外部域，保留数据与 IP", rec.DomainUUID, uuid)
	}
	sources, err := r.domainDiskSources(ctx, instance)
	if err != nil {
		return err
	}
	for _, source := range sources {
		if source == "" {
			continue
		}
		if !insideDir(dir, source) {
			return fmt.Errorf("域磁盘 %s 不在实例目录内，判定为外部域，保留数据与 IP", source)
		}
	}
	return nil
}

// removeOwnedDir 只删除本实例目录，且要求路径与记录一致、是普通目录。
func (r *Runner) removeOwnedDir(instance, dir string) error {
	expected, err := r.instanceDir(instance)
	if err != nil {
		return err
	}
	if filepath.Clean(expected) != filepath.Clean(dir) {
		return errors.New("清理路径与实例目录不一致，拒绝清理")
	}
	return r.removeDirWithin(dir)
}

// removeDirWithin 删除 disk_dir 下的普通目录（暂存、备份等），拒绝越界路径与符号链接。
func (r *Runner) removeDirWithin(path string) error {
	root, err := filepath.Abs(r.cfg.DiskDir)
	if err != nil {
		return err
	}
	clean := filepath.Clean(path)
	if filepath.Dir(clean) != root {
		return errors.New("清理路径不在磁盘目录内，拒绝清理")
	}
	info, err := os.Lstat(clean)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return errors.New("读取实例目录: " + err.Error())
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("实例目录不是普通目录，拒绝清理")
	}
	if err := os.RemoveAll(clean); err != nil {
		return errors.New("删除实例磁盘: " + err.Error())
	}
	return nil
}

func (r *Runner) reinstall(ctx context.Context, cmd protocol.Command) (interface{}, string) {
	rec, err := r.metadata.Record(cmd.Instance)
	if err != nil {
		return nil, "实例元数据不存在，不能重装"
	}
	p := rec.Params
	p.InstanceNo = cmd.Instance
	if len(cmd.Params) > 0 && string(cmd.Params) != "null" {
		var override CreateParams
		if err := json.Unmarshal(cmd.Params, &override); err == nil {
			p = mergeCreateParams(p, override)
			p.InstanceNo = cmd.Instance
		}
	}
	if p.Bridge == "" {
		p.Bridge = r.cfg.Bridge
	}
	if p.Bridge != r.cfg.Bridge {
		return nil, "bridge 必须为宿主机配置的 " + r.cfg.Bridge
	}
	if err := p.Validate(r.cfg.PublicIP); err != nil {
		return nil, err.Error()
	}
	dir, err := r.instanceDir(cmd.Instance)
	if err != nil {
		return nil, err.Error()
	}
	// 03：先校验母镜像、格式与容量，再准备替换盘；失败时原机与旧盘完全不变。
	imagePath, err := r.imagePath(p.ImagePath)
	if err != nil {
		return nil, err.Error()
	}
	spec, err := r.verifyQcow2(ctx, imagePath, 0)
	if err != nil {
		return nil, "母镜像校验失败: " + err.Error()
	}
	if p.DiskGB*1024*1024*1024 < spec.VirtualBytes {
		return nil, "所选系统盘小于母镜像的虚拟磁盘容量"
	}
	stage, err := r.stagingDir(cmd.Instance, "reinstall")
	if err != nil {
		return nil, err.Error()
	}
	defer os.RemoveAll(stage)
	if err := r.buildDisk(ctx, p, imagePath, stage); err != nil {
		return nil, err.Error()
	}
	if err := r.cloudInit(ctx, p, stage); err != nil {
		return nil, err.Error()
	}
	// 保存恢复信息（原参数 + 原域定义），切换失败时用它还原旧机。
	if out, err := r.runHost(ctx, "virsh", "dumpxml", cmd.Instance); err == nil && strings.TrimSpace(out) != "" {
		if err := r.metadata.SaveRecoveryXML(cmd.Instance, []byte(out)); err != nil {
			return nil, "保存原域定义失败: " + err.Error()
		}
	}
	recoveryBody, err := json.Marshal(recoveryInfo{Record: rec, StageDir: stage})
	if err != nil {
		return nil, "生成重装恢复信息失败: " + err.Error()
	}
	if err := r.metadata.SaveRecovery(cmd.Instance, recoveryBody); err != nil {
		return nil, "保存重装恢复信息失败: " + err.Error()
	}
	// 02：确认旧机可停机后再删除定义；失败时旧盘与新盘都保留，原机可继续使用。
	if err := r.stopAndUndefine(ctx, cmd.Instance, rec); err != nil {
		return nil, err.Error()
	}
	backup, err := r.backupDir(cmd.Instance)
	if err != nil {
		return nil, err.Error()
	}
	if err := r.switchInstanceDir(dir, backup, stage); err != nil {
		return nil, err.Error()
	}
	restore := func(reason string) (interface{}, string) {
		r.restoreReinstall(ctx, cmd.Instance, dir, backup)
		return nil, reason
	}
	if err := r.define(ctx, p, dir); err != nil {
		return restore(err.Error())
	}
	if err := r.startOnce(ctx, cmd.Instance); err != nil {
		return restore(err.Error())
	}
	uuid, err := r.domainUUID(ctx, cmd.Instance)
	if err != nil {
		return restore("读取域 UUID: " + err.Error())
	}
	p.DomainUUID = uuid
	newRec := InstanceRecord{
		InstanceNo: cmd.Instance, ManagedBy: managedMarker, DiskPath: dir,
		DomainUUID: uuid, CreatedAt: time.Now().Unix(), Params: p,
	}
	if err := r.metadata.SaveRecord(newRec); err != nil {
		return restore("保存实例元数据: " + err.Error())
	}
	if err := r.removeDirWithin(backup); err != nil {
		r.logger.Printf("重装后清理备份目录失败 instance=%s err=%v", cmd.Instance, err)
	}
	if err := r.metadata.DeleteRecovery(cmd.Instance); err != nil {
		r.logger.Printf("重装后清理恢复信息失败 instance=%s err=%v", cmd.Instance, err)
	}
	state, exists, stateErr := r.domainState(ctx, cmd.Instance)
	switch {
	case stateErr != nil:
		r.logger.Printf("重装完成但状态查询失败 instance=%s err=%v", cmd.Instance, stateErr)
		return pendingConfirm(cmd.Instance), "实例已启动，状态待确认"
	case !exists:
		return restore("重装完成后虚拟机不存在")
	}
	return r.statusData(ctx, cmd.Instance, state), ""
}

// recoveryInfo 是重装切换前落盘的恢复信息，用于失败时还原原机。
type recoveryInfo struct {
	Record   InstanceRecord `json:"record"`
	StageDir string         `json:"stage_dir,omitempty"`
}

// restoreReinstall 在切换失败后还原旧目录、旧域定义与旧元数据。
func (r *Runner) restoreReinstall(ctx context.Context, instance, final, backup string) {
	restoreCtx, cancel := commandContext(int(rollbackTimeout / time.Second))
	defer cancel()
	// 先删掉可能已定义的新域，再还原目录。
	if err := r.stopAndUndefine(restoreCtx, instance, InstanceRecord{InstanceNo: instance}); err != nil {
		r.logger.Printf("重装回滚未能停止新域 instance=%s err=%v", instance, err)
	}
	if err := os.RemoveAll(final); err != nil {
		r.logger.Printf("重装回滚删除新目录失败 instance=%s err=%v", instance, err)
	}
	if _, err := os.Lstat(backup); err == nil {
		if err := os.Rename(backup, final); err != nil {
			r.logger.Printf("重装回滚还原原目录失败 instance=%s err=%v", instance, err)
			return
		}
	}
	xmlPath, err := r.metadata.RecoveryXMLPath(instance)
	if err != nil {
		return
	}
	if _, err := os.Stat(xmlPath); err != nil {
		return
	}
	if _, err := r.runHost(restoreCtx, "virsh", "define", xmlPath); err != nil {
		r.logger.Printf("重装回滚重新定义原域失败 instance=%s err=%v", instance, err)
		return
	}
	r.logger.Printf("重装失败已还原原机 instance=%s", instance)
}

// stagingDir 在 disk_dir 下创建本次任务独占的暂存目录。
func (r *Runner) stagingDir(instance, kind string) (string, error) {
	root, err := filepath.Abs(r.cfg.DiskDir)
	if err != nil {
		return "", fmt.Errorf("解析磁盘目录: %w", err)
	}
	dir, err := os.MkdirTemp(root, "."+kind+"-"+instance+"-")
	if err != nil {
		return "", fmt.Errorf("创建暂存目录: %w", err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("设置暂存目录权限: %w", err)
	}
	return dir, nil
}

// backupDir 返回一个不冲突的备份目录路径（目录本身由 os.Rename 创建）。
func (r *Runner) backupDir(instance string) (string, error) {
	root, err := filepath.Abs(r.cfg.DiskDir)
	if err != nil {
		return "", fmt.Errorf("解析磁盘目录: %w", err)
	}
	placeholder, err := os.MkdirTemp(root, ".backup-"+instance+"-")
	if err != nil {
		return "", fmt.Errorf("生成备份目录: %w", err)
	}
	if err := os.Remove(placeholder); err != nil {
		return "", fmt.Errorf("生成备份目录: %w", err)
	}
	return placeholder, nil
}

// switchInstanceDir 把原实例目录挪到备份、把暂存目录切换为正式目录；失败时还原原目录。
func (r *Runner) switchInstanceDir(final, backup, stage string) error {
	movedOld := false
	if _, err := os.Lstat(final); err == nil {
		if err := os.Rename(final, backup); err != nil {
			return errors.New("备份原实例目录: " + err.Error())
		}
		movedOld = true
	}
	if err := os.Rename(stage, final); err != nil {
		if movedOld {
			if restoreErr := os.Rename(backup, final); restoreErr != nil {
				r.logger.Printf("切换失败且还原原目录失败 final=%s backup=%s err=%v", final, backup, restoreErr)
			}
		}
		return errors.New("切换实例目录: " + err.Error())
	}
	return nil
}

func (r *Runner) status(ctx context.Context, instance string) (interface{}, string) {
	state, exists, err := r.domainState(ctx, instance)
	if err != nil {
		return nil, err.Error()
	}
	if !exists {
		return nil, "虚拟机不存在"
	}
	return r.statusData(ctx, instance, state), ""
}

func (r *Runner) statusData(_ context.Context, instance, state string) interface{} {
	data := map[string]interface{}{"instance_no": instance, "state": state}
	if p, err := r.metadata.Instance(instance); err == nil {
		data["public_ip"] = p.PublicIP
		data["mac_address"] = p.MACAddress
		if resources := resourcesForParams(p); resources != nil {
			data["resources"] = resources
		}
	}
	return data
}

// domainState 查询域状态；域不存在返回 exists=false。查询超时或其它错误必须由调用方保留资源。
func (r *Runner) domainState(ctx context.Context, instance string) (string, bool, error) {
	queryCtx, cancel := withTimeout(ctx, stateQueryTimeout)
	defer cancel()
	out, err := r.runHost(queryCtx, "virsh", "domstate", instance)
	if err != nil {
		if isNotFoundError(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("virsh domstate %s: %w", instance, err)
	}
	return normalizeDomainState(out), true, nil
}

func normalizeDomainState(out string) string {
	switch strings.ToLower(strings.TrimSpace(out)) {
	case "running", "blocked":
		return "running"
	case "shut off", "shutoff", "stopped", "crashed":
		return "stopped"
	case "paused":
		return "paused"
	default:
		return strings.ToLower(strings.TrimSpace(out))
	}
}

func (r *Runner) domainUUID(ctx context.Context, instance string) (string, error) {
	queryCtx, cancel := withTimeout(ctx, stateQueryTimeout)
	defer cancel()
	out, err := r.runHost(queryCtx, "virsh", "domuuid", instance)
	if err != nil {
		return "", err
	}
	uuid := strings.TrimSpace(out)
	if uuid == "" {
		return "", errors.New("virsh domuuid 输出为空")
	}
	return uuid, nil
}

var (
	domainDiskSourceDouble = regexp.MustCompile(`(?i)<source\s+(?:file|dev)\s*=\s*"([^"]*)"`)
	domainDiskSourceSingle = regexp.MustCompile(`(?i)<source\s+(?:file|dev)\s*=\s*'([^']*)'`)
)

// parseDomainDiskSources 提取域定义中所有磁盘来源路径（含只读 ISO），用于核对磁盘归属。
func parseDomainDiskSources(xml string) []string {
	var sources []string
	for _, match := range domainDiskSourceDouble.FindAllStringSubmatch(xml, -1) {
		sources = append(sources, match[1])
	}
	for _, match := range domainDiskSourceSingle.FindAllStringSubmatch(xml, -1) {
		sources = append(sources, match[1])
	}
	return sources
}

func (r *Runner) domainDiskSources(ctx context.Context, instance string) ([]string, error) {
	queryCtx, cancel := withTimeout(ctx, stateQueryTimeout)
	defer cancel()
	out, err := r.runHost(queryCtx, "virsh", "dumpxml", instance)
	if err != nil {
		return nil, fmt.Errorf("读取虚拟机定义: %w", err)
	}
	return parseDomainDiskSources(out), nil
}

// insideDir 判断 path 是否位于 dir 之内（含 dir 自身）。
func insideDir(dir, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// Instances 返回全部实例的当前状态（用于 sync 指令）。
func (r *Runner) Instances() []protocol.InstanceState {
	return r.collectStates(context.Background(), r.metadata.Records(), instanceStateTimeout)
}

// InstanceStates 并发采集实例状态，单台有超时上限；供心跳上报使用，不阻塞宿主机指标采集。
func (r *Runner) InstanceStates(ctx context.Context) []protocol.InstanceState {
	return r.collectStates(ctx, r.metadata.Records(), instanceStateTimeout)
}

func (r *Runner) collectStates(ctx context.Context, records []InstanceRecord, timeout time.Duration) []protocol.InstanceState {
	if len(records) == 0 {
		return []protocol.InstanceState{}
	}
	slots := make([]*protocol.InstanceState, len(records))
	sem := make(chan struct{}, instanceStateConcurrency)
	var wg sync.WaitGroup
	for i, rec := range records {
		wg.Add(1)
		go func(i int, rec InstanceRecord) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			itemCtx, cancel := withTimeout(ctx, timeout)
			defer cancel()
			state, exists, err := r.domainState(itemCtx, rec.InstanceNo)
			if err != nil {
				r.logger.Printf("采集实例状态失败 instance=%s err=%v", rec.InstanceNo, err)
				return
			}
			if !exists {
				return
			}
			slots[i] = &protocol.InstanceState{
				InstanceNo: rec.InstanceNo, State: state, PublicIP: rec.Params.PublicIP,
				Resources: resourcesForParams(rec.Params),
			}
		}(i, rec)
	}
	wg.Wait()
	result := make([]protocol.InstanceState, 0, len(records))
	for _, item := range slots {
		if item != nil {
			result = append(result, *item)
		}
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

// reserveCapacity 原子检查并预占建机名额：已建实例与创建中实例都计入宿主机上限。
func (r *Runner) reserveCapacity(instance string) error {
	r.capacityMu.Lock()
	defer r.capacityMu.Unlock()
	if r.reserved == nil {
		r.reserved = make(map[string]struct{})
	}
	total := len(r.metadata.Records()) + len(r.reserved)
	if total >= r.cfg.MaxInstances {
		return errors.New("已达到宿主机 max_instances 限制")
	}
	r.reserved[instance] = struct{}{}
	return nil
}

// releaseReservation 释放未转为正式占用的名额。
func (r *Runner) releaseReservation(instance string) {
	r.capacityMu.Lock()
	delete(r.reserved, instance)
	r.capacityMu.Unlock()
}

// commitCapacity 把预占名额转为正式占用：写元数据与释放预占在同一把锁内完成，避免重复计数。
func (r *Runner) commitCapacity(rec InstanceRecord) error {
	r.capacityMu.Lock()
	defer r.capacityMu.Unlock()
	if err := r.metadata.SaveRecord(rec); err != nil {
		return err
	}
	delete(r.reserved, rec.InstanceNo)
	return nil
}

// mergeCreateParams 用主控下发的重装参数覆盖原参数，未提供的字段沿用原值。
func mergeCreateParams(old, override CreateParams) CreateParams {
	if override.Hostname != "" {
		old.Hostname = override.Hostname
	}
	if override.VCPU > 0 {
		old.VCPU = override.VCPU
	}
	if override.MemMB > 0 {
		old.MemMB = override.MemMB
	}
	if override.DiskGB > 0 {
		old.DiskGB = override.DiskGB
	}
	if override.DataDisks != nil {
		old.DataDisks = append([]int64(nil), override.DataDisks...)
	}
	if override.TotalDiskGB > 0 {
		old.TotalDiskGB = override.TotalDiskGB
	} else if override.DiskGB > 0 || override.DataDisks != nil {
		// 容量清单变化但未给出总容量时按新清单重新求和，由 Validate 校验。
		old.TotalDiskGB = 0
	}
	if override.ImagePath != "" {
		old.ImagePath = override.ImagePath
	}
	if override.Bridge != "" {
		old.Bridge = override.Bridge
	}
	if override.IPs != nil {
		// 显式地址清单以 ips 为准，顶层地址字段随之整体替换，由 Validate 归一。
		old.IPs = append([]IPConfig(nil), override.IPs...)
		old.PublicIP = override.PublicIP
		old.PrefixLen = override.PrefixLen
		old.Gateway = override.Gateway
		old.DNS = append([]string(nil), override.DNS...)
		old.MACAddress = override.MACAddress
		old.IPCount = override.IPCount
	} else {
		if override.PublicIP != "" {
			old.PublicIP = override.PublicIP
		}
		if override.PrefixLen > 0 {
			old.PrefixLen = override.PrefixLen
		}
		if override.Gateway != "" {
			old.Gateway = override.Gateway
		}
		if len(override.DNS) > 0 {
			old.DNS = append([]string(nil), override.DNS...)
		}
		if override.MACAddress != "" {
			old.MACAddress = override.MACAddress
		}
		if override.IPCount > 0 {
			old.IPCount = override.IPCount
		}
		syncPrimaryIPFromTop(&old)
	}
	if override.Username != "" {
		old.Username = override.Username
	}
	if override.Password != "" {
		old.Password = override.Password
	}
	old.SkipIPCheck = old.SkipIPCheck || override.SkipIPCheck
	return old
}

// syncPrimaryIPFromTop 把顶层主地址字段同步回已保存的主地址条目，保证重装时主地址只有一个来源。
func syncPrimaryIPFromTop(p *CreateParams) {
	for i := range p.IPs {
		if !p.IPs[i].Primary {
			continue
		}
		if p.PublicIP != "" {
			p.IPs[i].IP = p.PublicIP
		}
		if p.PrefixLen > 0 {
			p.IPs[i].PrefixLen = p.PrefixLen
		}
		if p.Gateway != "" {
			p.IPs[i].Gateway = p.Gateway
		}
		if len(p.DNS) > 0 {
			p.IPs[i].DNS = append([]string(nil), p.DNS...)
		}
		if p.MACAddress != "" {
			p.IPs[i].MACAddress = p.MACAddress
		}
		return
	}
}
