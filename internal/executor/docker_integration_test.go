package executor

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func waitRuntime(t *testing.T, ctx context.Context, runtime *Docker, handle Handle, predicate func(RuntimeState) bool) RuntimeState {
	t.Helper()
	for {
		state, err := runtime.Inspect(ctx, handle)
		if err == nil && predicate(state) {
			return state
		}
		select {
		case <-ctx.Done():
			t.Fatalf("container transition not observed: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Run only on a freshly provisioned, dedicated Linux test VM. The image is
// built there from a pinned public base and pushed to a loopback registry.
func TestDockerIntegration(t *testing.T) {
	image := os.Getenv("SPOTCI_EXECUTOR_TEST_IMAGE")
	if os.Getenv("SPOTCI_EXECUTORS_REAL") != "1" || image == "" {
		t.Skip("dedicated ephemeral Docker VM and pinned test image required")
	}
	if os.Geteuid() != 0 {
		t.Fatal("dedicated test must run as root")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	runtime, err := NewDocker(fmt.Sprintf("test-host-%d", time.Now().UnixNano()))
	if err != nil {
		t.Fatal(err)
	}
	// Start a harmless host-private HTTP listener to prove the slot cannot
	// access host services. It holds no credentials or customer data.
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("private-test")) })}
	go server.Serve(listener)
	defer server.Close()
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	var private net.IP
	for _, address := range addresses {
		if n, ok := address.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsPrivate() && !n.IP.IsLoopback() {
			private = n.IP
			break
		}
	}
	if private == nil {
		t.Fatal("dedicated test VM has no private IPv4 address")
	}
	privateURL := fmt.Sprintf("http://%s:%d", private.String(), listener.Addr().(*net.TCPAddr).Port)
	direct := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil}}
	response, err := direct.Get(privateURL)
	if err != nil {
		t.Fatal("host-private fixture unavailable")
	}
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatal("host-private fixture response invalid")
	}
	p := policy()
	p.Approvals[0].Image = image
	p.Approvals[0].Limits = Resources{CPUMillis: 500, MemoryMiB: 256, PIDs: 64, WorkspaceMiB: 64}
	h := Host{ID: runtime.hostID, MaxSlots: 2, CPUMillis: 1000, MemoryMiB: 512, WorkspaceMiB: 128}
	ledger := New()
	start := func(id int64, role string) Handle {
		slot, created, err := ledger.Reserve(h, workload(id), p, time.Now())
		if err != nil || !created {
			t.Fatalf("slot reserve failed: %v", err)
		}
		claimed, ok := ledger.Claim(slot.Identity)
		if !ok {
			t.Fatal("slot claim failed")
		}
		handle, err := runtime.Start(ctx, claimed, []byte(role+"|"+privateURL))
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := runtime.Cleanup(cleanup, handle); err != nil {
				t.Errorf("slot cleanup failed: %v", err)
			}
		})
		if err != nil {
			t.Fatalf("slot start failed: %v", err)
		}
		if !ledger.Started(slot.Identity, handle.RuntimeID, time.Now()) {
			t.Fatal("slot start attribution failed")
		}
		waitRuntime(t, ctx, runtime, handle, func(s RuntimeState) bool { return s.Running })
		return handle
	}
	target := start(1, "target")
	neighbor := start(2, "neighbor")
	targetUsage, err := runtime.SampleUsage(ctx, target)
	if err != nil || !targetUsage.Complete || targetUsage.PeakMemoryBytes <= 0 {
		t.Fatalf("target cgroup usage unavailable: %+v %v", targetUsage, err)
	}
	neighborUsage, err := runtime.SampleUsage(ctx, neighbor)
	if err != nil || !neighborUsage.Complete || neighborUsage.PeakMemoryBytes <= 0 {
		t.Fatalf("neighbor cgroup usage unavailable: %+v %v", neighborUsage, err)
	}
	if _, ok := ledger.Stop(target.Identity, time.Now()); !ok {
		t.Fatal("target stop rejected")
	}
	if err = runtime.Stop(ctx, target); err != nil {
		t.Fatal(err)
	}
	state, err := runtime.Inspect(ctx, neighbor)
	if err != nil || !state.Running {
		t.Fatal("neighbor stopped with target")
	}
	if err = runtime.Cleanup(ctx, target); err != nil || !ledger.Released(target.Identity, target.RuntimeID) {
		t.Fatalf("target cleanup failed: %v", err)
	}
	finished := waitRuntime(t, ctx, runtime, neighbor, func(s RuntimeState) bool { return !s.Running && !s.FinishedAt.IsZero() })
	if finished.ExitCode != 0 || finished.OOMKilled {
		t.Fatalf("neighbor failed isolation checks: exit=%d oom=%t", finished.ExitCode, finished.OOMKilled)
	}
	metrics := Metrics{Duration: finished.FinishedAt.Sub(finished.StartedAt), CPUMillis: neighborUsage.CPUTimeMicros / 1000, PeakMemoryMiB: neighborUsage.PeakMemoryBytes / (1024 * 1024), Complete: false, Outcome: "success"}
	if !ledger.Complete(neighbor.Identity, neighbor.RuntimeID, metrics, time.Now()) {
		t.Fatal("neighbor result attribution failed")
	}
	if err = runtime.Cleanup(ctx, neighbor); err != nil || !ledger.Released(neighbor.Identity, neighbor.RuntimeID) {
		t.Fatalf("neighbor cleanup failed: %v", err)
	}
	for _, handle := range []Handle{target, neighbor} {
		id, err := runtime.find(ctx, handle)
		if err != nil || id != "" {
			t.Fatal("container survived cleanup")
		}
		n := slotNames(handle.Identity)
		raw, err := runtime.docker(ctx, "network", "ls", "--filter=name="+n.network, "--format={{.Name}}")
		if err != nil || strings.TrimSpace(string(raw)) != "" {
			t.Fatal("slot network survived cleanup")
		}
	}
	t.Logf("actual isolated Docker slots: neighbor succeeded after target stop; metadata/private probes denied; sampled CPU and memory; both slots removed")
}
