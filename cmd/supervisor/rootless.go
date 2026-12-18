package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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
	// Rootless container cgroups are delegated through the job user's own
	// systemd manager. Starting a daemon in a bare UID process without this
	// session can build images yet fail to create runtime containers.
	uidText := strconv.FormatUint(uint64(uid), 10)
	runtimeDir := filepath.Join("/run/user", uidText)
	manager := "user@" + uidText + ".service"
	runtimeUnit := "user-runtime-dir@" + uidText + ".service"
	systemCommand := func(ctx context.Context, binary string, args ...string) error {
		command := exec.CommandContext(ctx, binary, args...)
		command.Stdout = io.Discard
		command.Stderr = io.Discard
		if diagnostic != nil {
			command.Stdout = diagnostic
			command.Stderr = diagnostic
		}
		return command.Run()
	}
	var once sync.Once
	sessionCleanup := func() {
		once.Do(func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = systemCommand(cleanupCtx, "/usr/bin/loginctl", "disable-linger", account.Username)
			_ = systemCommand(cleanupCtx, "/usr/bin/systemctl", "stop", manager, runtimeUnit)
		})
	}
	keepSession := false
	defer func() {
		if !keepSession {
			sessionCleanup()
		}
	}()
	if err := systemCommand(ctx, "/usr/bin/loginctl", "enable-linger", account.Username); err != nil {
		return nil, func() {}, errors.New("could not enable rootless Docker user session")
	}
	if err := systemCommand(ctx, "/usr/bin/systemctl", "start", runtimeUnit, manager); err != nil {
		return nil, func() {}, errors.New("could not start rootless Docker user manager")
	}
	info, err := os.Lstat(runtimeDir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, func() {}, errors.New("invalid rootless Docker user runtime directory")
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != uid {
		return nil, func() {}, errors.New("rootless Docker user runtime directory has wrong owner")
	}
	bus := filepath.Join(runtimeDir, "bus")
	busInfo, err := os.Stat(bus)
	if err != nil || busInfo.Mode()&os.ModeSocket == 0 {
		return nil, func() {}, errors.New("rootless Docker user bus unavailable")
	}

	socket := filepath.Join(runtimeDir, "docker.sock")
	env := []string{"HOME=" + account.HomeDir, "USER=spotci-runner", "LOGNAME=spotci-runner", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8", "XDG_RUNTIME_DIR=" + runtimeDir, "DOCKER_HOST=unix://" + socket, "DBUS_SESSION_BUS_ADDRESS=unix:path=" + bus, "DOCKERD_ROOTLESS_ROOTLESSKIT_NET=slirp4netns", "DOCKERD_ROOTLESS_ROOTLESSKIT_DETACH_NETNS=false"}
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
		sessionCleanup()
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
			keepSession = true
			return []string{"XDG_RUNTIME_DIR=" + runtimeDir, "DOCKER_HOST=unix://" + socket, "DBUS_SESSION_BUS_ADDRESS=unix:path=" + bus}, cleanup, nil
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
