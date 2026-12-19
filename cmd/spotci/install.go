package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

// The signed AWS release packages the CLI with its deployment script,
// Terraform modules, and Lambda binaries.
func installationCommand(command string, args []string, out io.Writer, in io.Reader) error {
	provider := ""
	releaseRoot := ""
	var forwarded []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--provider" || arg == "--release-root":
			if i+1 == len(args) {
				return fmt.Errorf("%s requires a value", arg)
			}
			if arg == "--provider" {
				provider = args[i+1]
			} else {
				releaseRoot = args[i+1]
			}
			i++
		case strings.HasPrefix(arg, "--provider="):
			provider = strings.TrimPrefix(arg, "--provider=")
		case strings.HasPrefix(arg, "--release-root="):
			releaseRoot = strings.TrimPrefix(arg, "--release-root=")
		default:
			forwarded = append(forwarded, arg)
		}
	}
	if provider != "aws" {
		return errors.New("installation requires --provider aws; use the existing release installer for Google Cloud")
	}
	script, err := installerPath(releaseRoot)
	if err != nil {
		return err
	}
	cmd := exec.Command("python3", append([]string{script, command}, forwarded...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, os.Stderr
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	return runInstaller(cmd, signals)
}

// The CLI owns the terminal signal and forwards it to the Python installer.
// A separate process group prevents Ctrl-C from killing both the wrapper and
// Terraform independently while Terraform is trying to persist partial state.
func runInstaller(cmd *exec.Cmd, signals <-chan os.Signal) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case sig := <-signals:
			// One graceful interrupt. Further terminal interrupts are intercepted
			// while the child finishes its state-preserving shutdown.
			_ = cmd.Process.Signal(sig)
		case <-done:
		}
	}()
	return cmd.Wait()
}

func installerPath(root string) (string, error) {
	if root != "" {
		script := filepath.Join(root, "scripts", "aws_install.py")
		if info, err := os.Stat(script); err == nil && info.Mode().IsRegular() {
			return filepath.Abs(script)
		}
		return "", fmt.Errorf("AWS installer is missing from release root %q", root)
	}
	// Packaged CLI binaries sit in a sibling directory. Source users can
	// identify their trusted checkout explicitly with --release-root.
	executable, err := os.Executable()
	if err == nil {
		script := filepath.Join(filepath.Dir(executable), "..", "scripts", "aws_install.py")
		if info, statErr := os.Stat(script); statErr == nil && info.Mode().IsRegular() {
			return filepath.Abs(script)
		}
	}
	return "", errors.New("AWS installer is missing; pass --release-root pointing to the verified release directory")
}
