package main

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Run only in a disposable Linux VM after installing the worker image's
// rootless Docker packages and metadata isolation rules. No real credentials.
type daemonTrace struct {
	mu   sync.Mutex
	data []byte
}

func (d *daemonTrace) Write(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.data = append(d.data, p...)
	if len(d.data) > 16384 {
		d.data = append([]byte(nil), d.data[len(d.data)-16384:]...)
	}
	return len(p), nil
}
func (d *daemonTrace) String() string { d.mu.Lock(); defer d.mu.Unlock(); return string(d.data) }

func TestRootlessDockerBuild(t *testing.T) {
	if os.Getenv("SPOTCI_ROOTLESS_DOCKER_REAL") != "1" {
		t.Skip("dedicated rootless Docker test VM required")
	}
	if os.Geteuid() != 0 {
		t.Fatal("root-controlled disposable VM required")
	}
	account, err := user.Lookup("spotci-runner")
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := strconv.ParseUint(account.Uid, 10, 32)
	gid, _ := strconv.ParseUint(account.Gid, 10, 32)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	metadataReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://169.254.169.254/computeMetadata/v1/instance/id", nil)
	if err != nil {
		t.Fatal(err)
	}
	metadataReq.Header.Set("Metadata-Flavor", "Google")
	metadataResponse, err := (&http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil}}).Do(metadataReq)
	if err != nil {
		t.Fatal("root metadata fixture unavailable")
	}
	metadataResponse.Body.Close()
	if metadataResponse.StatusCode != 200 {
		t.Fatal("root metadata fixture did not respond")
	}
	trace := &daemonTrace{}
	env, cleanup, err := rootlessDockerWithLog(ctx, account, uint32(uid), uint32(gid), trace)
	if err != nil || len(env) == 0 {
		t.Fatalf("rootless Docker unavailable: %v\nBounded synthetic daemon bootstrap trace:\n%s", err, trace.String())
	}
	defer cleanup()
	run := func(input string, args ...string) string {
		t.Helper()
		command := exec.CommandContext(ctx, "/usr/bin/docker", args...)
		command.Env = append([]string{"HOME=" + account.HomeDir, "USER=spotci-runner", "LOGNAME=spotci-runner", "PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8"}, env...)
		command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), Groups: []uint32{}}}
		command.Stdin = strings.NewReader(input)
		raw, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("rootless Docker fixture command failed: %v\n%s", err, raw)
		}
		return strings.TrimSpace(string(raw))
	}
	if !strings.Contains(run("", "info", "--format={{json .SecurityOptions}}"), "name=rootless") {
		t.Fatal("daemon is not rootless")
	}
	run("", "pull", "alpine:3.22")
	base := run("", "image", "inspect", "--format={{index .RepoDigests 0}}", "alpine:3.22")
	if !strings.Contains(base, "@sha256:") {
		t.Fatal("public fixture image not pinned")
	}
	// Test BuildKit's build-time network and container runtime (including
	// rootless host networking and a mapped subordinate UID).
	dockerfile := "FROM " + base + "\nRUN if wget -q -T 2 -O /dev/null --header='Metadata-Flavor: Google' http://169.254.169.254/computeMetadata/v1/instance/id; then exit 42; fi\nRUN printf verified > /result\nCMD [\"cat\",\"/result\"]\n"
	run(dockerfile, "build", "--no-cache", "-t", "spotci-rootless-fixture:local", "-")
	if got := run("", "run", "--rm", "spotci-rootless-fixture:local"); got != "verified" {
		t.Fatalf("unexpected build result %q", got)
	}
	run("", "run", "--rm", "--network=host", "--user=12345", "spotci-rootless-fixture:local", "sh", "-c", "if wget -q -T 2 -O /dev/null --header='Metadata-Flavor: Google' http://169.254.169.254/computeMetadata/v1/instance/id; then exit 42; fi")
	if _, err = os.Stat("/var/run/docker.sock"); !os.IsNotExist(err) {
		t.Fatal("privileged Docker socket accessible on disposable worker")
	}
	run("", "image", "rm", "spotci-rootless-fixture:local")
	t.Log("rootless image build and run succeeded; build-time/runtime metadata access denied; privileged socket absent")
}
