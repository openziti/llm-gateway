package harness

import (
	"context"
	"encoding/csv"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/michaelquigley/df/dl"
)

const (
	gpuQuery     = "--query-gpu=index,uuid,name,memory.used,memory.total,utilization.gpu"
	processQuery = "--query-compute-apps=gpu_uuid,pid,used_memory"
	csvFormat    = "--format=csv,noheader,nounits"
)

type gpuSampler struct {
	exec     execCommand
	readFile func(string) ([]byte, error)
	runners  []*systemdRunner
	mu       sync.RWMutex
	latest   []GPU
}

func (s *gpuSampler) run(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	logged := false
	for {
		sampleCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		gpus, err := s.sample(sampleCtx)
		cancel()
		if err != nil && ctx.Err() == nil && !logged {
			dl.Warnf("harness GPU figures unavailable: %v", err)
			logged = true
		}
		s.mu.Lock()
		s.latest = gpus
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *gpuSampler) snapshot() []GPU {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.latest // a published sample is immutable
}

func (s *gpuSampler) sample(ctx context.Context) ([]GPU, error) {
	rows, err := s.query(ctx, gpuQuery, 6)
	if err != nil {
		return nil, err
	}
	gpus := make([]GPU, 0, len(rows))
	for _, row := range rows {
		index, indexErr := strconv.Atoi(row[0])
		used, usedErr := strconv.ParseInt(row[3], 10, 64)
		total, totalErr := strconv.ParseInt(row[4], 10, 64)
		utilization, utilErr := strconv.ParseFloat(row[5], 64)
		if indexErr != nil || usedErr != nil || totalErr != nil || utilErr != nil {
			return nil, fmt.Errorf("nvidia-smi returned invalid figures for GPU %q", row[0])
		}
		gpus = append(gpus, GPU{Index: index, UUID: row[1], Name: row[2], MemoryUsedMiB: &used,
			MemoryTotalMiB: &total, UtilizationPct: &utilization})
	}
	apps, err := s.query(ctx, processQuery, 3)
	if err != nil {
		return nil, err
	}
	var groups []string
	if len(apps) != 0 {
		groups, err = s.engineGroups(ctx)
		if err != nil {
			return nil, err
		}
	}
	memory := make(map[string]int64)
	for _, app := range apps {
		pid, err := strconv.Atoi(app[1])
		if err != nil || pid <= 0 {
			return nil, fmt.Errorf("nvidia-smi returned invalid process ID %q", app[1])
		}
		if s.engineProcess(pid, groups) {
			used, err := strconv.ParseInt(app[2], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("nvidia-smi returned invalid memory use for process %d", pid)
			}
			memory[app[0]] += used
		}
	}
	for i := range gpus {
		gpu := &gpus[i]
		other := *gpu.MemoryUsedMiB - memory[gpu.UUID]
		gpu.OtherMiB = &other
	}
	return gpus, nil
}

func (s *gpuSampler) query(ctx context.Context, fields string, columns int) ([][]string, error) {
	data, err := s.exec(ctx, "nvidia-smi", fields, csvFormat)
	if err != nil {
		return nil, fmt.Errorf("nvidia-smi: %w", commandError(data, err))
	}
	reader := csv.NewReader(strings.NewReader(string(data)))
	reader.FieldsPerRecord = columns
	reader.TrimLeadingSpace = true
	rows, err := reader.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("read nvidia-smi output: %w", err)
	}
	for _, row := range rows {
		for i := range row {
			row[i] = strings.TrimSpace(row[i])
		}
	}
	return rows, nil
}

func (s *gpuSampler) engineGroups(ctx context.Context) ([]string, error) {
	var groups []string
	for _, runner := range s.runners {
		for _, name := range runner.units {
			unit, err := runner.show(ctx, name)
			if err != nil {
				return nil, err
			}
			if group := unit["ControlGroup"]; group != "" {
				groups = append(groups, group)
			}
		}
	}
	return groups, nil
}

func (s *gpuSampler) engineProcess(pid int, groups []string) bool {
	if len(groups) == 0 {
		return false
	}
	data, err := s.readFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 || (parts[0] != "0" && parts[1] != "name=systemd") {
			continue
		}
		for _, group := range groups {
			if parts[2] == group || strings.HasPrefix(parts[2], group+"/") {
				return true
			}
		}
	}
	return false
}
