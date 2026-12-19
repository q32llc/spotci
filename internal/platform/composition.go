package platform

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/fleet"
	"github.com/q32llc/spotci/internal/identity"
)

// Dependencies contains the implementation choices for a customer installation.
type Dependencies struct {
	Store             Store
	PoolFactory       fleet.PoolFactory
	Dispatcher        Dispatcher
	Identity          identity.Verifier
	ContainerProvider Provider
	GitHub            GitHub
}

// NewServerWithDependencies uses the same scheduling and admission path for all
// providers. The composition root is responsible for authenticating to clouds.
func NewServerWithDependencies(cfg Config, deps Dependencies) (*Server, error) {
	if deps.Store == nil || deps.PoolFactory == nil || deps.Dispatcher == nil || deps.Identity == nil {
		return nil, errors.New("incomplete installation dependencies")
	}
	var provider Provider
	var err error
	switch {
	case cfg.regionalEnabled():
		provider, err = NewRegionalProvider(deps.PoolFactory, cfg)
	case len(cfg.SizePools) > 0:
		provider, err = NewAdaptiveProvider(deps.PoolFactory, cfg.Region, cfg.SizePools, cfg.DefaultSize, cfg.MaxCapacity)
	default:
		provider, err = deps.PoolFactory(cfg.Region, cfg.Pool)
	}
	if err != nil {
		return nil, fmt.Errorf("construct worker fleet: %w", err)
	}
	if provider == nil {
		return nil, errors.New("worker fleet provider is required")
	}
	s := &Server{cfg: cfg, store: deps.Store, provider: provider, dispatcher: deps.Dispatcher, verify: deps.Identity, now: time.Now}
	if cfg.Mode == "controller" && cfg.Containers.Enabled && cfg.Containers.ManagedPool != nil {
		managed := cfg.Containers.ManagedPool
		if managed.Region != cfg.Region || managed.Name == cfg.Pool {
			return nil, errors.New("managed container hosts require a distinct primary-region pool")
		}
		if deps.ContainerProvider == nil {
			return nil, errors.New("managed container provider is required")
		}
		s.containerProvider = deps.ContainerProvider
	}
	switch cfg.Mode {
	case "webhook":
		s.webhookSecret, err = os.ReadFile(cfg.WebhookSecretFile)
		if err != nil {
			return nil, err
		}
		s.webhookSecret = []byte(strings.TrimSpace(string(s.webhookSecret)))
		if len(s.webhookSecret) == 0 {
			return nil, errors.New("empty webhook secret")
		}
	case "controller":
		s.github = deps.GitHub
		if s.github == nil {
			s.github, err = NewGitHubApp(cfg)
			if err != nil {
				return nil, err
			}
		}
	default:
		return nil, errors.New("invalid server mode")
	}
	return s, nil
}
