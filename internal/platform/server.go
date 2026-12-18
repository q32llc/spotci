package platform

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	"google.golang.org/api/idtoken"
)

type Config struct {
	Mode, Project, Region, Pool, Org, Repository, AppID, PrivateKeyFile, WebhookSecretFile, ControllerURL, Queue, TaskSA, WorkerSA, APISA, MCPSA string
	OperatorEmail                                                                                                                                string
	MaxCapacity                                                                                                                                  int
	DefaultSize                                                                                                                                  string
	SizePools                                                                                                                                    map[string]string
	SizeRates                                                                                                                                    map[string]int64
	SecondaryRegion                                                                                                                              string
	SecondarySizePools                                                                                                                           map[string]string
	PrimaryRegionLimit, SecondaryRegionLimit                                                                                                     int
	PrewarmBudgetMicros                                                                                                                          int64
	PrewarmMinutes                                                                                                                               int
	Containers                                                                                                                                   ContainerConfig
	InstallationID, RunnerGroupID                                                                                                                int64
}

func ConfigFromEnv() (Config, error) {
	c := Config{Mode: os.Getenv("MODE"), Project: os.Getenv("PROJECT_ID"), Region: os.Getenv("REGION"), Pool: os.Getenv("POOL_NAME"), Org: os.Getenv("GITHUB_ORG"), Repository: os.Getenv("GITHUB_REPOSITORY"), AppID: os.Getenv("GITHUB_APP_ID"), PrivateKeyFile: os.Getenv("GITHUB_PRIVATE_KEY_FILE"), WebhookSecretFile: os.Getenv("GITHUB_WEBHOOK_SECRET_FILE"), ControllerURL: strings.TrimRight(os.Getenv("CONTROLLER_URL"), "/"), Queue: os.Getenv("TASK_QUEUE"), TaskSA: os.Getenv("TASK_SERVICE_ACCOUNT"), WorkerSA: os.Getenv("WORKER_SERVICE_ACCOUNT"), APISA: os.Getenv("API_SERVICE_ACCOUNT"), MCPSA: os.Getenv("MCP_SERVICE_ACCOUNT")}
	c.OperatorEmail = strings.ToLower(strings.TrimSpace(os.Getenv("SPOTCI_OPERATOR_EMAIL")))
	c.MaxCapacity = 2
	if raw := os.Getenv("SPOTCI_MAX_CAPACITY"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 20 {
			return c, errors.New("SPOTCI_MAX_CAPACITY must be 1–20")
		}
		c.MaxCapacity = n
	}
	c.DefaultSize = strings.TrimSpace(os.Getenv("SPOTCI_DEFAULT_SIZE"))
	if raw := os.Getenv("SPOTCI_SIZE_POOLS"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &c.SizePools); err != nil {
			return c, errors.New("invalid SPOTCI_SIZE_POOLS JSON mapping")
		}
	}
	if raw := os.Getenv("SPOTCI_SIZE_RATES"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &c.SizeRates); err != nil {
			return c, errors.New("invalid SPOTCI_SIZE_RATES JSON mapping")
		}
	}
	if raw := os.Getenv("SPOTCI_PREWARM_BUDGET_MICROS"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			return c, errors.New("invalid SPOTCI_PREWARM_BUDGET_MICROS")
		}
		c.PrewarmBudgetMicros = n
	}
	if c.PrewarmBudgetMicros > 0 {
		c.PrewarmMinutes = 5
	}
	if raw := os.Getenv("SPOTCI_PREWARM_MINUTES"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > 30 {
			return c, errors.New("invalid SPOTCI_PREWARM_MINUTES")
		}
		c.PrewarmMinutes = n
	}
	c.SecondaryRegion = strings.TrimSpace(os.Getenv("SPOTCI_SECONDARY_REGION"))
	if raw := os.Getenv("SPOTCI_SECONDARY_SIZE_POOLS"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &c.SecondarySizePools); err != nil {
			return c, errors.New("invalid SPOTCI_SECONDARY_SIZE_POOLS JSON mapping")
		}
	}
	for _, setting := range []struct {
		key   string
		value *int
	}{{"SPOTCI_PRIMARY_REGION_LIMIT", &c.PrimaryRegionLimit}, {"SPOTCI_SECONDARY_REGION_LIMIT", &c.SecondaryRegionLimit}} {
		if raw := os.Getenv(setting.key); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 || n > c.MaxCapacity {
				return c, fmt.Errorf("invalid %s", setting.key)
			}
			*setting.value = n
		}
	}
	if err := validateRegionalConfig(c); err != nil {
		return c, err
	}
	if err := validateSizingConfig(c); err != nil {
		return c, err
	}
	c.InstallationID, _ = strconv.ParseInt(os.Getenv("GITHUB_INSTALLATION_ID"), 10, 64)
	c.RunnerGroupID, _ = strconv.ParseInt(os.Getenv("GITHUB_RUNNER_GROUP_ID"), 10, 64)
	var err error
	c.Containers, err = parseContainerConfig(os.Getenv("SPOTCI_CONTAINER_CONFIG"), c.Repository, c.RunnerGroupID)
	if err != nil {
		return c, err
	}
	if c.Mode != "controller" && c.Mode != "webhook" {
		return c, errors.New("MODE must be controller or webhook")
	}
	if c.Project == "" || c.Region == "" || c.Pool == "" || c.ControllerURL == "" || c.Queue == "" || c.TaskSA == "" || c.InstallationID <= 0 || c.Org == "" || !strings.HasPrefix(strings.ToLower(c.Repository), strings.ToLower(c.Org)+"/") {
		return c, errors.New("missing or invalid required installation settings")
	}
	if c.Containers.Enabled && (c.Containers.ServiceAccount == c.WorkerSA || c.Containers.ServiceAccount == c.TaskSA || c.Containers.ServiceAccount == c.APISA || c.Containers.ServiceAccount == c.MCPSA || c.Containers.ServiceAccount == "spotci-controller@"+c.Project+".iam.gserviceaccount.com" || c.Containers.ServiceAccount == "spotci-webhook@"+c.Project+".iam.gserviceaccount.com") {
		return c, errors.New("container hosts require a distinct service account")
	}
	if c.Containers.Enabled && c.Containers.ManagedPool != nil && c.Containers.ServiceAccount != "spotci-container-host@"+c.Project+".iam.gserviceaccount.com" {
		return c, errors.New("managed shared host requires its dedicated project service account")
	}
	if c.Mode == "controller" && (c.WorkerSA == "" || c.APISA == "" || c.AppID == "" || c.PrivateKeyFile == "" || c.RunnerGroupID <= 0) {
		return c, errors.New("missing controller settings")
	}
	if c.Mode == "webhook" && c.WebhookSecretFile == "" {
		return c, errors.New("missing webhook secret file")
	}
	return c, nil
}

