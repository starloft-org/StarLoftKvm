package runner

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

type Metadata struct {
	mu  sync.Mutex
	dir string
}

func NewMetadata(dir string) (*Metadata, error) {
	if err := os.MkdirAll(filepath.Join(dir, "commands"), 0700); err != nil {
		return nil, err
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

func (m *Metadata) SaveInstance(p CreateParams) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	path, err := m.path("instances", p.InstanceNo+".json")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return atomicWrite(path, []byte(p.Marshal()), 0600)
}

func (m *Metadata) Instance(instanceNo string) (CreateParams, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	path, err := m.path("instances", instanceNo+".json")
	if err != nil {
		return CreateParams{}, err
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return CreateParams{}, err
	}
	var p CreateParams
	return p, json.Unmarshal(body, &p)
}

func (m *Metadata) DeleteInstance(instanceNo string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	path, err := m.path("instances", instanceNo+".json")
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (m *Metadata) Instances() []CreateParams {
	m.mu.Lock()
	defer m.mu.Unlock()
	entries, _ := os.ReadDir(filepath.Join(m.dir, "instances"))
	result := make([]CreateParams, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(m.dir, "instances", e.Name()))
		if err != nil {
			continue
		}
		var p CreateParams
		if json.Unmarshal(body, &p) == nil {
			result = append(result, p)
		}
	}
	return result
}

func (m *Metadata) CachedResult(id string) (json.RawMessage, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	path, err := m.path("commands", id+".json")
	if err != nil {
		return nil, false
	}
	body, err := os.ReadFile(path)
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

func (m *Metadata) SaveResult(id string, body []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	path, err := m.path("commands", id+".json")
	if err != nil {
		return err
	}
	return atomicWrite(path, body, 0600)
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
