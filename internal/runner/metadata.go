package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/starloft/starloft-server-agent/internal/protocol"
)

// MaxCmdIDLength 是入口接受的指令号最大长度（见 cmdIDPattern）。
// 回执文件按指令号哈希命名，因此所有被接受的长度都能落盘并在重启后重放。
const MaxCmdIDLength = 128

var (
	// cmdIDPattern 指令号入口格式：1-128 个字符，首字符为字母或数字。
	cmdIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	// idPattern 本地状态文件名格式（实例号与旧版回执文件名），沿用原有约束。
	idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
)

type Metadata struct {
	mu  sync.Mutex
	dir string
}

// Receipt 是持久化的指令回执。Acked=false 表示待确认回执，重连后需要补送；
// Acked=true 表示主控已确认，仅保留作历史回执重放（实例删除后仍可返回原结果）。
type Receipt struct {
	CmdID    string          `json:"cmd_id"`
	Action   string          `json:"action"`
	Instance string          `json:"instance"`
	Acked    bool            `json:"acked"`
	SavedAt  int64           `json:"saved_at"`
	Result   json.RawMessage `json:"result"`
}

func NewMetadata(dir string) (*Metadata, error) {
	for _, sub := range []string{"commands", "receipts", "reinstall"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0700); err != nil {
			return nil, err
		}
	}
	return &Metadata{dir: dir}, nil
}

func (m *Metadata) path(parts ...string) (string, error) {
	for _, p := range parts {
		if !idPattern.MatchString(p) {
			return "", errors.New("本地状态文件名非法")
		}
	}
	return filepath.Join(append([]string{m.dir}, parts...)...), nil
}

func receiptFileName(cmdID string) string {
	sum := sha256.Sum256([]byte(cmdID))
	return hex.EncodeToString(sum[:]) + ".json"
}

func (m *Metadata) receiptPath(cmdID string) string {
	return filepath.Join(m.dir, "receipts", receiptFileName(cmdID))
}

// readReceiptLocked 读取指令号对应的回执；调用方需持有 m.mu。
func (m *Metadata) readReceiptLocked(cmdID string) (Receipt, bool) {
	body, err := os.ReadFile(m.receiptPath(cmdID))
	if err != nil || len(body) > 4*1024*1024 {
		return Receipt{}, false
	}
	var receipt Receipt
	if json.Unmarshal(body, &receipt) != nil || receipt.CmdID != cmdID || !json.Valid(receipt.Result) {
		return Receipt{}, false
	}
	return receipt, true
}

// SaveReceipt 把指令回执作为待确认回执落盘。同一 cmd_id 只允许同一实例、同一动作覆盖，
// 防止指令号冲突时覆盖其他指令的回执；已确认过的回执不会因重复保存重新变为待确认。
func (m *Metadata) SaveReceipt(result protocol.CommandResult, instance string) error {
	if !cmdIDPattern.MatchString(result.CmdID) {
		return errors.New("指令号格式无效")
	}
	body, err := json.Marshal(result)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	acked := false
	if existing, ok := m.readReceiptLocked(result.CmdID); ok {
		if existing.Action != result.Action || existing.Instance != instance {
			return fmt.Errorf("cmd_id 已用于其他指令（action=%s instance=%s），拒绝覆盖回执", existing.Action, existing.Instance)
		}
		acked = existing.Acked
	}
	receipt := Receipt{
		CmdID: result.CmdID, Action: result.Action, Instance: instance,
		Acked: acked, SavedAt: time.Now().UnixNano(), Result: body,
	}
	return atomicWrite(m.receiptPath(result.CmdID), mustMarshal(receipt), 0600)
}

// AckReceipt 把回执标记为已确认（主控已收到 cmd_result）；回执内容保留用于重放。
func (m *Metadata) AckReceipt(cmdID string) error {
	if !cmdIDPattern.MatchString(cmdID) {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	receipt, ok := m.readReceiptLocked(cmdID)
	if !ok || receipt.Acked {
		return nil
	}
	receipt.Acked = true
	return atomicWrite(m.receiptPath(cmdID), mustMarshal(receipt), 0600)
}

// PendingReceipts 返回所有未确认回执，按落盘时间升序。
func (m *Metadata) PendingReceipts() []json.RawMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	entries, err := os.ReadDir(filepath.Join(m.dir, "receipts"))
	if err != nil {
		return nil
	}
	type item struct {
		at     int64
		cmdID  string
		result json.RawMessage
	}
	items := make([]item, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(m.dir, "receipts", entry.Name()))
		if err != nil || len(body) > 4*1024*1024 {
			continue
		}
		var receipt Receipt
		if json.Unmarshal(body, &receipt) != nil || receipt.Acked || !cmdIDPattern.MatchString(receipt.CmdID) || !json.Valid(receipt.Result) {
			continue
		}
		var result protocol.CommandResult
		if json.Unmarshal(receipt.Result, &result) != nil || result.CmdID != receipt.CmdID {
			continue
		}
		items = append(items, item{at: receipt.SavedAt, cmdID: receipt.CmdID, result: receipt.Result})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].at != items[j].at {
			return items[i].at < items[j].at
		}
		return items[i].cmdID < items[j].cmdID
	})
	out := make([]json.RawMessage, len(items))
	for i, it := range items {
		out[i] = it.result
	}
	return out
}

