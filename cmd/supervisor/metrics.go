package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

type metricSnapshot struct {
	at                                           time.Time
	cpuMicros, peakMemory, memoryLimit, oomKills uint64
	vcpu                                         int
}

func statValue(data, key string) (uint64, error) {
	for _, line := range strings.Split(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == key {
			return strconv.ParseUint(fields[1], 10, 64)
		}
	}
	return 0, errors.New("missing worker metric")
}

// Systemd puts the supervisor and every child in a read-only-to-the-job cgroup.
// Measure the whole service, including runner overhead, conservatively.
func readCPUMemory() (metricSnapshot, error) {
	var sample metricSnapshot
	group, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return sample, err
	}
	var path string
	for _, line := range strings.Split(string(group), "\n") {
		if strings.HasPrefix(line, "0::/") {
			path = filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(line, "0::/"))
			break
		}
	}
	if path == "" {
		return sample, errors.New("cgroup v2 unavailable")
	}
	cpu, err := os.ReadFile(filepath.Join(path, "cpu.stat"))
	if err != nil {
		return sample, err
	}
	sample.cpuMicros, err = statValue(string(cpu), "usage_usec")
	if err != nil {
		return sample, err
	}
	peak, err := os.ReadFile(filepath.Join(path, "memory.peak"))
	if err != nil {
		return sample, err
	}
	sample.peakMemory, err = strconv.ParseUint(strings.TrimSpace(string(peak)), 10, 64)
	if err != nil {
		return sample, err
	}
	mem, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return sample, err
	}
	limitKB, err := statValue(string(mem), "MemTotal:")
	if err != nil || limitKB == 0 {
		return sample, errors.New("memory capacity unavailable")
	}
	sample.memoryLimit = limitKB * 1024
	limit, err := os.ReadFile(filepath.Join(path, "memory.max"))
	if err != nil {
		return sample, err
	}
	if strings.TrimSpace(string(limit)) != "max" {
		v, e := strconv.ParseUint(strings.TrimSpace(string(limit)), 10, 64)
		if e != nil {
			return sample, e
		}
		if v < sample.memoryLimit {
			sample.memoryLimit = v
		}
	}
	events, err := os.ReadFile(filepath.Join(path, "memory.events"))
	if err != nil {
		return sample, err
	}
	sample.oomKills, err = statValue(string(events), "oom_kill")
	if err != nil {
		return sample, err
	}
	sample.vcpu = runtime.NumCPU()
	sample.at = time.Now().UTC()
	return sample, nil
}

func observation(start, end metricSnapshot, complete bool) *contract.WorkerMetrics {
	duration := end.at.Sub(start.at).Milliseconds()
	if duration <= 0 || end.cpuMicros < start.cpuMicros || end.oomKills < start.oomKills || end.memoryLimit == 0 || end.peakMemory == 0 || end.vcpu < 1 || start.vcpu != end.vcpu || start.memoryLimit != end.memoryLimit {
		return nil
	}
	return &contract.WorkerMetrics{MeasuredAt: end.at, DurationMillis: duration, CPUTimeMicros: end.cpuMicros - start.cpuMicros, PeakMemoryBytes: end.peakMemory, MemoryLimitBytes: end.memoryLimit, VCPU: end.vcpu, OOMKills: end.oomKills - start.oomKills, Complete: complete}
}
