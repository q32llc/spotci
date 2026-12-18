package executor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type recorded struct {
	binary string
	args   []string
}
type fakeCommands struct {
	calls        []recorded
	containers   map[string]string
	networks     map[string]string
	started      []string
	secret       []byte
	failFirewall bool
}

func (c *fakeCommands) run(_ context.Context, binary string, args []string) ([]byte, error) {
	c.calls = append(c.calls, recorded{binary, append([]string(nil), args...)})
	if binary != dockerPath {
		if c.failFirewall && len(args) > 1 && args[1] == "-I" {
			return nil, errors.New("injected firewall error")
		}
		return nil, nil
	}
	args = args[2:]
	if args[0] == "image" {
		return []byte("null"), nil
	}
	if args[0] == "network" {
		switch args[1] {
		case "create":
			name := args[len(args)-1]
			for _, arg := range args {
				if strings.HasPrefix(arg, "--label="+slotLabel+"=") {
					c.networks[name] = strings.TrimPrefix(arg, "--label="+slotLabel+"=")
				}
			}
			return []byte("network"), nil
		case "ls":
			name := strings.TrimPrefix(args[2], "--filter=name=")
			if label, ok := c.networks[name]; ok {
				return []byte(name + "|" + label + "\n"), nil
			}
			return nil, nil
		case "rm":
			delete(c.networks, args[2])
			return nil, nil
		}
	}
	if args[0] == "container" {
		switch args[1] {
		case "create":
			var name, label string
			for i, arg := range args {
				if arg == "--name" {
					name = args[i+1]
				}
				if arg == "--label" {
					label = strings.TrimPrefix(args[i+1], slotLabel+"=")
				}
			}
			c.containers[name] = label
			return []byte(label + "\n"), nil
		case "ls":
			name := strings.TrimPrefix(args[4], "--filter=name=^/")
			name = strings.TrimSuffix(name, "$")
			if label, ok := c.containers[name]; ok {
				return []byte(label + "|" + label + "\n"), nil
			}
			return nil, nil
		case "inspect":
			return []byte(`{"Running":true,"ExitCode":0,"OOMKilled":false}`), nil
		case "stop":
			return nil, nil
		case "rm":
			for name, label := range c.containers {
				if args[len(args)-1] == label {
					delete(c.containers, name)
				}
			}
			return nil, nil
		}
	}
	return nil, errors.New("unexpected fake command")
}
func (c *fakeCommands) start(_ context.Context, binary string, args []string, secret []byte) error {
	c.calls = append(c.calls, recorded{binary, append([]string(nil), args...)})
	c.started = append(c.started, args[len(args)-1])
	c.secret = append([]byte(nil), secret...)
	return nil
}

func TestDockerPlansCredentialAndGenerationIsolation(t *testing.T) {
	commands := &fakeCommands{containers: map[string]string{}, networks: map[string]string{}}
	stateDir := t.TempDir()
	d := &Docker{hostID: "shared-host", commands: commands, stateDir: stateDir}
	ctx := context.Background()
	ledger := New()
	p := policy()
	h := host()
	now := time.Now()
	start := func(id int64) Handle {
		slot, _, err := ledger.Reserve(h, workload(id), p, now)
		if err != nil {
			t.Fatal(err)
		}
		claimed, ok := ledger.Claim(slot.Identity)
		if !ok {
			t.Fatal("claim failed")
		}
		handle, err := d.Start(ctx, claimed, []byte("seeded-secret"))
		if err != nil {
			t.Fatal(err)
		}
		return handle
	}
	a := start(1)
	b := start(2)
	if a.RuntimeID == b.RuntimeID || slotNames(a.Identity).bridge == slotNames(b.Identity).bridge {
		t.Fatal("shared container identity")
	}
	if string(commands.secret) != "seeded-secret" {
		t.Fatal("JIT stdin not delivered")
	}
	var create, firewall, metadata bool
	for _, call := range commands.calls {
		joined := strings.Join(call.args, " ")
		if strings.Contains(joined, "seeded-secret") || strings.Contains(joined, "--mount") || strings.Contains(joined, "--volume") || strings.Contains(joined, "--privileged") || strings.Contains(joined, "--env") || strings.Contains(joined, "--network=host") {
			t.Fatalf("unsafe command %s", joined)
		}
		if strings.Contains(joined, "container create") {
			create = true
			for _, required := range []string{"--user=10001:10001", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges=true", "--pull=never", "--pids-limit=128", "--memory=2048m", "--tmpfs=/work", "--log-driver=none"} {
				if !strings.Contains(joined, required) {
					t.Fatalf("missing %s", required)
				}
			}
		}
		if strings.Contains(joined, "DOCKER-USER") && strings.Contains(joined, "-d 169.254.0.0/16") {
			metadata = true
		}
		if strings.Contains(joined, "INPUT") && strings.Contains(joined, "-j REJECT") {
			firewall = true
		}
	}
	if !create || !firewall || !metadata {
		t.Fatal("container plan omitted isolation")
	}
	if err := d.Stop(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := d.Cleanup(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, ok := commands.containers[slotNames(b.Identity).container]; !ok {
		t.Fatal("neighbor container deleted")
	}
	if _, ok := commands.networks[slotNames(b.Identity).network]; !ok {
		t.Fatal("neighbor network deleted")
	}
	if state, err := d.Inspect(ctx, b); err != nil || !state.Running {
		t.Fatal("neighbor not running")
	}
	forged := b
	forged.RuntimeID = a.RuntimeID
	if err := d.Stop(ctx, forged); err == nil {
		t.Fatal("forged runtime identity accepted")
	}
	restarted := &Docker{hostID: d.hostID, commands: commands, stateDir: stateDir}
	slot := ledger.Slots[a.Identity.Key()]
	if _, err := restarted.Start(ctx, slot, []byte("new-secret")); err == nil {
		t.Fatal("late generation revived after restart")
	}
	if err := d.Cleanup(ctx, b); err != nil {
		t.Fatal(err)
	}
	if len(commands.containers) != 0 || len(commands.networks) != 0 {
		t.Fatal("runtime resources leaked")
	}
}

func TestDockerFailsClosedWithoutFirewall(t *testing.T) {
	commands := &fakeCommands{containers: map[string]string{}, networks: map[string]string{}, failFirewall: true}
	d := &Docker{hostID: "shared-host", commands: commands, stateDir: t.TempDir()}
	ledger := New()
	slot, _, err := ledger.Reserve(host(), workload(9), policy(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	claimed, _ := ledger.Claim(slot.Identity)
	handle, err := d.Start(context.Background(), claimed, []byte("secret"))
	if err == nil || len(commands.started) != 0 || len(commands.containers) != 0 {
		t.Fatal("container started without firewall")
	}
	if err := d.Cleanup(context.Background(), handle); err != nil {
		t.Fatal(err)
	}
	if len(commands.networks) != 0 {
		t.Fatal("failed isolation leaked network")
	}
}
