package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/executor"
)

func TestSharedHostJournalRejectsForeignAndMismatchedGeneration(t *testing.T) {
	for _, tc := range []struct {
		name, host, filename string
	}{
		{name: "foreign host", host: "foreign", filename: "7.json"},
		{name: "mismatched generation", host: "123", filename: "8.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, events, _ := fakeSupervisor(t, 200, contract.WorkerResponse{})
			host := &sharedHost{supervisor: s, journal: t.TempDir(), slots: map[string]executor.Handle{}, active: map[string]bool{}}
			handle := executor.Handle{Identity: executor.Identity{HostID: tc.host, JobKey: "job", Generation: 7}, RuntimeID: "listener"}
			raw, err := json.Marshal(handle)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(host.journal, tc.filename), raw, 0600); err != nil {
				t.Fatal(err)
			}
			if err := host.recover(context.Background()); err == nil {
				t.Fatal("foreign or mismatched journal entered cleanup")
			}
			if len(host.slots) != 0 || len(*events) != 0 {
				t.Fatal("invalid journal created controller inventory or issued a request")
			}
		})
	}
}