type identity struct{ Email, Project, InstanceID, InstanceName string }
type verifyIdentity func(context.Context, string, string) (identity, error)

func googleIdentity(ctx context.Context, token, audience string) (identity, error) {
	p, err := idtoken.Validate(ctx, token, audience)
	if err != nil {
		return identity{}, err
	}
	if p.Issuer != "https://accounts.google.com" && p.Issuer != "accounts.google.com" {
		return identity{}, errors.New("unexpected token issuer")
	}
	str := func(m map[string]any, k string) string {
		if v, ok := m[k].(string); ok {
			return v
		}
		return ""
	}
	google, _ := p.Claims["google"].(map[string]any)
	compute, _ := google["compute_engine"].(map[string]any)
	return identity{Email: str(p.Claims, "email"), Project: str(compute, "project_id"), InstanceID: str(compute, "instance_id"), InstanceName: str(compute, "instance_name")}, nil
}

type Server struct {
	cfg               Config
	store             Store
	provider          Provider
	containerProvider Provider
	github            GitHub
	dispatcher        Dispatcher
	webhookSecret     []byte
	verify            verifyIdentity
	now               func() time.Time
}

func NewServer(ctx context.Context, cfg Config) (*Server, error) {
	store, err := NewDatastore(ctx, cfg.Project, cfg.Pool)
	if err != nil {
		return nil, err
	}
	cloud, err := NewGCP(ctx, cfg)
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, store: store, provider: cloud, dispatcher: cloud, verify: googleIdentity, now: time.Now}
	if cfg.Mode == "controller" && cfg.Containers.Enabled && cfg.Containers.ManagedPool != nil {
		managed := cfg.Containers.ManagedPool
		if managed.Region != cfg.Region || managed.Name == cfg.Pool {
			return nil, errors.New("managed container hosts require a distinct primary-region pool")
		}
		containerCfg := cfg
		containerCfg.Pool = managed.Name
		containerCfg.Region = managed.Region
		containerCfg.MaxCapacity = 1
		s.containerProvider, err = NewGCP(ctx, containerCfg)
		if err != nil {
			return nil, err
		}
	}
	if cfg.regionalEnabled() {
		provider, err := NewRegionalGCP(cloud, cfg)
		if err != nil {
			return nil, err
		}
		s.provider = provider
	} else if len(cfg.SizePools) > 0 {
		provider, err := NewAdaptiveGCP(cloud, cfg.SizePools, cfg.DefaultSize, cfg.MaxCapacity)
		if err != nil {
			return nil, err
		}
		s.provider = provider
	}
	if cfg.Mode == "webhook" {
		s.webhookSecret, err = os.ReadFile(cfg.WebhookSecretFile)
		if err != nil {
			return nil, err
		}
		s.webhookSecret = []byte(strings.TrimSpace(string(s.webhookSecret)))
		if len(s.webhookSecret) == 0 {
			return nil, errors.New("empty webhook secret")
		}
	} else {
		s.github, err = NewGitHubApp(cfg)
		if err != nil {
			return nil, err
		}
	}
	return s, nil
}
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+contract.HealthPath, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	if s.cfg.Mode == "webhook" {
		mux.HandleFunc("POST "+contract.WebhookPath, s.webhook)
	} else {
		mux.HandleFunc("POST "+contract.ReconcilePath, s.reconcileHTTP)
		mux.HandleFunc("POST "+contract.WorkerPath, s.workerHTTP)
		mux.HandleFunc("POST "+contract.ContainerWorkerPath, s.containerHTTP)
		mux.HandleFunc("GET "+contract.JobsPath+"{id}", s.jobHTTP)
		mux.HandleFunc("GET "+contract.FleetPath, s.readHandler(s.fleetHTTP))
		mux.HandleFunc("GET /v1/doctor", s.readHandler(s.fleetHTTP))
		mux.HandleFunc("GET "+contract.JobListPath, s.readHandler(s.jobsHTTP))
		mux.HandleFunc("GET "+contract.JobsPath+"{id}/explain", s.readHandler(s.explainHTTP))
		mux.HandleFunc("GET "+contract.JobsPath+"{id}/sizing", s.readHandler(s.sizingHTTP))
		mux.HandleFunc("GET "+contract.RunnersPath, s.readHandler(s.runnersHTTP))
		mux.HandleFunc("GET "+contract.RunnersPath+"/{id}", s.readHandler(s.runnersHTTP))
		mux.HandleFunc("GET "+contract.PoolsPath, s.readHandler(s.poolsHTTP))
		mux.HandleFunc("GET "+contract.PoolsPath+"/{id}", s.readHandler(s.poolsHTTP))
		mux.HandleFunc("POST "+contract.OperationPreviewPath, s.previewHTTP)
		mux.HandleFunc("POST "+contract.OperationCommitPath, s.commitHTTP)
		mux.HandleFunc("GET "+contract.OperationsPath+"{id}", s.readHandler(s.operationHTTP))
		mux.HandleFunc("GET "+contract.AuditPath, s.readHandler(s.auditHTTP))
	}
	return mux
}
func (s *Server) authorize(r *http.Request, allowed ...string) (identity, error) {
	token := r.Header.Get("X-SpotCI-Identity")
	if token == "" {
		token = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	if token == "" {
		return identity{}, errors.New("missing identity")
	}
	id, err := s.verify(r.Context(), token, s.cfg.ControllerURL)
	if err == nil && id.Email != "" {
		for _, sa := range allowed {
			if id.Email == sa {
				return id, nil
			}
		}
	}
	return identity{}, errors.New("identity denied")
}
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, status int, msg string) { http.Error(w, msg, status) }
func (s *Server) reconcileHTTP(w http.ResponseWriter, r *http.Request) {
	if _, err := s.authorize(r, s.cfg.TaskSA); err != nil {
		fail(w, 403, "identity denied")
		return
	}
	if err := s.Reconcile(r.Context()); err != nil {
		if !errors.Is(err, errBusy) {
			slog.Warn("reconcile failed", "error", err)
		}
		fail(w, 503, "retry reconcile")
		return
	}
	w.WriteHeader(204)
}
func (s *Server) workerHTTP(w http.ResponseWriter, r *http.Request) {
	id, err := s.authorize(r, s.cfg.WorkerSA)
	if err != nil {
		fail(w, 403, "identity denied")
		return
	}
	var event contract.WorkerEvent
	if err = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&event); err != nil {
		fail(w, 400, "invalid worker event")
		return
	}
	if id.Project != s.cfg.Project || id.InstanceID == "" || id.InstanceID != event.InstanceID || id.InstanceName != event.InstanceName || event.Generation != 1 {
		fail(w, 403, "worker identity mismatch")
		return
	}
	result, err := s.Worker(r.Context(), event)
	if err != nil {
		if !errors.Is(err, errBusy) {
			slog.Warn("worker request failed", "error", err)
		}
		fail(w, 503, "retry worker event")
		return
	}
	writeJSON(w, result)
}
func (s *Server) jobHTTP(w http.ResponseWriter, r *http.Request) {
	if err := s.authorizeRead(r); err != nil {
		fail(w, 403, "identity denied")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		fail(w, 400, "invalid job id")
		return
	}
	job, err := s.store.GetJob(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		fail(w, 404, "job not found")
		return
	}
	if err != nil {
		fail(w, 503, "job unavailable")
		return
	}
	if job.Execution == nil {
		job.Execution = initialExecution(job.Labels)
	}
	job.Outcome = jobOutcome(job)
	if err := s.currentSizing(r.Context(), &job); err != nil {
		fail(w, 503, "sizing unavailable")
		return
	}
	writeJSON(w, representRecovery(job))
}

