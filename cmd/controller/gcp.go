package main

import (
	"context"
	"fmt"

	"github.com/q32llc/spotci/internal/platform"
	"github.com/q32llc/spotci/internal/providers/gcp/compute"
	"github.com/q32llc/spotci/internal/providers/gcp/dispatch"
	gcpidentity "github.com/q32llc/spotci/internal/providers/gcp/identity"
	gcpstate "github.com/q32llc/spotci/internal/providers/gcp/state"
	"golang.org/x/oauth2/google"
)

func newGCPServer(ctx context.Context, cfg platform.Config) (*platform.Server, error) {
	if cfg.RuntimeDriver() != "gcp" || cfg.WorkerDriver() != "gcp" {
		return nil, fmt.Errorf("unsupported runtime %q or worker provider %q", cfg.RuntimeDriver(), cfg.WorkerDriver())
	}
	backend, err := gcpstate.New(ctx, cfg.Project, cfg.Pool)
	if err != nil {
		return nil, err
	}
	client, err := google.DefaultClient(ctx, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		return nil, err
	}
	fleet := compute.New(client, cfg.Project, cfg.Region, cfg.Pool, cfg.MaxCapacity)
	deps := platform.Dependencies{
		Store:       platform.NewRecordStore(backend),
		PoolFactory: fleet.ForPool,
		Dispatcher:  dispatch.New(client, cfg.Project, cfg.Region, cfg.Queue, cfg.ControllerURL, cfg.TaskSA),
		Identity:    gcpidentity.Verify,
	}
	if cfg.Mode == "controller" && cfg.Containers.Enabled && cfg.Containers.ManagedPool != nil {
		managed := cfg.Containers.ManagedPool
		deps.ContainerProvider = compute.New(client, cfg.Project, managed.Region, managed.Name, 1)
	}
	return platform.NewServerWithDependencies(cfg, deps)
}
