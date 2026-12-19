package main

import (
	"context"
	"testing"
	"time"
)

func TestWorkerMetricObservations(t *testing.T) {
	start := metricSnapshot{at: time.Now(), cpuMicros: 10, peakMemory: 25, memoryLimit: 100, oomKills: 2, vcpu: 2}
	end := start
	end.at = start.at.Add(2 * time.Second)
	end.cpuMicros = 100
	end.peakMemory = 80
	end.oomKills = 3
	partial := observation(start, end, false)
	if partial == nil || partial.Complete || partial.CPUTimeMicros != 90 || partial.DurationMillis != 2000 || partial.PeakMemoryBytes != 80 || partial.OOMKills != 1 {
		t.Fatalf("incorrect partial observation: %#v", partial)
	}
	if completed := observation(start, end, true); completed == nil || !completed.Complete {
		t.Fatal("complete observation missing")
	}
	end.cpuMicros = 1
	if observation(start, end, true) != nil {
		t.Fatal("counter reset must not become sizing evidence")
	}
}

func TestReadMetricFields(t *testing.T) {
	value, err := statValue("usage_usec 92\nuser_usec 17\n", "usage_usec")
	if err != nil || value != 92 {
		t.Fatalf("unexpected %v %v", value, err)
	}
	if _, err := statValue("oom 0\n", "oom_kill"); err == nil {
		t.Fatal("missing counter accepted")
	}
}

func TestCombinedRootlessCgroupCounters(t *testing.T) {
	supervisor := metricSnapshot{cpuMicros: 100, peakMemory: 200, memoryLimit: 1000, oomKills: 1, vcpu: 4}
	user := metricSnapshot{cpuMicros: 300, peakMemory: 400, memoryLimit: 1000, oomKills: 2, vcpu: 4}
	sample, err := combineMetrics(supervisor, user)
	if err != nil || sample.cpuMicros != 400 || sample.peakMemory != 600 || sample.memoryLimit != 1000 || sample.oomKills != 3 || sample.vcpu != 4 {
		t.Fatalf("invalid combined counters: %+v %v", sample, err)
	}
	user.vcpu = 2
	if _, err := combineMetrics(supervisor, user); err == nil {
		t.Fatal("inconsistent cgroup evidence accepted")
	}
}

func TestPreparationCgroupLifetimeIncludesFinalSample(t *testing.T) {
	calls := 0
	prepared := false
	cleaned := false
	s := supervisor{prepare: func(context.Context) (executionPreparation, error) {
		prepared = true
		return executionPreparation{launch: func(context.Context, string) error {
			if !prepared || cleaned {
				t.Error("launch outside prepared session")
			}
			return nil
		}, metrics: func() (metricSnapshot, error) {
			if !prepared || cleaned {
				t.Error("metrics sampled outside prepared session")
			}
			calls++
			return metricSnapshot{at: time.Unix(int64(calls), 0), cpuMicros: uint64(calls * 10), peakMemory: 100, memoryLimit: 1000, vcpu: 2}, nil
		}, cleanup: func() {
			if calls < 2 {
				t.Error("session cleaned before final sample")
			}
			cleaned = true
		}}, nil
	}}
	if err := s.execute(context.Background(), "fixture", time.Minute); err != nil || !cleaned || s.metrics == nil || !s.metrics.Complete {
		t.Fatalf("prepared measurement failed: %+v %v", s.metrics, err)
	}
}
