// SpotCI's disposable supervisor executes at most one GitHub JIT runner per VM.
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
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	awsboot "github.com/q32llc/spotci/internal/providers/aws/boot"
	gcpboot "github.com/q32llc/spotci/internal/providers/gcp/boot"
	"github.com/q32llc/spotci/internal/worker"
)

const retryDelay = 3 * time.Second

var errControllerBusy = errors.New("controller lease busy")
var errSupervisorActive = errors.New("supervisor already running")

type supervisor struct {
	client        *http.Client
	boot          worker.Boot
	identity      worker.Identity
	journal       string
	launch        func(context.Context, string) error
	metricsSource func() (metricSnapshot, error)
	metrics       *contract.WorkerMetrics
	prepare       func(context.Context) (executionPreparation, error)
}

func (s *supervisor) identify(ctx context.Context) error {
	id, err := s.boot.Discover(ctx)
	if err != nil {
		return err
	}
	if err = id.Validate(); err != nil {
		return err
	}
	s.identity = id
	return nil
}

func (s *supervisor) event(ctx context.Context, kind string) (contract.WorkerResponse, error) {
	var out contract.WorkerResponse
	workerEvent := contract.WorkerEvent{
		InstanceID: s.identity.InstanceID, InstanceName: s.identity.InstanceName,
		Generation: s.identity.Generation, Kind: kind,
	}
	if kind == "heartbeat" || kind == "exit" || kind == "interrupted" {
		workerEvent.Metrics = s.metrics
	}
	body, err := json.Marshal(workerEvent)
	if err != nil {
		return out, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.identity.ControllerURL+contract.WorkerPath, bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	if err = s.boot.Authorize(ctx, req); err != nil {
		return out, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if kind == "claim" && resp.StatusCode == http.StatusServiceUnavailable {
		return out, errControllerBusy
	}
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("controller HTTP %d (%s)", resp.StatusCode, kind)
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out); err != nil {
		return out, fmt.Errorf("invalid %s response", kind)
	}
	if out.Generation != s.identity.Generation {
		return out, errors.New("controller returned wrong generation")
	}
	return out, nil
}

// A journal is deliberately never removed. A restart after an uncertain claim,
// registration, or execution retires the VM instead of starting another listener.
func markClaim(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(file, "claim attempted")
	err = errors.Join(err, file.Sync(), file.Close())
	if err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// A second local supervisor must not retire a worker whose original process
// still owns the journal and may be executing a job. A stale journal without
// a live owner remains grounds for retirement.
func lockSupervisor(journal string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(journal), 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(journal+".lock", os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errSupervisorActive
		}
		return nil, err
	}
	return file, nil
}

func pause(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *supervisor) retire(kind string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for {
		if _, err := s.event(ctx, kind); err == nil {
			return
		} else {
			log.Printf("reporting worker exit: %v", err)
		}
		if !pause(ctx, retryDelay) {
			return
		}
	}
}

func (s *supervisor) run(ctx context.Context) error {
	lock, err := lockSupervisor(s.journal)
	if err != nil {
		if !errors.Is(err, errSupervisorActive) {
			s.retire("exit")
		}
		return err
	}
	defer lock.Close()
	if err := markClaim(s.journal); err != nil {
		s.retire("exit")
		if errors.Is(err, os.ErrExist) {
			return errors.New("previous claim exists; retiring worker")
		}
		return fmt.Errorf("cannot persist claim intent: %w", err)
	}
	defer func() {
		kind := "exit"
		if ctx.Err() != nil {
			kind = "interrupted"
		}
		s.retire(kind)
	}()
	for {
		response, err := s.event(ctx, "boot")
		if err == nil {
			switch response.Action {
			case "retire":
				return nil
			case "wait":
			default:
				return errors.New("unknown boot action")
			}
			break
		}
		if !pause(ctx, retryDelay) {
			return ctx.Err()
		}
	}
	for {
		response, err := s.event(ctx, "claim")
		if errors.Is(err, errControllerBusy) {
			// A response with an explicit busy status is safe to retry. The
			// controller journals claims and rejects a second registration.
			if !pause(ctx, retryDelay) {
				return ctx.Err()
			}
			continue
		}
		if err != nil {
			// A claim response may have been lost after GitHub registered a runner.
			return fmt.Errorf("claim outcome uncertain: %w", err)
		}
		switch response.Action {
		case "retire":
			return nil
		case "wait":
			if !pause(ctx, retryDelay) {
				return ctx.Err()
			}
		case "run":
			if response.JIT == "" || response.RunnerName == "" {
				return errors.New("empty runner registration")
			}
			return s.execute(ctx, response.JIT, 15*time.Second)
		default:
			return errors.New("unknown worker action")
		}
	}
}

type executionPreparation struct {
	launch  func(context.Context, string) error
	metrics func() (metricSnapshot, error)
	cleanup func()
}

func (s *supervisor) execute(ctx context.Context, jit string, heartbeatInterval time.Duration) error {
	launch, metricsSource := s.launch, s.metricsSource
	if s.prepare != nil {
		prepared, err := s.prepare(ctx)
		if err != nil {
			return err
		}
		defer prepared.cleanup()
		launch, metricsSource = prepared.launch, prepared.metrics
	}
	var first metricSnapshot
	var measuring bool
	if metricsSource != nil {
		var err error
		first, err = metricsSource()
		measuring = err == nil
	}
	sample := func(complete bool) {
		if measuring {
			last, err := metricsSource()
			if err == nil {
				s.metrics = observation(first, last, complete)
			} else if s.metrics != nil {
				s.metrics.Complete = false
			}
		}
	}
	runnerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- launch(runnerCtx, jit) }()
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			sample(ctx.Err() == nil)
			return err
		case <-ticker.C:
			sample(false)
			response, err := s.event(ctx, "heartbeat")
			if err != nil {
				log.Printf("worker heartbeat: %v", err)
				continue
			}
			if response.Action == "retire" {
				cancel()
				<-done
				sample(false)
				return errors.New("controller retired worker")
			}
		case <-ctx.Done():
			cancel()
			<-done
			sample(false)
			return ctx.Err()
		}
	}
}

