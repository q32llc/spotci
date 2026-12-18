package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/executor"
)

var routePattern = regexp.MustCompile(`^spotci-container-[a-z0-9][a-z0-9-]{0,40}-[1-9][0-9]*-[1-9][0-9]*$`)
var routePrefixPattern = regexp.MustCompile(`^spotci-container-[a-z0-9][a-z0-9-]{0,40}$`)
var shaPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)

type ContainerHostConfig struct {
	executor.Host
	InstanceName     string `json:"instance_name"`
	HourlyCostMicros int64  `json:"hourly_cost_micros"`
}

type ContainerRoute struct {
	Approval    executor.Approval `json:"approval"`
	RoutePrefix string            `json:"route_prefix"`
	// The GitHub runner group must restrict access to a reviewed reusable
	// workflow pinned by SHA. The approval's Workflow is its trusted caller.
	WorkflowRef string `json:"workflow_ref"`
}

type ManagedContainerPool struct {
	Name        string              `json:"name"`
	Region      string              `json:"region"`
	MachineType string              `json:"machine_type"`
	Host        ContainerHostConfig `json:"host"`
}

type ContainerConfig struct {
	ManagedPool    *ManagedContainerPool `json:"managed_pool,omitempty"`
	MaxSlots       int                   `json:"max_slots"`
	Enabled        bool                  `json:"enabled"`
	ServiceAccount string                `json:"service_account"`
	RunnerGroupID  int64                 `json:"runner_group_id"`
	Hosts          []ContainerHostConfig `json:"hosts"`
	Routes         []ContainerRoute      `json:"routes"`
}

func parseContainerConfig(raw, repository string, vmGroup int64) (ContainerConfig, error) {
	var cfg ContainerConfig
	if raw == "" {
		return cfg, nil
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return cfg, errors.New("invalid container executor configuration")
	}
	if !cfg.Enabled {
		return ContainerConfig{}, nil
	}
	if cfg.ServiceAccount == "" || cfg.RunnerGroupID <= 0 || cfg.RunnerGroupID == vmGroup || (len(cfg.Hosts) == 0 && cfg.ManagedPool == nil) || len(cfg.Routes) == 0 || cfg.MaxSlots < 1 {
		return cfg, errors.New("container executor requires dedicated service account, runner group, hosts and approved routes")
	}
	seenHosts, seenRoutes := map[string]bool{}, map[string]bool{}
	if cfg.ManagedPool != nil {
		managed := cfg.ManagedPool
		supported := false
		for _, shape := range sizeCatalog {
			if shape.ID == managed.MachineType {
				supported = managed.Host.CPUMillis <= int64(shape.VCPU)*1000-250 && managed.Host.MemoryMiB <= shape.MemoryMiB-512 && managed.Host.WorkspaceMiB <= managed.Host.MemoryMiB
				break
			}
		}
		if !supported {
			return cfg, errors.New("managed container host limits exceed the machine shape after OS headroom")
		}
		if len(cfg.Hosts) != 0 || managed.Name == "" || managed.Region == "" || managed.MachineType == "" || managed.Host.MaxSlots < 1 || managed.Host.CPUMillis < 1 || managed.Host.MemoryMiB < 128 || managed.Host.WorkspaceMiB < 64 || managed.Host.HourlyCostMicros < 1 {
			return cfg, errors.New("invalid managed container host pool")
		}
	}
	for _, host := range cfg.Hosts {
		if host.ID == "" || host.InstanceName == "" || host.MaxSlots < 1 || host.CPUMillis < 1 || host.MemoryMiB < 128 || host.WorkspaceMiB < 64 || host.HourlyCostMicros < 1 || seenHosts[host.ID] {
			return cfg, errors.New("invalid or duplicate container host")
		}
		seenHosts[host.ID] = true
	}
	for _, route := range cfg.Routes {
		if !strings.EqualFold(route.Approval.Repository, repository) || !routePrefixPattern.MatchString(route.RoutePrefix) || seenRoutes[route.RoutePrefix] || !shaPattern.MatchString(route.Approval.Variant) || !strings.HasPrefix(route.WorkflowRef, repository+"/.github/workflows/") || !strings.Contains(route.WorkflowRef, "@") || !shaPattern.MatchString(route.WorkflowRef[strings.LastIndex(route.WorkflowRef, "@")+1:]) {
			return cfg, errors.New("container route requires unique label prefix and exact reviewed workflow/revision")
		}
		probe := executor.Workload{ID: 1, Attempt: 1, Repository: route.Approval.Repository, Workflow: route.Approval.Workflow, Job: route.Approval.Job, Variant: route.Approval.Variant, Trusted: true, OptIn: true, CapabilitiesKnown: true}
		if decision, err := executor.Select(executor.Policy{Enabled: true, Approvals: []executor.Approval{route.Approval}}, probe); err != nil || decision.Kind != executor.Container {
			return cfg, errors.New("invalid container workload approval")
		}
		fits := false
		hosts := cfg.Hosts
		if cfg.ManagedPool != nil {
			hosts = []ContainerHostConfig{cfg.ManagedPool.Host}
		}
		for _, host := range hosts {
			limits := route.Approval.Limits
			if limits.CPUMillis <= host.CPUMillis && limits.MemoryMiB <= host.MemoryMiB && limits.WorkspaceMiB <= host.WorkspaceMiB {
				fits = true
				break
			}
		}
		if !fits {
			return cfg, errors.New("approved workload exceeds every configured container host")
		}
		seenRoutes[route.RoutePrefix] = true
	}
	return cfg, nil
}
func (c ContainerConfig) host(id, name string) (ContainerHostConfig, bool) {
	for _, h := range c.Hosts {
		if h.ID == id && h.InstanceName == name {
			return h, true
		}
	}
	return ContainerHostConfig{}, false
}
func (c ContainerConfig) route(job contract.Job) (ContainerRoute, bool) {
	label := containerRouteLabel(job.Labels)
	for _, route := range c.Routes {
		if label == routeLabel(route, job) {
			return route, true
		}
	}
	return ContainerRoute{}, false
}
func routeLabel(route ContainerRoute, job contract.Job) string {
	return fmt.Sprintf("%s-%d-%d", route.RoutePrefix, job.RunID, job.Attempt)
}
func containerRouteLabel(labels []string) string {
	found := ""
	for _, label := range labels {
		if routePattern.MatchString(label) {
			if found != "" && found != label {
				return ""
			}
			found = label
		}
	}
	return found
}
func initialExecution(labels []string) *contract.ExecutionInfo {
	route := containerRouteLabel(labels)
	if route != "" {
		return &contract.ExecutionInfo{Mode: "pending", Reason: "Verifying the requested container route and workflow approval.", RouteLabel: route}
	}
	return &contract.ExecutionInfo{Mode: executor.VM, Reason: "Disposable VM is the default executor."}
}

