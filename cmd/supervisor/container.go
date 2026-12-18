package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/executor"
)

type sharedHost struct {
	supervisor *supervisor
	runtime    *executor.Docker
	journal    string
	mu         sync.Mutex
	slots      map[string]executor.Handle
	active     map[string]bool
	workers    sync.WaitGroup
}

func wireSlot(identity executor.Identity) contract.ContainerIdentity {
	return contract.ContainerIdentity{HostID: identity.HostID, JobKey: identity.JobKey, Generation: identity.Generation}
}
func localSlot(identity contract.ContainerIdentity) executor.Identity {
	return executor.Identity{HostID: identity.HostID, JobKey: identity.JobKey, Generation: identity.Generation}
}
func (h *sharedHost) event(ctx context.Context, event contract.ContainerEvent) (contract.ContainerResponse, error) {
	var response contract.ContainerResponse
	s := h.supervisor
	event.InstanceID = s.instanceID
	event.InstanceName = s.instanceName
	token, err := s.metadata(ctx, "instance/service-accounts/default/identity?format=full&audience="+url.QueryEscape(s.controllerURL))
	if err != nil {
		return response, err
	}
	data, err := json.Marshal(event)
	if err != nil {
		return response, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.controllerURL+contract.ContainerWorkerPath, bytes.NewReader(data))
	if err != nil {
		return response, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("X-SpotCI-Identity", token)
	request.Header.Set("Content-Type", "application/json")
	result, err := s.client.Do(request)
	if err != nil {
		return response, err
	}
	defer result.Body.Close()
	if result.StatusCode != http.StatusOK {
		return response, fmt.Errorf("container controller HTTP %d", result.StatusCode)
	}
	if err = json.NewDecoder(io.LimitReader(result.Body, 128<<10)).Decode(&response); err != nil {
		return response, errors.New("invalid container controller response")
	}
	return response, nil
}

func (h *sharedHost) inventory() []contract.ContainerIdentity {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]contract.ContainerIdentity, 0, len(h.slots))
	for _, slot := range h.slots {
		out = append(out, wireSlot(slot.Identity))
	}
	return out
}
func (h *sharedHost) path(identity executor.Identity) string {
	return filepath.Join(h.journal, fmt.Sprintf("%d.json", identity.Generation))
}
func (h *sharedHost) save(handle executor.Handle) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	file, err := os.CreateTemp(h.journal, ".slot-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err = json.NewEncoder(file).Encode(handle); err != nil {
		file.Close()
		return err
	}
	if err = errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	if err = os.Rename(file.Name(), h.path(handle.Identity)); err != nil {
		return err
	}
	dir, err := os.Open(h.journal)
	if err != nil {
		return err
	}
	if err = errors.Join(dir.Sync(), dir.Close()); err != nil {
		return err
	}
	h.slots[handle.Identity.Key()] = handle
	return nil
}
func (h *sharedHost) forget(identity executor.Identity) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := os.Remove(h.path(identity)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	delete(h.slots, identity.Key())
	return nil
}
func (h *sharedHost) retry(ctx context.Context, event contract.ContainerEvent) (contract.ContainerResponse, error) {
	for {
		response, err := h.event(ctx, event)
		if err == nil {
			return response, nil
		}
		if !pause(ctx, retryDelay) {
			return response, ctx.Err()
		}
	}
}
func (h *sharedHost) cleanup(handle executor.Handle) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := h.runtime.Cleanup(ctx, handle); err != nil {
		return err
	}
	identity := wireSlot(handle.Identity)
	if _, err := h.retry(ctx, contract.ContainerEvent{Kind: "released", Identity: &identity, RuntimeID: handle.RuntimeID}); err != nil {
		return err
	}
	return h.forget(handle.Identity)
}
func (h *sharedHost) recover(ctx context.Context) error {
	if err := os.MkdirAll(h.journal, 0700); err != nil {
		return err
	}
	entries, err := os.ReadDir(h.journal)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(h.journal, entry.Name()))
		if err != nil {
			return err
		}
		var handle executor.Handle
		if json.Unmarshal(raw, &handle) != nil || handle.Identity.HostID != h.supervisor.instanceID || h.path(handle.Identity) != filepath.Join(h.journal, entry.Name()) {
			return errors.New("invalid container slot journal")
		}
		h.slots[handle.Identity.Key()] = handle
		// An uncertain prior listener is never restarted. Clean up only this
		// exact generation and report it before admitting more work.
		if err = h.cleanup(handle); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (h *sharedHost) runSlot(ctx context.Context, assignment contract.ContainerAssignment, jit string) {
	defer h.workers.Done()
	defer func() { h.mu.Lock(); delete(h.active, localSlot(assignment.Identity).Key()); h.mu.Unlock() }()
	identity := localSlot(assignment.Identity)
	wire := wireSlot(identity)
	handle := executor.Handle{Identity: identity}
	defer func() {
		if err := h.cleanup(handle); err != nil {
			log.Printf("container generation cleanup pending: %v", err)
		}
	}()
	slot := executor.Slot{Identity: identity, Phase: executor.Claimed, Decision: executor.Decision{Kind: executor.Container, Image: assignment.Image, Limits: executor.Resources{CPUMillis: assignment.CPUMillis, MemoryMiB: assignment.MemoryMiB, PIDs: assignment.PIDs, WorkspaceMiB: assignment.WorkspaceMiB}}}
	secret := []byte(jit)
	jit = ""
	started, err := h.runtime.Start(ctx, slot, secret)
	clear(secret)
	handle = started
	if handle.RuntimeID != "" {
		if saveErr := h.save(handle); saveErr != nil {
			log.Printf("container journal update failed: %v", saveErr)
			return
		}
		response, reportErr := h.retry(ctx, contract.ContainerEvent{Kind: "started", Identity: &wire, RuntimeID: handle.RuntimeID})
		if reportErr != nil {
			return
		}
		if response.Action == "stop" {
			_ = h.runtime.Stop(ctx, handle)
		}
	}
	if err != nil {
		log.Printf("container start failed: %v", err)
		return
	}
	latest := executor.Usage{}
	start := time.Now()
	var state executor.RuntimeState
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	heartbeat := time.NewTicker(10 * time.Second)
	defer heartbeat.Stop()
	canceled := false
	lastInspection := time.Now()
	for {
		observed, inspectErr := h.runtime.Inspect(ctx, handle)
		if inspectErr == nil {
			lastInspection = time.Now()
			state = observed
			if !state.Running && !state.FinishedAt.IsZero() {
				break
			}
			if !state.Running && state.StartedAt.IsZero() && time.Since(start) > 2*time.Minute {
				break
			}
		}
		if time.Since(lastInspection) > 2*time.Minute {
			break
		}
		if sample, sampleErr := h.runtime.SampleUsage(ctx, handle); sampleErr == nil && sample.Complete {
			latest = sample
		}
		select {
		case <-ctx.Done():
			canceled = true
			stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			_ = h.runtime.Stop(stopCtx, handle)
			cancel()
			goto finish
		case <-heartbeat.C:
			response, eventErr := h.event(ctx, contract.ContainerEvent{Kind: "heartbeat", Identity: &wire, RuntimeID: handle.RuntimeID})
			if eventErr == nil && response.Action == "stop" {
				canceled = true
				_ = h.runtime.Stop(ctx, handle)
			}
		case <-ticker.C:
		}
	}
finish:
	duration := time.Since(start)
	if !state.StartedAt.IsZero() && !state.FinishedAt.IsZero() && state.FinishedAt.After(state.StartedAt) {
		duration = state.FinishedAt.Sub(state.StartedAt)
	}
	outcome := "success"
	if canceled {
		outcome = "canceled"
	} else if state.OOMKilled {
		outcome = "memory_failure"
	} else if state.ExitCode != 0 {
		outcome = "failure"
	} else if state.FinishedAt.IsZero() {
		outcome = "unknown"
	}
	// The last live sample is bounded but may predate final process exit. Do
	// not label it complete or use it for automatic downsizing.
	metrics := contract.ContainerMetrics{CPUTimeMillis: latest.CPUTimeMicros / 1000, PeakMemoryMiB: latest.PeakMemoryBytes / (1024 * 1024), DurationMillis: duration.Milliseconds(), Complete: false, Outcome: outcome, MeasuredAt: latest.MeasuredAt}
	report, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, _ = h.retry(report, contract.ContainerEvent{Kind: "complete", Identity: &wire, RuntimeID: handle.RuntimeID, Metrics: &metrics})
}