type githubJob struct {
	ID           int64     `json:"id"`
	RunID        int64     `json:"run_id"`
	Attempt      int       `json:"run_attempt"`
	HeadBranch   string    `json:"head_branch"`
	WorkflowName string    `json:"workflow_name"`
	HeadSHA      string    `json:"head_sha"`
	Name         string    `json:"name"`
	Status       string    `json:"status"`
	Conclusion   string    `json:"conclusion"`
	HTMLURL      string    `json:"html_url"`
	RunnerID     int64     `json:"runner_id"`
	RunnerName   string    `json:"runner_name"`
	Labels       []string  `json:"labels"`
	CreatedAt    time.Time `json:"created_at"`
	StartedAt    time.Time `json:"started_at"`
	CompletedAt  time.Time `json:"completed_at"`
}

func (j githubJob) contract(installation int64, repository string) contract.Job {
	job := contract.Job{ID: j.ID, InstallationID: installation, Repository: repository, RunID: j.RunID, Attempt: j.Attempt, SHA: j.HeadSHA, Ref: j.HeadBranch, Workflow: j.WorkflowName, Name: j.Name, Status: j.Status, Conclusion: j.Conclusion, GitHubURL: j.HTMLURL, RunnerID: j.RunnerID, RunnerName: j.RunnerName, Labels: append([]string(nil), j.Labels...)}
	if locations := requestedLocations(j.Labels); len(locations) > 0 {
		job.Placement = &contract.JobPlacement{AllowedLocations: locations}
	}
	// Preserve GitHub's lifecycle timestamps across the webhook and API paths.
	// A completed job can supply execution evidence even if its in-progress
	// delivery was missed. A skipped or unassigned job does not establish a run.
	if j.Status == "queued" && !j.CreatedAt.IsZero() {
		job.Events = append(job.Events, contract.Event{Kind: "queued", At: j.CreatedAt})
	}
	if rank(j.Status) >= 2 && (j.RunnerID != 0 || j.RunnerName != "") && !j.StartedAt.IsZero() {
		job.Events = append(job.Events, contract.Event{Kind: "running", At: j.StartedAt})
	}
	if j.Status == "completed" && !j.CompletedAt.IsZero() {
		job.Events = append(job.Events, contract.Event{Kind: "finished", At: j.CompletedAt, Detail: j.Conclusion})
	}
	return job
}
func hasLabel(labels []string, label string) bool {
	for _, l := range labels {
		if l == label {
			return true
		}
	}
	return false
}
func (s *Server) webhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	if err != nil {
		fail(w, 400, "invalid delivery body")
		return
	}
	mac := hmac.New(sha256.New, s.webhookSecret)
	mac.Write(body)
	expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(expected), []byte(r.Header.Get("X-Hub-Signature-256"))) {
		fail(w, 401, "invalid signature")
		return
	}
	if r.Header.Get("X-GitHub-Event") == "ping" {
		w.WriteHeader(204)
		return
	}
	if r.Header.Get("X-GitHub-Event") != "workflow_job" {
		w.WriteHeader(204)
		return
	}
	if r.Header.Get("X-GitHub-Delivery") == "" {
		fail(w, 400, "missing delivery id")
		return
	}
	var hook struct {
		Installation struct {
			ID int64 `json:"id"`
		} `json:"installation"`
		Repository struct {
			FullName string `json:"full_name"`
			Private  bool   `json:"private"`
		} `json:"repository"`
		Action string    `json:"action"`
		Job    githubJob `json:"workflow_job"`
	}
	if err = json.Unmarshal(body, &hook); err != nil {
		fail(w, 400, "invalid webhook")
		return
	}
	if hook.Installation.ID != s.cfg.InstallationID {
		fail(w, 403, "installation denied")
		return
	}
	if !hook.Repository.Private || !strings.EqualFold(hook.Repository.FullName, s.cfg.Repository) || (!hasLabel(hook.Job.Labels, "spotci") && containerRouteLabel(hook.Job.Labels) == "") || !hasLabel(hook.Job.Labels, "self-hosted") {
		w.WriteHeader(204)
		return
	}
	job := hook.Job.contract(hook.Installation.ID, hook.Repository.FullName)
	if rank(hook.Action) == 0 {
		w.WriteHeader(204)
		return
	}
	if job.ID <= 0 || job.RunID <= 0 || job.Attempt < 0 || hook.Action != job.Status {
		fail(w, 400, "invalid job event")
		return
	}
	at := s.now()
	if err = s.observeJob(r.Context(), job, at, "github webhook"); err != nil {
		slog.Warn("persist delivery failed", "error", err)
		fail(w, 503, "retry delivery")
		return
	}
	// Persisted demand can be recovered by Scheduler if this dispatch fails.
	if err = s.dispatcher.Dispatch(r.Context()); err != nil {
		slog.Warn("enqueue reconciliation failed", "error", err)
	}
	w.WriteHeader(202)
}
func rank(status string) int {
	switch status {
	case "queued":
		return 1
	case "in_progress":
		return 2
	case "completed":
		return 3
	}
	return 0
}
func addEvent(events []contract.Event, kind string, at time.Time, source, detail string) []contract.Event {
	for _, e := range events {
		if e.Kind == kind && e.Detail == detail {
			return events
		}
	}
	events = append(events, contract.Event{Kind: kind, At: at.UTC(), Source: source, Detail: detail})
	sort.SliceStable(events, func(i, j int) bool { return events[i].At.Before(events[j].At) })
	return events
}