// Receipt 返回指定指令号的回执（含已确认的历史回执），供入口核对指令身份。
func (m *Metadata) Receipt(cmdID string) (Receipt, bool) {
	if !cmdIDPattern.MatchString(cmdID) {
		return Receipt{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.readReceiptLocked(cmdID)
}

// LookupReceipt 按 cmd_id 查找可重放的回执，并校验指令身份（实例、动作、cmd_id）。
// 实例元数据删除后仍可命中；身份不一致时视为未命中，不返回其他指令的结果。
func (m *Metadata) LookupReceipt(cmdID, action, instance string) (json.RawMessage, bool) {
	if !cmdIDPattern.MatchString(cmdID) {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if receipt, ok := m.readReceiptLocked(cmdID); ok {
		if receipt.CmdID != cmdID || receipt.Action != action || receipt.Instance != instance {
			return nil, false
		}
		var result protocol.CommandResult
		if json.Unmarshal(receipt.Result, &result) != nil || result.CmdID != cmdID {
			return nil, false
		}
		return receipt.Result, true
	}
	return m.lookupLegacyLocked(cmdID, action)
}

// lookupLegacyLocked 读取旧版本 commands/<cmd_id>.json 缓存。旧格式没有实例字段，
// 只校验 cmd_id 与动作。调用方需持有 m.mu。
func (m *Metadata) lookupLegacyLocked(cmdID, action string) (json.RawMessage, bool) {
	legacyName := cmdID + ".json"
	if !idPattern.MatchString(legacyName) {
		return nil, false
	}
	body, err := os.ReadFile(filepath.Join(m.dir, "commands", legacyName))
	if err != nil || len(body) > 1024*1024 || !json.Valid(body) {
		return nil, false
	}
	var result protocol.CommandResult
	if json.Unmarshal(body, &result) != nil || result.CmdID != cmdID || result.Action != action {
		return nil, false
	}
	return body, true
}

// CachedResult 按 cmd_id 读取缓存回执（不校验动作与实例，供内部与兼容调用）。
func (m *Metadata) CachedResult(id string) (json.RawMessage, bool) {
	if !cmdIDPattern.MatchString(id) {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if receipt, ok := m.readReceiptLocked(id); ok {
		var result protocol.CommandResult
		if json.Unmarshal(receipt.Result, &result) == nil && result.CmdID == id {
			return receipt.Result, true
		}
	}
	legacyName := id + ".json"
	if !idPattern.MatchString(legacyName) {
		return nil, false
	}
	body, err := os.ReadFile(filepath.Join(m.dir, "commands", legacyName))
	if err != nil || len(body) > 1024*1024 || !json.Valid(body) {
		return nil, false
	}
	var result struct {
		CmdID string `json:"cmd_id"`
	}
	if json.Unmarshal(body, &result) != nil || result.CmdID != id {
		return nil, false
	}
	return body, true
}

// SaveResult 保存一条已确认的回执缓存（不进入待补送队列）。
func (m *Metadata) SaveResult(id string, body []byte) error {
	if !cmdIDPattern.MatchString(id) {
		return errors.New("指令号格式无效")
	}
	if !json.Valid(body) {
		return errors.New("回执不是有效 JSON")
	}
	var result protocol.CommandResult
	_ = json.Unmarshal(body, &result)
	m.mu.Lock()
	defer m.mu.Unlock()
	receipt := Receipt{
		CmdID: id, Action: result.Action, Acked: true,
		SavedAt: time.Now().UnixNano(), Result: append(json.RawMessage(nil), body...),
	}
	return atomicWrite(m.receiptPath(id), mustMarshal(receipt), 0600)
}

// SaveRecovery 保存重装恢复信息（切换前写入，成功后删除）。
func (m *Metadata) SaveRecovery(instance string, body []byte) error {
	if !instancePattern.MatchString(instance) {
		return errors.New("实例编号非法")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	path, err := m.path("reinstall", instance+".json")
	if err != nil {
		return err
	}
	return atomicWrite(path, body, 0600)
}

func (m *Metadata) Recovery(instance string) ([]byte, error) {
	if !instancePattern.MatchString(instance) {
		return nil, errors.New("实例编号非法")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	path, err := m.path("reinstall", instance+".json")
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

// SaveRecoveryXML 保存原虚拟机定义，重装回滚时用 virsh define 恢复。
func (m *Metadata) SaveRecoveryXML(instance string, body []byte) error {
	if !instancePattern.MatchString(instance) {
		return errors.New("实例编号非法")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	path, err := m.path("reinstall", instance+".xml")
	if err != nil {
		return err
	}
	return atomicWrite(path, body, 0600)
}

func (m *Metadata) RecoveryXMLPath(instance string) (string, error) {
	if !instancePattern.MatchString(instance) {
		return "", errors.New("实例编号非法")
	}
	return m.path("reinstall", instance+".xml")
}

// DeleteRecovery 删除重装恢复记录与原定义备份。
func (m *Metadata) DeleteRecovery(instance string) error {
	if !instancePattern.MatchString(instance) {
		return errors.New("实例编号非法")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, name := range []string{instance + ".json", instance + ".xml"} {
		path, err := m.path("reinstall", name)
		if err != nil {
			return err
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// RecoveryInstances 列出仍存在重装恢复记录的实例号。
func (m *Metadata) RecoveryInstances() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	entries, err := os.ReadDir(filepath.Join(m.dir, "reinstall"))
	if err != nil {
		return nil
	}
	result := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		instance := strings.TrimSuffix(entry.Name(), ".json")
		if instancePattern.MatchString(instance) {
			result = append(result, instance)
		}
	}
	sort.Strings(result)
	return result
}

func mustMarshal(v interface{}) []byte {
	body, _ := json.Marshal(v)
	return body
}

func atomicWrite(path string, body []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err = tmp.Chmod(mode); err == nil {
		_, err = tmp.Write(body)
	}
	if syncErr := tmp.Sync(); err == nil {
		err = syncErr
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(name, path)
}
