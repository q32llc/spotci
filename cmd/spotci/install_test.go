package main

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"testing"
	"time"
)

func TestInstallerSignalHelper(t *testing.T) {
	if os.Getenv("SPOTCI_TEST_INSTALLER_SIGNAL") != "1" {
		return
	}
	dir := os.Getenv("SPOTCI_TEST_INSTALLER_DIR")
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt)
	defer signal.Stop(interrupted)
	if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-interrupted:
		// Simulate the installer waiting for Terraform's durable state save.
		time.Sleep(100 * time.Millisecond)
		if err := os.WriteFile(filepath.Join(dir, "saved"), []byte("partial state"), 0600); err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wrapper did not forward interrupt")
	}
}

func TestRunInstallerWaitsForGracefulInterrupt(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestInstallerSignalHelper$")
	cmd.Env = append(os.Environ(), "SPOTCI_TEST_INSTALLER_SIGNAL=1", "SPOTCI_TEST_INSTALLER_DIR="+dir)
	signals := make(chan os.Signal, 2)
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
				signals <- os.Interrupt
				signals <- os.Interrupt
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if err := runInstaller(cmd, signals); err != nil {
		t.Fatal(err)
	}
	<-sent
	data, err := os.ReadFile(filepath.Join(dir, "saved"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "partial state" {
		t.Fatal(errors.New("wrapper returned before child saved state"))
	}
}