// GitHub's reported event time takes precedence over an earlier receipt-only
// observation. There is one event per authoritative GitHub job stage.
const reportedTimeSuffix = " reported time"

func mergeStage(events []contract.Event, fact contract.Event) []contract.Event {
	for i, event := range events {
		if event.Kind != fact.Kind {
			continue
		}
		if strings.HasSuffix(fact.Source, reportedTimeSuffix) && !strings.HasSuffix(event.Source, reportedTimeSuffix) {
			if fact.Detail == "" {
				fact.Detail = event.Detail
			}
			events[i] = fact
			sort.SliceStable(events, func(i, j int) bool { return events[i].At.Before(events[j].At) })
		}
		return events
	}
	return addEvent(events, fact.Kind, fact.At, fact.Source, fact.Detail)
}

func githubStageFacts(in contract.Job, at time.Time, source string) []contract.Event {
	var facts []contract.Event
	for _, evidence := range in.Events {
		if evidence.At.IsZero() || (evidence.Kind != "queued" && evidence.Kind != "running" && evidence.Kind != "finished") {
			continue
		}
		evidence.Source = source + reportedTimeSuffix
		evidence.At = evidence.At.UTC()
		facts = append(facts, evidence)
	}
	kind := in.Status
	if kind == "in_progress" {
		kind = "running"
	}
	if kind == "completed" {
		kind = "finished"
	}
	if rank(in.Status) == 0 {
		return facts
	}
	for _, fact := range facts {
		if fact.Kind == kind {
			return facts
		}
	}
	return append(facts, contract.Event{Kind: kind, At: at.UTC(), Source: source, Detail: in.Conclusion})
}