func (s *supervisor) runSharedHost(ctx context.Context) error {
	runtime, err := executor.NewDocker(s.instanceID)
	if err != nil {
		return err
	}
	host := &sharedHost{supervisor: s, runtime: runtime, journal: "/var/lib/spotci-executor/host-journal", slots: map[string]executor.Handle{}, active: map[string]bool{}}
	if err = host.recover(ctx); err != nil {
		return err
	}
	hostCtx, cancel := context.WithCancel(ctx)
	defer func() { cancel(); host.workers.Wait() }()
	ctx = hostCtx
	for {
		if err := host.retryInactive(); err != nil {
			log.Printf("container journal cleanup pending: %v", err)
			if !pause(ctx, retryDelay) {
				return ctx.Err()
			}
			continue
		}
		response, err := host.event(ctx, contract.ContainerEvent{Kind: "poll", KnownSlots: host.inventory()})
		if err == nil && response.Action == "run" && response.Assignment != nil && response.JIT != "" {
			identity := localSlot(response.Assignment.Identity)
			if identity.HostID != s.instanceID || identity.Generation == 0 {
				return errors.New("controller returned invalid container generation")
			}
			handle := executor.Handle{Identity: identity}
			host.mu.Lock()
			_, exists := host.slots[identity.Key()]
			host.mu.Unlock()
			if exists {
				return errors.New("controller repeated a claimed container generation")
			}
			if err = host.save(handle); err != nil {
				return err
			}
			host.mu.Lock()
			host.active[identity.Key()] = true
			host.mu.Unlock()
			host.workers.Add(1)
			go host.runSlot(ctx, *response.Assignment, response.JIT)
			response.JIT = ""
		}
		if !pause(ctx, retryDelay) {
			return ctx.Err()
		}
	}
}

func (h *sharedHost) retryInactive() error {
	h.mu.Lock()
	pending := []executor.Handle{}
	for key, handle := range h.slots {
		if !h.active[key] {
			pending = append(pending, handle)
		}
	}
	h.mu.Unlock()
	for _, handle := range pending {
		if err := h.cleanup(handle); err != nil {
			return err
		}
	}
	return nil
}
