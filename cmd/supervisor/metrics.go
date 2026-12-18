package main

import (
	"errors"
	"math"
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
func supervisorCgroup() (string, error) {
	group, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", err
	}
	var path string
	for _, line := range strings.Split(string(group), "\n") {
		if strings.HasPrefix(line, "0::/") {
			path = filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(line, "0::/"))
			break
		}
	}
	if path == "" {
		return "", errors.New("cgroup v2 unavailable")
	}
	return path, nil
}

func readCPUMemory() (metricSnapshot, error) {
	path, err := supervisorCgroup()
	if err != nil {
		return metricSnapshot{}, err
	}
	return readCgroupMetrics(path)
}

func readCgroupMetrics(path string) (metricSnapshot, error) {
	var sample metricSnapshot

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

// Rootless Docker containers delegated to the job user's systemd slice are
// outside the supervisor service cgroup. Read both independent trees before
// launching the job and while the user manager still exists after completion.
func readCPUMemoryWithUser(uid uint32) (metricSnapshot, error) {
	servicePath, err := supervisorCgroup()
	if err != nil {
		return metricSnapshot{}, err
	}
	userPath := filepath.Join("/sys/fs/cgroup/user.slice", "user-"+strconv.FormatUint(uint64(uid), 10)+".slice")
	first, err := readCgroupMetrics(servicePath)
	if err != nil {
		return metricSnapshot{}, err
	}
	// Avoid double counting if a customer service hierarchy already contains
	// the user slice (the standard systemd supervisor is a separate subtree).
	relative, err := filepath.Rel(servicePath, userPath)
	if err != nil {
		return metricSnapshot{}, err
	}
	if relative == "." || (!strings.HasPrefix(relative, ".."+string(filepath.Separator)) && relative != "..") {
		return first, nil
	}
	second, err := readCgroupMetrics(userPath)
	if err != nil {
		return metricSnapshot{}, err
	}
	return combineMetrics(first, second)
}
func combineMetrics(first, second metricSnapshot) (metricSnapshot, error) {
	if first.vcpu != second.vcpu || first.cpuMicros > math.MaxUint64-second.cpuMicros || first.peakMemory > math.MaxUint64-second.peakMemory || first.oomKills > math.MaxUint64-second.oomKills {
		return metricSnapshot{}, errors.New("worker cgroup counters cannot be combined")
	}
	first.cpuMicros += second.cpuMicros
	first.peakMemory += second.peakMemory
	first.oomKills += second.oomKills
	// Summing separate peak values is conservative even when their peaks occur
	// at different times. Physical memory capacity must never be summed.
	first.memoryLimit = min(first.memoryLimit, second.memoryLimit)
	first.at = time.Now().UTC()
	return first, nil
}