func (s *Server) observeJob(ctx context.Context, in contract.Job, at time.Time, source string) error {
	s.cfg.normalizeJobLocations(&in)
	facts := githubStageFacts(in, at, source)
	return s.store.Update(ctx, func(st *state, j jobs) error {
		in := in
		observed := at.UTC()
		in.ObservedAt = &observed
		old, err := j.Get(in.ID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if old.ID != 0 && (old.RunID != in.RunID || (old.Attempt != 0 && in.Attempt != 0 && old.Attempt != in.Attempt) || !strings.EqualFold(old.Repository, in.Repository)) {
			return errors.New("job identity changed")
		}
		if old.ID != 0 {
			if old.ObservedAt != nil && old.ObservedAt.After(observed) {
				in.ObservedAt = old.ObservedAt
			}
			// Out-of-order observations can contribute missing lifecycle evidence
			// and runner identity, without reviving terminal demand or changing
			// a known conclusion or assignment.
			if rank(old.Status) > rank(in.Status) {
				in.Status = old.Status
				in.Conclusion = old.Conclusion
				if old.RunnerID != 0 {
					in.RunnerID = old.RunnerID
				}
				if old.RunnerName != "" {
					in.RunnerName = old.RunnerName
				}
			}
			if old.Status == "completed" && old.Conclusion != "" {
				in.Conclusion = old.Conclusion
			}
			if in.Attempt == 0 {
				in.Attempt = old.Attempt
			}
			in.Events = old.Events
			in.Execution = old.Execution
			in.CancelRequested = old.CancelRequested
			if len(in.Labels) == 0 {
				in.Labels = old.Labels
			}
			in.Recovery = old.Recovery
			in.Sizing = old.Sizing
			if old.Placement != nil {
				if in.Placement != nil && len(in.Placement.AllowedLocations) > 0 {
					old.Placement.AllowedLocations = in.Placement.AllowedLocations
				}
				in.Placement = old.Placement
			}
			if in.WorkflowID == 0 {
				in.WorkflowID = old.WorkflowID
			}
			in.WorkflowBlobSHA = old.WorkflowBlobSHA
			in.WorkflowBlobChecked = old.WorkflowBlobChecked
			if in.Workflow == "" {
				in.Workflow = old.Workflow
			}
			in.InstanceID = old.InstanceID
			in.Generation = old.Generation
			if in.Ref == "" {
				in.Ref = old.Ref
			}
			if in.SHA == "" {
				in.SHA = old.SHA
			}
			if in.Name == "" {
				in.Name = old.Name
			}
			if in.GitHubURL == "" {
				in.GitHubURL = old.GitHubURL
			}
			if in.RunnerID == 0 {
				in.RunnerID = old.RunnerID
			}
			if in.RunnerName == "" {
				in.RunnerName = old.RunnerName
			}
			if in.Conclusion == "" {
				in.Conclusion = old.Conclusion
			}
		} else {
			in.Events = nil
			in.Execution = initialExecution(in.Labels)
		}
		for _, fact := range facts {
			if fact.Kind == "finished" {
				fact.Detail = in.Conclusion
			}
			in.Events = mergeStage(in.Events, fact)
		}
		if in.RunnerName != "" && rank(in.Status) >= 2 {
			var matching *worker
			for _, wr := range st.Workers {
				if wr.RunnerName == in.RunnerName {
					matching = wr
					break
				}
			}
			if associateContainer(st, &in, at) {
				// Generation-bound container assignment.
			} else if wr := matching; wr != nil {
				if associateWorker(&in, wr) {
					s.bindWorkerPlacement(&in, wr, at)
					s.attachWorkerSizing(&in, wr, at)
					if err := s.noteConcurrency(st, j, &in, at); err != nil {
						return err
					}
					if in.Status == "completed" {
						wr.Phase = "retire"
						if wr.CompletedSeen.IsZero() {
							wr.CompletedSeen = at
						}
					}
				}
			} else {
				wr, err := j.GetWorker(in.RunnerName)
				if err != nil && !errors.Is(err, ErrNotFound) {
					return err
				}
				if err == nil && associateWorker(&in, &wr) {
					s.bindWorkerPlacement(&in, &wr, at)
					if err := s.recordSizingObservation(j, &in, &wr, at); err != nil {
						return err
					}
					if err := j.PutWorker(wr); err != nil {
						return err
					}
				}
			}
		}
		var cancelled bool
		if err := j.GetMeta(cancelledRunKind, strconv.FormatInt(in.RunID, 10), &cancelled); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if cancelled {
			in.CancelRequested = true
		}
		if in.Status == "completed" {
			delete(st.Active, in.ID)
		} else {
			st.Active[in.ID] = true
		}
		return j.Put(in)
	})
}
func associateWorker(job *contract.Job, wr *worker) bool {
	if wr.Location != "" && !acceptsLocation(*job, wr.Location) {
		return false
	}
	if wr.Assigned != 0 && wr.Assigned != job.ID {
		return false
	}
	if wr.RunnerID != 0 && job.RunnerID != 0 && wr.RunnerID != job.RunnerID {
		return false
	}
	wr.Assigned = job.ID
	job.InstanceID = wr.InstanceID
	job.Generation = wr.Generation
	if job.RunnerID == 0 {
		job.RunnerID = wr.RunnerID
	}
	for _, e := range wr.Events {
		job.Events = addEvent(job.Events, e.Kind, e.At, e.Source, e.Detail)
	}
	return true
}
func randomOwner() string {
	return rand.Text()
}
