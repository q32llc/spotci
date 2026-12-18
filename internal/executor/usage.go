package executor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Usage struct {
	CPUTimeMicros   int64     `json:"cpu_time_micros"`
	PeakMemoryBytes int64     `json:"peak_memory_bytes"`
	OOMKills        int64     `json:"oom_kills"`
	MeasuredAt      time.Time `json:"measured_at"`
	Complete        bool      `json:"complete"`
}

func readStat(path, key string) (int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == key {
			return strconv.ParseInt(fields[1], 10, 64)
		}
	}
	return 0, errors.New("cgroup counter unavailable")
}

// SampleUsage reads cumulative counters from the exact running container's
// cgroup v2, never another slot or an aggregate host counter. Capture samples
// while the container is alive; if the cgroup disappears, report incomplete.
func (d *Docker) SampleUsage(ctx context.Context, handle Handle) (Usage, error) {
	result := Usage{MeasuredAt: time.Now().UTC()}
	id, err := d.find(ctx, handle)
	if err != nil {
		return result, err
	}
	if id == "" {
		return result, errors.New("container slot is absent")
	}
	raw, err := d.docker(ctx, "container", "inspect", "--format={{.State.Pid}}", id)
	if err != nil {
		return result, errors.New("container process unavailable")
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return result, nil
	}
	group, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return result, nil
	}
	path := ""
	for _, line := range strings.Split(string(group), "\n") {
		if strings.HasPrefix(line, "0::/") {
			path = strings.TrimPrefix(line, "0::")
			break
		}
	}
	// A stale/reused PID or mismatched cgroup cannot expose a sibling's data.
	leaf := filepath.Base(path)
	if leaf != id && leaf != "docker-"+id+".scope" {
		return result, nil
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return result, nil
	}
	root := filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(path, "/"))
	cpu, cpuErr := readStat(filepath.Join(root, "cpu.stat"), "usage_usec")
	memoryRaw, memReadErr := os.ReadFile(filepath.Join(root, "memory.peak"))
	memory, memErr := strconv.ParseInt(strings.TrimSpace(string(memoryRaw)), 10, 64)
	oom, oomErr := readStat(filepath.Join(root, "memory.events"), "oom_kill")
	if cpuErr != nil || memReadErr != nil || memErr != nil || oomErr != nil || cpu < 0 || memory < 0 || oom < 0 {
		return result, nil
	}
	result.CPUTimeMicros = cpu
	result.PeakMemoryBytes = memory
	result.OOMKills = oom
	result.Complete = true
	return result, nil
}
