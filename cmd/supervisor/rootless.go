package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Start the Docker daemon under the same unprivileged account as the job.
// Rootful sockets are never exposed. The image's root-owned firewall blocks
// metadata for the runner UID and every configured subordinate UID range.
func rootlessDocker(ctx context.Context, account *user.User, uid, gid uint32) ([]string, func(), error) {
	return rootlessDockerWithLog(ctx, account, uid, gid, nil)
}

// The synthetic dedicated-VM test may capture a bounded daemon bootstrap trace.
// Production always passes nil; no runner credentials enter this daemon.
func rootlessDockerWithLog(ctx context.Context, account *user.User, uid, gid uint32, diagnostic io.Writer) ([]string, func(), error) {
	const binary = "/usr/bin/dockerd-rootless.sh"
	if _, err := os.Stat(binary); errors.Is(err, os.ErrNotExist) {
		// Existing pre-Docker worker images preserve their ordinary runner path.
		return nil, func() {}, nil
	} else if err != nil {
		return nil, func() {}, err
	}
	if info, err := os.Stat("/var/run/docker.sock"); err == nil && info.Mode()&os.ModeSocket != 0 {
		return nil, func() {}, errors.New("privileged Docker socket is present on disposable worker")
	}
	runtimeDir := "/run/spotci-rootless-docker"
	if err := os.Mkdir(runtimeDir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, func() {}, err
	}
	info, err := os.Lstat(runtimeDir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, func() {}, errors.New("invalid rootless Docker runtime directory")
	}
	if err = os.Chown(runtimeDir, int(uid), int(gid)); err != nil {
		return nil, func() {}, err
	}
	socket := filepath.Join(runtimeDir, "docker.sock")
	env := []string{"HOME=" + account.HomeDir, "USER=spotci-runner", "LOGNAME=spotci-runner", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8", "XDG_RUNTIME_DIR=" + runtimeDir, "DOCKER_HOST=unix://" + socket, "DOCKERD_ROOTLESS_ROOTLESSKIT_NET=slirp4netns", "DOCKERD_ROOTLESS_ROOTLESSKIT_DETACH_NETNS=false"}
	credentials := &syscall.Credential{Uid: uid, Gid: gid, Groups: []uint32{}}
	daemonCtx, cancel := context.WithCancel(ctx)
	daemon := exec.CommandContext(daemonCtx, binary, "--host=unix://"+socket, "--data-root="+filepath.Join(account.HomeDir, ".local/share/docker"))
	daemon.Env = env
	daemon.SysProcAttr = &syscall.SysProcAttr{Credential: credentials, Setpgid: true}
	daemon.Stdout = io.Discard
	daemon.Stderr = io.Discard
	if diagnostic != nil {
		daemon.Stdout = diagnostic
		daemon.Stderr = diagnostic
	}
	daemon.Cancel = func() error {
		if daemon.Process == nil {
			return nil
		}
		err := syscall.Kill(-daemon.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	daemon.WaitDelay = 10 * time.Second
	if err = daemon.Start(); err != nil {
		cancel()
		return nil, func() {}, errors.New("could not start rootless Docker")
	}
	done := make(chan struct{})
	go func() { _ = daemon.Wait(); close(done) }()
	cleanup := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(12 * time.Second):
			_ = syscall.Kill(-daemon.Process.Pid, syscall.SIGKILL)
			<-done
		}
	}
	deadline, cancelReady := context.WithTimeout(ctx, 45*time.Second)
	defer cancelReady()
	for {
		probeCtx, stop := context.WithTimeout(deadline, 3*time.Second)
		probe := exec.CommandContext(probeCtx, "/usr/bin/docker", "info", "--format={{json .SecurityOptions}}")
		probe.Env = env
		probe.SysProcAttr = &syscall.SysProcAttr{Credential: credentials}
		probe.Stderr = io.Discard
		raw, probeErr := probe.Output()
		stop()
		if probeErr == nil && strings.Contains(string(raw), "name=rootless") {
			return []string{"XDG_RUNTIME_DIR=" + runtimeDir, "DOCKER_HOST=unix://" + socket}, cleanup, nil
		}
		select {
		case <-done:
			cleanup()
			return nil, func() {}, errors.New("rootless Docker exited before readiness")
		case <-deadline.Done():
			cleanup()
			return nil, func() {}, errors.New("rootless Docker readiness failed")
		case <-time.After(time.Second):
		}
	}
}
