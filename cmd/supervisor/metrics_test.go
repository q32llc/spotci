package main

import (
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