func prepareVMExecution(ctx context.Context) (executionPreparation, error) {
	account, err := user.Lookup("spotci-runner")
	if err != nil {
		return executionPreparation{}, err
	}
	uid, err := strconv.ParseUint(account.Uid, 10, 32)
	if err != nil {
		return executionPreparation{}, err
	}
	gid, err := strconv.ParseUint(account.Gid, 10, 32)
	if err != nil {
		return executionPreparation{}, err
	}
	dockerEnv, stopDocker, err := rootlessDocker(ctx, account, uint32(uid), uint32(gid))
	if err != nil {
		return executionPreparation{}, err
	}
	metricsSource := readCPUMemory
	if len(dockerEnv) > 0 {
		metricsSource = func() (metricSnapshot, error) { return readCPUMemoryWithUser(uint32(uid)) }
	}
	return executionPreparation{launch: func(ctx context.Context, jit string) error {
		return launchRunnerWithEnv(ctx, jit, account, uint32(uid), uint32(gid), dockerEnv)
	}, metrics: metricsSource, cleanup: stopDocker}, nil
}

func launchRunnerWithEnv(ctx context.Context, jit string, account *user.User, uid, gid uint32, dockerEnv []string) error {
	cmd := exec.CommandContext(ctx, "/opt/actions-runner/run.sh", "--jitconfig", jit)
	cmd.Dir = "/opt/actions-runner"
	cmd.Env = append([]string{"HOME=" + account.HomeDir, "USER=spotci-runner", "LOGNAME=spotci-runner", "PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8"}, dockerEnv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), Groups: []uint32{}}, Setpgid: true}
	// Cancel the process group to stop any remaining listener children before exit.
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	// The GitHub runner streams job output to GitHub. Avoid copying its diagnostic
	// streams to the privileged supervisor logs.
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Run(); err != nil {
		return errors.New("GitHub runner exited unsuccessfully")
	}
	return nil
}

func selectBoot(client *http.Client, name string) (worker.Boot, error) {
	switch name {
	case "", "gcp":
		return gcpboot.New(client, gcpboot.MetadataURL), nil
	case "aws":
		return awsboot.New(client, os.Getenv("SPOTCI_CONTROLLER_URL"), os.Getenv("SPOTCI_CONTROLLER_REGION")), nil
	default:
		return nil, fmt.Errorf("unsupported worker provider %q", name)
	}
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	boot, err := selectBoot(client, os.Getenv("SPOTCI_WORKER_PROVIDER"))
	if err != nil {
		log.Print(err)
		return
	}
	s := supervisor{
		client:        client,
		boot:          boot,
		journal:       "/var/lib/spotci-supervisor/claim-attempted",
		prepare:       prepareVMExecution,
		metricsSource: readCPUMemory,
	}
	for {
		if err := s.identify(ctx); err == nil {
			break
		} else {
			log.Printf("worker initialization: %v", err)
		}
		if !pause(ctx, retryDelay) {
			return
		}
	}
	go s.boot.WatchInterruption(ctx, cancel)
	if os.Getenv("SPOTCI_SHARED_CONTAINER_HOST") == "1" {
		if err := s.runSharedHost(ctx); err != nil {
			log.Printf("container host stopped: %v", err)
		}
		return
	}
	if err := s.run(ctx); err != nil {
		if errors.Is(err, errSupervisorActive) {
			log.Print(err)
			return
		}
		log.Printf("worker retired: %v", err)
	}
	// Pool reconciliation removes the spent VM. Keep this service parked so a
	// service manager cannot restart the listener while deletion is in progress.
	<-ctx.Done()
}
