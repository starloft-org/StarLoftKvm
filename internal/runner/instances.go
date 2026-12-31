package runner

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// managedMarker 是本地实例元数据的受管标记。删除/重装前用它确认同名域属于本 Agent，
// 标记缺失（历史记录）按受管处理，避免升级后不认旧实例；完全不存在的记录一律视为外部实例。
const managedMarker = "starloft-server-agent"

// InstanceRecord 是本 Agent 维护的实例元数据，落在 state_dir/instances/<实例号>.json。
type InstanceRecord struct {
	InstanceNo string       `json:"instance_no"`
	ManagedBy  string       `json:"managed_by"`
	DiskPath   string       `json:"disk_path"`
	DomainUUID string       `json:"domain_uuid,omitempty"`
	CreatedAt  int64        `json:"created_at"`
	Params     CreateParams `json:"params"`
}

// Managed 表示记录带有本 Agent 的受管标记（或为标记出现前的历史记录）。
func (rec InstanceRecord) Managed() bool {
	return rec.ManagedBy == "" || rec.ManagedBy == managedMarker
}

func (m *Metadata) instancePath(instanceNo string) (string, error) {
	if !instancePattern.MatchString(instanceNo) {
		return "", errors.New("实例编号非法")
	}
	return filepath.Join(m.dir, "instances", instanceNo+".json"), nil
}

// SaveRecord 保存实例元数据。写入前补齐受管标记与创建时间，实例号必须与参数一致。
func (m *Metadata) SaveRecord(rec InstanceRecord) error {
	if !instancePattern.MatchString(rec.InstanceNo) {
		return errors.New("实例编号非法")
	}
	if rec.Params.InstanceNo != "" && rec.Params.InstanceNo != rec.InstanceNo {
		return errors.New("实例元数据与实例号不一致")
	}
	rec.Params.InstanceNo = rec.InstanceNo
	if rec.ManagedBy == "" {
		rec.ManagedBy = managedMarker
	}
	if rec.CreatedAt == 0 {
		rec.CreatedAt = time.Now().Unix()
	}
	if rec.DomainUUID != "" && rec.Params.DomainUUID == "" {
		rec.Params.DomainUUID = rec.DomainUUID
	}
	path, err := m.instancePath(rec.InstanceNo)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return atomicWrite(path, mustMarshal(rec), 0600)
}

// SaveInstance 按建机参数保存实例元数据（不带域 UUID 与磁盘路径，由调用方补全记录时使用 SaveRecord）。
func (m *Metadata) SaveInstance(p CreateParams) error {
	return m.SaveRecord(InstanceRecord{InstanceNo: p.InstanceNo, Params: p, DomainUUID: p.DomainUUID})
}

// Record 读取实例元数据，兼容旧版直接存放 CreateParams 的文件。
func (m *Metadata) Record(instanceNo string) (InstanceRecord, error) {
	path, err := m.instancePath(instanceNo)
	if err != nil {
		return InstanceRecord{}, err
	}
	m.mu.Lock()
	body, readErr := os.ReadFile(path)
	m.mu.Unlock()
	if readErr != nil {
		return InstanceRecord{}, readErr
	}
	var rec InstanceRecord
	if json.Unmarshal(body, &rec) == nil && rec.InstanceNo == instanceNo {
		if rec.Params.InstanceNo == "" {
			rec.Params.InstanceNo = instanceNo
		}
		if rec.DomainUUID == "" {
			rec.DomainUUID = rec.Params.DomainUUID
		}
		return rec, nil
	}
	var legacy CreateParams
	if json.Unmarshal(body, &legacy) == nil && legacy.InstanceNo == instanceNo {
		return InstanceRecord{InstanceNo: instanceNo, Params: legacy, DomainUUID: legacy.DomainUUID}, nil
	}
	return InstanceRecord{}, errors.New("实例元数据格式无效")
}

// Instance 读取实例元数据中的建机参数。
func (m *Metadata) Instance(instanceNo string) (CreateParams, error) {
	rec, err := m.Record(instanceNo)
	if err != nil {
		return CreateParams{}, err
	}
	return rec.Params, nil
}

// DeleteInstance 删除实例元数据；不存在时视为成功。
func (m *Metadata) DeleteInstance(instanceNo string) error {
	path, err := m.instancePath(instanceNo)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Records 列出全部实例元数据，按实例号升序。
func (m *Metadata) Records() []InstanceRecord {
	dir := filepath.Join(m.dir, "instances")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	result := make([]InstanceRecord, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		instance := strings.TrimSuffix(entry.Name(), ".json")
		if !instancePattern.MatchString(instance) {
			continue
		}
		rec, err := m.Record(instance)
		if err != nil {
			continue
		}
		result = append(result, rec)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].InstanceNo < result[j].InstanceNo })
	return result
}

// Instances 列出全部实例的建机参数。
func (m *Metadata) Instances() []CreateParams {
	records := m.Records()
	result := make([]CreateParams, 0, len(records))
	for _, rec := range records {
		result = append(result, rec.Params)
	}
	return result
}
