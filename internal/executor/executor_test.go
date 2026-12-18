package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func workload(id int64) Workload {
	return Workload{ID: id, Attempt: 1, Repository: "owner/repo", Workflow: "ci.yml", Job: "unit", Variant: "reviewed-sha", Trusted: true, OptIn: true, CapabilitiesKnown: true}
}
func policy() Policy {
	return Policy{Enabled: true, Approvals: []Approval{{Repository: "owner/repo", Workflow: "ci.yml", Job: "unit", Variant: "reviewed-sha", Image: "ghcr.io/example/runner@sha256:" + strings.Repeat("a", 64), Limits: Resources{CPUMillis: 1000, MemoryMiB: 2048, PIDs: 128, WorkspaceMiB: 512}}}}
}
func host() Host {
	return Host{ID: "shared-host", MaxSlots: 2, CPUMillis: 2000, MemoryMiB: 4096, WorkspaceMiB: 1024}
}

func TestExecutorSelectionRequiresExplicitTrust(t *testing.T) {
	p := policy()
	base := workload(1)
	for _, test := range []struct {
		name   string
		change func(*Workload)
	}{{"default", func(w *Workload) { w.OptIn = false }}, {"untrusted", func(w *Workload) { w.Trusted = false }}, {"unknown", func(w *Workload) { w.CapabilitiesKnown = false }}, {"docker", func(w *Workload) { w.Docker = true }}, {"privileged", func(w *Workload) { w.Privileged = true }}, {"services", func(w *Workload) { w.Services = true }}, {"credentials", func(w *Workload) { w.DeploymentCredentials = true }}, {"unsupported", func(w *Workload) { w.Unsupported = true }}, {"changed revision", func(w *Workload) { w.Variant = "unreviewed" }}} {
		t.Run(test.name, func(t *testing.T) {
			w := base
			test.change(&w)
			choice, err := Select(p, w)
			if err != nil || choice.Kind != VM || choice.Reason == "" {
				t.Fatalf("unexpected choice %+v %v", choice, err)
			}
		})
	}
	choice, err := Select(p, base)
	if err != nil || choice.Kind != Container {
		t.Fatal("approved choice rejected")
	}
	p.Approvals[0].Image = "ghcr.io/example/runner:latest"
	if _, err = Select(p, base); err == nil {
		t.Fatal("mutable image accepted")
	}
}

type fakeSlot struct {
	handle    Handle
	workspace map[string]string
	running   bool
}
type fakeRuntime struct {
	slots map[string]*fakeSlot
	next  int
}

func (f *fakeRuntime) Start(_ context.Context, slot Slot, jit []byte) (Handle, error) {
	if slot.Phase != Claimed || len(jit) == 0 || f.slots[slot.Identity.Key()] != nil {
		return Handle{}, errors.New("invalid start")
	}
	f.next++
	handle := Handle{Identity: slot.Identity, RuntimeID: fmt.Sprintf("opaque-%d", f.next)}
	f.slots[slot.Identity.Key()] = &fakeSlot{handle: handle, workspace: map[string]string{}, running: true}
	return handle, nil
}
func (f *fakeRuntime) Inspect(_ context.Context, h Handle) (RuntimeState, error) {
	slot := f.slots[h.Identity.Key()]
	if slot == nil || slot.handle != h {
		return RuntimeState{}, errors.New("unknown generation")
	}
	return RuntimeState{Running: slot.running}, nil
}
func (f *fakeRuntime) Stop(_ context.Context, h Handle) error {
	slot := f.slots[h.Identity.Key()]
	if slot == nil || slot.handle != h {
		return errors.New("unknown generation")
	}
	slot.running = false
	return nil
}
func (f *fakeRuntime) Cleanup(_ context.Context, h Handle) error {
	slot := f.slots[h.Identity.Key()]
	if slot == nil || slot.handle != h {
		return errors.New("unknown generation")
	}
	delete(f.slots, h.Identity.Key())
	return nil
}
func (f *fakeRuntime) write(h Handle, path, value string) error {
	slot := f.slots[h.Identity.Key()]
	if slot == nil || slot.handle != h || !slot.running {
		return errors.New("slot unavailable")
	}
	slot.workspace[path] = value
	return nil
}
func (f *fakeRuntime) read(h Handle, path string) string {
	slot := f.slots[h.Identity.Key()]
	if slot == nil || slot.handle != h || !slot.running {
		return ""
	}
	return slot.workspace[path]
}