type routedGitHub interface {
	VerifyContainerRoute(context.Context, contract.Job, ContainerRoute, ContainerConfig) error
	RegisterContainer(context.Context, string, contract.Job, ContainerRoute, ContainerConfig) (Registration, error)
	RegisterVMRoute(context.Context, string, string, string) (Registration, error)
}

func (a *GitHubApp) VerifyContainerRoute(ctx context.Context, job contract.Job, route ContainerRoute, config ContainerConfig) error {
	token, err := a.access(ctx)
	if err != nil {
		return err
	}
	groupURL := "https://api.github.com/orgs/" + url.PathEscape(a.cfg.Org) + "/actions/runner-groups/" + strconv.FormatInt(config.RunnerGroupID, 10)
	var group struct {
		ID           int64    `json:"id"`
		Visibility   string   `json:"visibility"`
		AllowsPublic bool     `json:"allows_public_repositories"`
		Restricted   bool     `json:"restricted_to_workflows"`
		Workflows    []string `json:"selected_workflows"`
	}
	if err = request(ctx, a.http, http.MethodGet, groupURL, token, nil, &group); err != nil {
		return err
	}
	if group.ID != config.RunnerGroupID || group.Visibility != "selected" || group.AllowsPublic || !group.Restricted || !hasLabel(group.Workflows, route.WorkflowRef) {
		return errors.New("container runner group is not restricted to the approved workflow")
	}
	// No other workflow may use this shared host's runner group unless it is
	// explicitly configured and reviewed by this installation administrator.
	for _, workflow := range group.Workflows {
		allowed := false
		for _, candidate := range config.Routes {
			if candidate.WorkflowRef == workflow {
				allowed = true
				break
			}
		}
		if !allowed {
			return errors.New("container runner group includes an unapproved workflow")
		}
	}
	var repositories struct {
		Total        int `json:"total_count"`
		Repositories []struct {
			FullName string `json:"full_name"`
			Private  bool   `json:"private"`
		} `json:"repositories"`
	}
	if err = request(ctx, a.http, http.MethodGet, groupURL+"/repositories?per_page=2", token, nil, &repositories); err != nil {
		return err
	}
	if repositories.Total != 1 || len(repositories.Repositories) != 1 || !repositories.Repositories[0].Private || !strings.EqualFold(repositories.Repositories[0].FullName, job.Repository) {
		return errors.New("container runner group is not restricted to the selected private repository")
	}
	var run struct {
		ID                  int64  `json:"id"`
		Attempt             int    `json:"run_attempt"`
		HeadSHA             string `json:"head_sha"`
		Path                string `json:"path"`
		Event               string `json:"event"`
		ReferencedWorkflows []struct {
			Path string `json:"path"`
			SHA  string `json:"sha"`
		} `json:"referenced_workflows"`
		HeadRepository struct {
			FullName string `json:"full_name"`
			Private  bool   `json:"private"`
		} `json:"head_repository"`
	}
	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/actions/runs/%d", a.cfg.Repository, job.RunID)
	if err = request(ctx, a.http, http.MethodGet, endpoint, token, nil, &run); err != nil {
		return err
	}
	approvedWorkflow := strings.SplitN(route.WorkflowRef, "@", 2)
	referenced := false
	for _, workflow := range run.ReferencedWorkflows {
		if strings.SplitN(workflow.Path, "@", 2)[0] == approvedWorkflow[0] && workflow.SHA == approvedWorkflow[1] {
			referenced = true
			break
		}
	}
	if !referenced {
		return errors.New("workflow run did not reference the pinned reusable workflow")
	}
	if run.ID != job.RunID || run.Attempt != job.Attempt || run.HeadSHA != route.Approval.Variant || job.SHA != route.Approval.Variant || strings.SplitN(run.Path, "@", 2)[0] != route.Approval.Workflow || !run.HeadRepository.Private || !strings.EqualFold(run.HeadRepository.FullName, job.Repository) || (run.Event != "push" && run.Event != "workflow_dispatch") || job.Name != route.Approval.Job || containerRouteLabel(job.Labels) != routeLabel(route, job) {
		return errors.New("workflow run is outside the reviewed container workload")
	}
	return nil
}

