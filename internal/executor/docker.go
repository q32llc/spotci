package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const slotLabel = "com.spotci.slot"
const dockerPath = "/usr/bin/docker"
const iptablesPath = "/usr/sbin/iptables"
const ip6tablesPath = "/usr/sbin/ip6tables"

var nativeID = regexp.MustCompile(`^[a-f0-9]{64}$`)

type Handle struct {
	Identity  Identity `json:"identity"`
	RuntimeID string   `json:"runtime_id,omitempty"`
}
type RuntimeState struct {
	Running    bool      `json:"running"`
	ExitCode   int       `json:"exit_code"`
	OOMKilled  bool      `json:"oom_killed"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
}

type Runtime interface {
	Start(context.Context, Slot, []byte) (Handle, error)
	Inspect(context.Context, Handle) (RuntimeState, error)
	Stop(context.Context, Handle) error
	Cleanup(context.Context, Handle) error
}

type commandRunner interface {
	run(context.Context, string, []string) ([]byte, error)
	start(context.Context, string, []string, []byte) error
}

type localRunner struct{}

func environment() []string {
	return []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/", "LANG=C"}
}
func (localRunner) run(ctx context.Context, binary string, args []string) ([]byte, error) {
	command := exec.CommandContext(ctx, binary, args...)
	command.Env = environment()
	command.Stderr = io.Discard
	return command.Output()
}
func (localRunner) start(ctx context.Context, binary string, args []string, jit []byte) error {
	// The JIT configuration is delivered only through stdin. It is never
	// embedded in a daemon-visible command argument, label, env, or file.
	secret := append(append([]byte(nil), jit...), '\n')
	command := exec.CommandContext(context.WithoutCancel(ctx), binary, args...)
	command.Env = environment()
	input, err := command.StdinPipe()
	if err != nil {
		clear(secret)
		return err
	}
	command.Stdout = io.Discard
	command.Stderr = io.Discard
	if err := command.Start(); err != nil {
		input.Close()
		clear(secret)
		return err
	}
	go func() {
		_, _ = input.Write(secret)
		_ = input.Close()
		clear(secret)
		_ = command.Wait()
	}()
	return nil
}

// Docker is a root-controlled Linux executor. It uses the local daemon only,
// no caller-supplied socket, credentials, host mounts or environment.
type Docker struct {
	hostID   string
	commands commandRunner
	mu       sync.Mutex
	stateDir string
}

func NewDocker(hostID string) (*Docker, error) {
	if os.Geteuid() != 0 || hostID == "" {
		return nil, errors.New("container executor requires a dedicated root-controlled Linux host")
	}
	stateDir := "/var/lib/spotci-executor"
	for _, path := range []string{stateDir, filepath.Join(stateDir, "docker-config")} {
		if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, errors.New("cannot create private container executor state")
		}
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
			return nil, errors.New("container executor state is not private")
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 {
			return nil, errors.New("container executor state must be root-owned")
		}
	}
	return &Docker{hostID: hostID, commands: localRunner{}, stateDir: stateDir}, nil
}

type names struct{ label, container, network, bridge string }

func slotNames(identity Identity) names {
	sum := sha256.Sum256([]byte(identity.Key()))
	hash := hex.EncodeToString(sum[:])
	return names{label: hash, container: "spotci-slot-" + hash[:32], network: "spotci-net-" + hash[:32], bridge: "sc" + hash[:13]}
}
func (d *Docker) dockerArgs(args ...string) []string {
	return append([]string{"--host=unix:///var/run/docker.sock", "--config=" + filepath.Join(d.stateDir, "docker-config")}, args...)
}
func (d *Docker) docker(ctx context.Context, args ...string) ([]byte, error) {
	return d.commands.run(ctx, dockerPath, d.dockerArgs(args...))
}
func (d *Docker) markStarted(n names) error {
	file, err := os.OpenFile(filepath.Join(d.stateDir, n.label+".started"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("container generation already attempted or state unavailable: %w", err)
	}
	return file.Close()
}

func (d *Docker) validate(identity Identity) error {
	if identity.HostID != d.hostID || identity.Generation == 0 || identity.JobKey == "" {
		return errors.New("container slot belongs to another host or generation")
	}
	return nil
}

// Each slot gets a bounded private tmpfs workspace, distinct bridge, no host
// mounts and no Docker socket. The approved image must contain no VOLUME and
// provide the pinned nonroot /opt/spotci/slot-entrypoint script.
func createArgs(slot Slot, n names) []string {
	limits := slot.Decision.Limits
	return []string{"container", "create", "--name", n.container, "--label", slotLabel + "=" + n.label, "--network", n.network,
		"--interactive", "--pull=never", "--restart=no", "--log-driver=none", "--user=10001:10001", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges=true", "--cgroupns=private", "--ipc=private",
		"--cpus=" + strconv.FormatFloat(float64(limits.CPUMillis)/1000, 'f', 3, 64), "--memory=" + strconv.FormatInt(limits.MemoryMiB, 10) + "m", "--memory-swap=" + strconv.FormatInt(limits.MemoryMiB, 10) + "m", "--pids-limit=" + strconv.FormatInt(limits.PIDs, 10),
		"--tmpfs=/work:rw,nosuid,nodev,exec,size=" + strconv.FormatInt(limits.WorkspaceMiB, 10) + "m,uid=10001,gid=10001,mode=0700", "--tmpfs=/tmp:rw,nosuid,nodev,noexec,size=64m,mode=1777", "--workdir=/work", "--entrypoint=/opt/spotci/slot-entrypoint", slot.Decision.Image}
}

type firewallRule struct {
	binary, chain string
	args          []string
}

func firewallRules(n names) []firewallRule {
	rules := []firewallRule{{iptablesPath, "FORWARD", []string{"-i", n.bridge, "-o", "sc+", "-j", "REJECT"}}, {iptablesPath, "DOCKER-USER", []string{"-i", n.bridge, "-o", "sc+", "-j", "REJECT"}}, {iptablesPath, "INPUT", []string{"-i", n.bridge, "-j", "REJECT"}}, {ip6tablesPath, "INPUT", []string{"-i", n.bridge, "-j", "REJECT"}}, {ip6tablesPath, "FORWARD", []string{"-i", n.bridge, "-j", "REJECT"}}}
	// Deny metadata, host-private networks, sibling container subnets and
	// non-routable destinations while allowing public GitHub traffic.
	for _, cidr := range []string{"169.254.0.0/16", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "127.0.0.0/8", "0.0.0.0/8", "224.0.0.0/4"} {
		rules = append(rules, firewallRule{iptablesPath, "FORWARD", []string{"-i", n.bridge, "-d", cidr, "-j", "REJECT"}}, firewallRule{iptablesPath, "DOCKER-USER", []string{"-i", n.bridge, "-d", cidr, "-j", "REJECT"}})
	}
	return rules
}
func (d *Docker) firewall(ctx context.Context, rule firewallRule, action string) error {
	args := []string{"-w", action, rule.chain}
	if action == "-I" {
		args = append(args, "1")
	}
	args = append(args, rule.args...)
	_, err := d.commands.run(ctx, rule.binary, args)
	return err
}
func (d *Docker) checkFirewall(ctx context.Context) error {
	// Fail closed on daemon nftables mode, disabled forwarding hook, or
	// unavailable IPv6 firewall. This adapter requires the iptables backend.
	for _, command := range []struct {
		bin  string
		args []string
	}{{iptablesPath, []string{"-w", "-C", "FORWARD", "-j", "DOCKER-USER"}}, {ip6tablesPath, []string{"-w", "-S", "INPUT"}}, {ip6tablesPath, []string{"-w", "-S", "FORWARD"}}} {
		if _, err := d.commands.run(ctx, command.bin, command.args); err != nil {
			return errors.New("container network firewall is unavailable")
		}
	}
	return nil
}

func (d *Docker) Start(ctx context.Context, slot Slot, jit []byte) (Handle, error) {
	handle := Handle{Identity: slot.Identity}
	if err := d.validate(slot.Identity); err != nil {
		return handle, err
	}
	if slot.Phase != Claimed || slot.Decision.Kind != Container || !slot.Decision.Limits.valid() || !pinnedImage.MatchString(slot.Decision.Image) || len(jit) == 0 || len(jit) > 65536 || bytes.ContainsAny(jit, "\r\n\x00") {
		return handle, errors.New("invalid claimed container slot or JIT payload")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	n := slotNames(slot.Identity)
	if err := d.markStarted(n); err != nil {
		return handle, err
	}
	if err := d.checkFirewall(ctx); err != nil {
		return handle, err
	}
	volumes, err := d.docker(ctx, "image", "inspect", "--format={{json .Config.Volumes}}", slot.Decision.Image)
	if err != nil {
		return handle, errors.New("approved pinned runner image is unavailable locally")
	}
	var declared map[string]any
	if json.Unmarshal(volumes, &declared) != nil || len(declared) != 0 {
		return handle, errors.New("approved runner image cannot declare host-persistent volumes")
	}
	_, err = d.docker(ctx, "network", "create", "--driver=bridge", "--ipv6=false", "--opt=com.docker.network.bridge.enable_icc=false", "--opt=com.docker.network.bridge.name="+n.bridge, "--label="+slotLabel+"="+n.label, n.network)
	if err != nil {
		return handle, errors.New("could not create unique container slot network")
	}
	for _, rule := range firewallRules(n) {
		if err = d.firewall(ctx, rule, "-I"); err != nil {
			return handle, errors.New("could not isolate container slot network; clean up the generation")
		}
	}
	for _, rule := range firewallRules(n) {
		if err = d.firewall(ctx, rule, "-C"); err != nil {
			return handle, errors.New("container firewall verification failed; clean up the generation")
		}
	}
	output, err := d.docker(ctx, createArgs(slot, n)...)
	if err != nil {
		return handle, errors.New("container slot creation failed; clean up the generation")
	}
	handle.RuntimeID = strings.TrimSpace(string(output))
	if !nativeID.MatchString(handle.RuntimeID) {
		handle.RuntimeID = ""
		return handle, errors.New("invalid container runtime identity; clean up the generation")
	}
	if ctx.Err() != nil {
		return handle, errors.New("container start canceled; clean up the generation")
	}
	if err = d.commands.start(ctx, dockerPath, d.dockerArgs("container", "start", "--attach", "--interactive", handle.RuntimeID), jit); err != nil {
		return handle, errors.New("container launch failed; clean up the generation")
	}
	return handle, nil
}

// Find verifies exact root-controlled labels and the expected runtime identity
// even after process restarts. An empty runtime ID is permitted only for
// reconciliation/cleanup of an interrupted create, never a fresh launch.
func (d *Docker) find(ctx context.Context, handle Handle) (string, error) {
	if err := d.validate(handle.Identity); err != nil {
		return "", err
	}
	n := slotNames(handle.Identity)
	raw, err := d.docker(ctx, "container", "ls", "--all", "--no-trunc", "--filter=name=^/"+n.container+"$", "--format={{.ID}}|{{.Label \""+slotLabel+"\"}}")
	if err != nil {
		return "", errors.New("container identity lookup failed")
	}
	line := strings.TrimSpace(string(raw))
	if line == "" {
		return "", nil
	}
	parts := strings.Split(line, "|")
	if len(parts) != 2 || !nativeID.MatchString(parts[0]) || parts[1] != n.label || (handle.RuntimeID != "" && parts[0] != handle.RuntimeID) {
		return "", errors.New("container identity or label mismatch")
	}
	return parts[0], nil
}
func (d *Docker) Inspect(ctx context.Context, handle Handle) (RuntimeState, error) {
	var state RuntimeState
	id, err := d.find(ctx, handle)
	if err != nil {
		return state, err
	}
	if id == "" {
		return state, errors.New("container slot is absent")
	}
	raw, err := d.docker(ctx, "container", "inspect", "--format={{json .State}}", id)
	if err != nil {
		return state, errors.New("container state unavailable")
	}
	var observed struct {
		Running    bool
		ExitCode   int
		OOMKilled  bool
		StartedAt  time.Time
		FinishedAt time.Time
	}
	if json.Unmarshal(raw, &observed) != nil {
		return state, errors.New("invalid container state")
	}
	return RuntimeState{Running: observed.Running, ExitCode: observed.ExitCode, OOMKilled: observed.OOMKilled, StartedAt: observed.StartedAt, FinishedAt: observed.FinishedAt}, nil
}
func (d *Docker) Stop(ctx context.Context, handle Handle) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	id, err := d.find(ctx, handle)
	if err != nil || id == "" {
		return err
	}
	if _, err = d.docker(ctx, "container", "stop", "--time=10", id); err != nil {
		return errors.New("container stop failed")
	}
	return nil
}
func (d *Docker) Cleanup(ctx context.Context, handle Handle) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.validate(handle.Identity); err != nil {
		return err
	}
	n := slotNames(handle.Identity)
	if err := d.markStarted(n); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	id, err := d.find(ctx, handle)
	if err != nil {
		return err
	}
	if id != "" {
		if _, err = d.docker(ctx, "container", "rm", "--force", "--volumes", id); err != nil {
			return errors.New("container cleanup failed")
		}
	}
	raw, err := d.docker(ctx, "network", "ls", "--filter=name="+n.network, "--format={{.Name}}|{{.Label \""+slotLabel+"\"}}")
	if err != nil {
		return errors.New("slot network lookup failed")
	}
	line := strings.TrimSpace(string(raw))
	if line != "" {
		if line != n.network+"|"+n.label {
			return errors.New("slot network identity mismatch")
		}
		if _, err = d.docker(ctx, "network", "rm", n.network); err != nil {
			return errors.New("slot network cleanup failed")
		}
	}
	// Rules are removed only after this exact generation's container and
	// network are gone. Check each rule so interrupted cleanup can be retried.
	for _, rule := range firewallRules(n) {
		err = d.firewall(ctx, rule, "-C")
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 1 {
				continue
			}
			return errors.New("slot firewall state unavailable")
		}
		if err = d.firewall(ctx, rule, "-D"); err != nil {
			return errors.New("slot firewall cleanup failed")
		}
	}
	// Keep the start tombstone until the caller retires the host, preventing a
	// late same-generation invocation after cleanup.
	return nil
}

// Runtime identity is never exposed as a provider-specific scheduling input.
func (h Handle) String() string {
	return fmt.Sprintf("slot %s generation %d", h.Identity.JobKey, h.Identity.Generation)
}