func TestNeighborStopIsolationAndAttribution(t *testing.T) {
	now := time.Now().UTC()
	ctx := context.Background()
	l := New()
	p := policy()
	h := host()
	runtime := fakeRuntime{slots: map[string]*fakeSlot{}}
	reserve := func(id int64) Slot {
		slot, created, err := l.Reserve(h, workload(id), p, now)
		if err != nil || !created {
			t.Fatalf("reserve %d: %+v %v", id, slot, err)
		}
		return slot
	}
	start := func(slot Slot, jit string) Handle {
		claimed, granted := l.Claim(slot.Identity)
		if !granted {
			t.Fatal("claim failed")
		}
		if _, replay := l.Claim(slot.Identity); replay {
			t.Fatal("duplicate JIT authorization")
		}
		handle, err := runtime.Start(ctx, claimed, []byte(jit))
		if err != nil || !l.Started(slot.Identity, handle.RuntimeID, now) {
			t.Fatal("start failed")
		}
		return handle
	}
	a := start(reserve(1), "fixture-secret-a")
	b := start(reserve(2), "fixture-secret-b")
	if _, created, _ := l.Reserve(h, workload(3), p, now); created {
		t.Fatal("host resource cap exceeded")
	}
	if err := runtime.write(a, "file", "job-a-only"); err != nil {
		t.Fatal(err)
	}
	if runtime.read(b, "file") != "" {
		t.Fatal("neighbor workspace leaked")
	}
	runtime.write(b, "file", "job-b-only")
	if _, stopped := l.Stop(a.Identity, now.Add(time.Second)); !stopped {
		t.Fatal("stop not recorded")
	}
	if err := runtime.Stop(ctx, a); err != nil {
		t.Fatal(err)
	}
	if state, _ := runtime.Inspect(ctx, b); !state.Running || runtime.read(b, "file") != "job-b-only" {
		t.Fatal("neighbor stopped or lost workspace")
	}
	if _, created, _ := l.Reserve(h, workload(3), p, now); created {
		t.Fatal("stopping slot released before cleanup")
	}
	if l.Complete(a.Identity, b.RuntimeID, Metrics{Outcome: "success"}, now) {
		t.Fatal("neighbor attribution accepted")
	}
	if !l.RecordStopped(a.Identity, a.RuntimeID, Metrics{Outcome: "canceled", Duration: time.Second, CostMicros: 2}) {
		t.Fatal("stop metrics missing")
	}
	if err := runtime.Cleanup(ctx, a); err != nil || !l.Released(a.Identity, a.RuntimeID) {
		t.Fatal("first cleanup failed")
	}
	if runtime.read(a, "file") != "" {
		t.Fatal("stopped slot workspace survived cleanup")
	}
	if _, created, _ := l.Reserve(h, workload(1), p, now); created {
		t.Fatal("canceled job resurrected")
	}
	if !l.Complete(b.Identity, b.RuntimeID, Metrics{Outcome: "success", Duration: 2 * time.Second, CostMicros: 4, Complete: true}, now.Add(2*time.Second)) {
		t.Fatal("neighbor completion failed")
	}
	if err := runtime.Cleanup(ctx, b); err != nil || !l.Released(b.Identity, b.RuntimeID) {
		t.Fatal("neighbor cleanup failed")
	}
	encoded, _ := json.Marshal(l)
	if strings.Contains(string(encoded), "fixture-secret") {
		t.Fatal("JIT credential persisted")
	}
	if l.Slots[a.Identity.Key()].Metrics.CostMicros != 2 || l.Slots[b.Identity.Key()].Metrics.CostMicros != 4 || len(runtime.slots) != 0 {
		t.Fatal("job metrics or cleanup incorrect")
	}
	var restored Ledger
	if json.Unmarshal(encoded, &restored) != nil {
		t.Fatal("persisted state reload failed")
	}
	if _, created, _ := restored.Reserve(h, workload(2), p, now); created {
		t.Fatal("completed attempt reran after reload")
	}
}
