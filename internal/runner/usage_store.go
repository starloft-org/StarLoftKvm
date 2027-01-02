package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/starloft/starloft-server-agent/internal/protocol"
)

const usageQueryMaxRange = 31 * 24 * time.Hour

func (r *Runner) usageRoot() string {
	return filepath.Join(r.metadata.dir, "usage")
}

func usageDayName(t time.Time) string {
	return t.Format("2006-01-02")
}

func usageDayNames(from, to time.Time) []string {
	start := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, from.Location())
	end := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, to.Location())
	days := make([]string, 0, 8)
	for day := start; !day.After(end); day = day.AddDate(0, 0, 1) {
		days = append(days, usageDayName(day))
	}
	return days
}

func appendUsageJSONL(path string, value interface{}) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	body = append(body, '\n')
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func readUsageJSONL(path string, scan func([]byte) error) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if err := scan([]byte(line)); err != nil {
			continue
		}
	}
	return scanner.Err()
}

// RecordUsage 在每个 5 分钟边界采集一次宿主机与全部实例，并追加到被控端本地按天文件。
func (r *Runner) RecordUsage(ctx context.Context, now time.Time) error {
	if now.Minute()%5 != 0 {
		return nil
	}
	instances := r.CollectInstanceUsages(ctx)
	host := r.CollectHostUsage()
	r.usageStoreMu.Lock()
	defer r.usageStoreMu.Unlock()
	day := usageDayName(now)
	path := filepath.Join(r.usageRoot(), "host", day+".jsonl")
	if err := appendUsageJSONL(path, protocol.StoredHostUsage{Timestamp: now.Unix(), UsageMetrics: host.UsageMetrics}); err != nil {
		return fmt.Errorf("保存宿主机用量失败: %w", err)
	}
	for _, item := range instances {
		path := filepath.Join(r.usageRoot(), "instances", item.InstanceNo, day+".jsonl")
		if err := appendUsageJSONL(path, protocol.StoredInstanceUsage{
			Timestamp: now.Unix(), InstanceNo: item.InstanceNo, UsageMetrics: item.UsageMetrics,
		}); err != nil {
			return fmt.Errorf("保存实例用量失败 instance=%s: %w", item.InstanceNo, err)
		}
	}
	return nil
}

// QueryUsage 按时间范围读取本地用量历史，供主控按需查询。
func (r *Runner) QueryUsage(ctx context.Context, q protocol.UsageQuery) (protocol.UsageQueryResult, error) {
	now := time.Now()
	if q.Live {
		switch strings.ToLower(strings.TrimSpace(q.Scope)) {
		case "host":
			host := r.collectHostUsage(true)
			return protocol.UsageQueryResult{Host: []protocol.StoredHostUsage{{
				Timestamp: now.Unix(), UsageMetrics: host.UsageMetrics,
			}}}, nil
		case "instance":
			instanceNo := strings.TrimSpace(q.InstanceNo)
			if !instancePattern.MatchString(instanceNo) {
				return protocol.UsageQueryResult{}, errors.New("实例编号无效")
			}
			rec, err := r.metadata.Record(instanceNo)
			if err != nil {
				return protocol.UsageQueryResult{}, errors.New("实例不存在或已删除")
			}
			item, ok := r.collectInstanceUsage(ctx, rec, true)
			if !ok {
				return protocol.UsageQueryResult{}, errors.New("采集实例实时用量失败")
			}
			return protocol.UsageQueryResult{Instances: []protocol.StoredInstanceUsage{{
				Timestamp: now.Unix(), InstanceNo: item.InstanceNo, UsageMetrics: item.UsageMetrics,
			}}}, nil
		default:
			return protocol.UsageQueryResult{}, errors.New("实时用量查询范围无效，仅支持 host 或 instance")
		}
	}
	to := q.To
	if to <= 0 {
		to = now.Unix()
	}
	from := q.From
	if from <= 0 {
		from = to - int64(time.Hour/time.Second)
	}
	if from > to {
		return protocol.UsageQueryResult{}, errors.New("用量查询起始时间不能晚于结束时间")
	}
	if time.Duration(to-from)*time.Second > usageQueryMaxRange {
		return protocol.UsageQueryResult{}, errors.New("用量查询范围不能超过 31 天")
	}
	fromTime, toTime := time.Unix(from, 0), time.Unix(to, 0)
	days := usageDayNames(fromTime, toTime)
	r.usageStoreMu.Lock()
	defer r.usageStoreMu.Unlock()

	switch strings.ToLower(strings.TrimSpace(q.Scope)) {
	case "host":
		out := make([]protocol.StoredHostUsage, 0, 256)
		for _, day := range days {
			if err := ctx.Err(); err != nil {
				return protocol.UsageQueryResult{}, err
			}
			path := filepath.Join(r.usageRoot(), "host", day+".jsonl")
			if err := readUsageJSONL(path, func(line []byte) error {
				var row protocol.StoredHostUsage
				if err := json.Unmarshal(line, &row); err != nil {
					return err
				}
				if row.Timestamp >= from && row.Timestamp <= to {
					out = append(out, row)
				}
				return nil
			}); err != nil {
				return protocol.UsageQueryResult{}, err
			}
		}
		sort.SliceStable(out, func(i, j int) bool { return out[i].Timestamp < out[j].Timestamp })
		return protocol.UsageQueryResult{Host: out}, nil
	case "instance":
		instanceNo := strings.TrimSpace(q.InstanceNo)
		if !instancePattern.MatchString(instanceNo) {
			return protocol.UsageQueryResult{}, errors.New("实例编号无效")
		}
		instanceDir := filepath.Join(r.usageRoot(), "instances", instanceNo)
		if _, statErr := os.Stat(instanceDir); statErr != nil {
			if _, metaErr := r.metadata.Record(instanceNo); metaErr != nil {
				return protocol.UsageQueryResult{}, errors.New("实例不存在或已删除")
			}
			return protocol.UsageQueryResult{Instances: []protocol.StoredInstanceUsage{}}, nil
		}
		out := make([]protocol.StoredInstanceUsage, 0, 256)
		for _, day := range days {
			if err := ctx.Err(); err != nil {
				return protocol.UsageQueryResult{}, err
			}
			path := filepath.Join(r.usageRoot(), "instances", instanceNo, day+".jsonl")
			if err := readUsageJSONL(path, func(line []byte) error {
				var row protocol.StoredInstanceUsage
				if err := json.Unmarshal(line, &row); err != nil {
					return err
				}
				if row.Timestamp >= from && row.Timestamp <= to {
					out = append(out, row)
				}
				return nil
			}); err != nil {
				return protocol.UsageQueryResult{}, err
			}
		}
		sort.SliceStable(out, func(i, j int) bool { return out[i].Timestamp < out[j].Timestamp })
		return protocol.UsageQueryResult{Instances: out}, nil
	default:
		return protocol.UsageQueryResult{}, errors.New("用量查询范围无效，仅支持 host 或 instance")
	}
}