func (a *GitHubApp) RegisterContainer(ctx context.Context, name string, job contract.Job, route ContainerRoute, config ContainerConfig) (Registration, error) {
	if err := a.VerifyContainerRoute(ctx, job, route, config); err != nil {
		return Registration{}, err
	}
	return a.registerLabels(ctx, name, config.RunnerGroupID, []string{"self-hosted", "Linux", "X64", routeLabel(route, job), regionLabelPrefix + a.cfg.Region, regionLabelPrefix + "primary"})
}
func (a *GitHubApp) RegisterVMRoute(ctx context.Context, name, label, location string) (Registration, error) {
	if !routePattern.MatchString(label) {
		return Registration{}, errors.New("invalid executor route label")
	}
	return a.registerLabels(ctx, name, a.cfg.RunnerGroupID, append(a.vmLabels(location), label))
}

func (s *Server) selectExecution(ctx context.Context, job contract.Job) *contract.ExecutionInfo {
	label := containerRouteLabel(job.Labels)
	vm := func(reason string) *contract.ExecutionInfo {
		return &contract.ExecutionInfo{Mode: executor.VM, Reason: reason, RouteLabel: label}
	}
	if label == "" {
		return vm("Disposable VM is the default executor.")
	}
	if !acceptsLocation(job, s.cfg.Region) {
		return vm("Requested region is outside the primary-region container pool; using a disposable VM.")
	}
	if !s.cfg.Containers.Enabled {
		return vm("Container pools are disabled; using a disposable VM.")
	}
	// Container runners intentionally lack the generic spotci label so a
	// different approved workflow job cannot accidentally match the slot.
	for _, label := range job.Labels {
		if label != "self-hosted" && label != "Linux" && label != "X64" && label != containerRouteLabel(job.Labels) && label != regionLabelPrefix+s.cfg.Region && label != regionLabelPrefix+"primary" {
			return vm("The requested runner labels require the disposable VM executor.")
		}
	}
	route, ok := s.cfg.Containers.route(job)
	if !ok {
		return vm("The workload route is not approved for container execution; using a disposable VM.")
	}
	github, ok := s.github.(routedGitHub)
	if !ok {
		return vm("Container route verification is unavailable; using a disposable VM.")
	}
	if err := github.VerifyContainerRoute(ctx, job, route, s.cfg.Containers); err != nil {
		return vm("The workflow or runner group does not match the reviewed container approval; using a disposable VM.")
	}
	return &contract.ExecutionInfo{Mode: executor.Container, Reason: "The reviewed trusted workflow and restricted runner group permit an isolated container slot.", RouteLabel: label, CPULimitMillis: route.Approval.Limits.CPUMillis, MemoryLimitMiB: route.Approval.Limits.MemoryMiB}
}
