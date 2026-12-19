package platform

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

func nonzeroTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

func summarize(job contract.Job, pool string, now time.Time) contract.JobSummary {
	job = representRecovery(job)
	if job.Execution == nil {
		job.Execution = initialExecution(job.Labels)
	}
	out := contract.JobSummary{
		ID: job.ID, InstallationID: job.InstallationID, Repository: job.Repository, RunID: job.RunID,
		Attempt: job.Attempt, SHA: job.SHA, Ref: job.Ref, Name: job.Name, Status: job.Status,
		Conclusion: job.Conclusion, CancelRequested: job.CancelRequested, Outcome: jobOutcome(job), Recovery: job.Recovery, Sizing: job.Sizing, Placement: job.Placement, WorkflowID: job.WorkflowID, WorkflowBlobSHA: job.WorkflowBlobSHA, Workflow: job.Workflow, GitHubURL: job.GitHubURL, RunnerID: job.RunnerID,
		RunnerName: job.RunnerName, InstanceID: job.InstanceID, Generation: job.Generation,
		Pool: pool, ObservedAt: job.ObservedAt, Execution: job.Execution, ConsoleURL: fmt.Sprintf("/jobs/%d", job.ID),
	}
	for _, e := range job.Events {
		switch e.Kind {
		case "queued":
			out.QueuedAt = nonzeroTime(e.At)
		case "running":
			out.StartedAt = nonzeroTime(e.At)
		case "finished":
			out.FinishedAt = nonzeroTime(e.At)
		}
	}
	if out.QueuedAt != nil {
		end := now
		if out.StartedAt != nil {
			end = *out.StartedAt
		} else if out.FinishedAt != nil {
			end = *out.FinishedAt
		}
		wait := int64(max(0, end.Sub(*out.QueuedAt).Seconds()))
		out.WaitSeconds = &wait
	}
	return out
}

func (s *Server) describePool(v poolView, now time.Time) contract.Pool {
	p := contract.Pool{ID: s.cfg.Pool, Limit: v.Policy.limit(now, s.hardLimit()), BaseLimit: 1, HardLimit: s.hardLimit(), Paused: v.Policy.Paused, Version: v.Policy.Version, ScaleExpiresAt: nonzeroTime(v.Policy.ScaleExpiresAt), ObservedAt: now, SourceObservedAt: nonzeroTime(v.ObservedAt), ConsoleURL: "/pools/" + url.PathEscape(s.cfg.Pool)}
	if s.cfg.sizingEnabled() {
		p.DefaultSize = s.cfg.DefaultSize
		p.ConfiguredSizes = s.cfg.sizingPolicy().Sizes
		p.SpeculativeBudgetMicros = s.cfg.PrewarmBudgetMicros
		p.SpeculativeReservedMicros = v.WarmReservedMicros
		for _, w := range v.Workers {
			if w.Phase == "warm" {
				p.WarmWorkers++
			}
		}
	}
	for _, j := range v.Active {
		switch j.Status {
		case "queued":
			p.Queued++
		case "in_progress":
			p.Running++
		}
	}
	p.WorkerCount = len(v.Workers) + v.ContainerSlots
	p.ContainerSlots = v.ContainerSlots
	p.ContainerSlotLimit = s.cfg.Containers.MaxSlots
	p.Locations = s.regionalWorkerSummaries(v, now)
	return p
}

func runnerID(w *worker) string {
	if w.RunnerName != "" {
		return w.RunnerName
	}
	return fmt.Sprintf("spotci-%s-%d", w.InstanceID, w.Generation)
}

func describeRunner(w *worker, pool string) contract.Runner {
	job := w.Assigned
	if job == 0 {
		job = w.Candidate
	}
	return contract.Runner{ID: runnerID(w), Name: w.RunnerName, InstanceID: w.InstanceID, Generation: w.Generation,
		Phase: w.Phase, MachineType: w.Size, Location: w.Location, WorkerPool: w.PoolName, Draining: w.DrainOperation != "", JobID: job, ObservedAt: w.Seen, Pool: pool, Events: append([]contract.Event{}, w.Events...),
		ConsoleURL: "/runners/" + url.PathEscape(runnerID(w)),
	}
}

func (s *Server) explain(job contract.Job, v poolView, now time.Time) contract.Explanation {
	job = representRecovery(job)
	out := contract.Explanation{ObservedAt: now, Job: summarize(job, s.cfg.Pool, now), Pool: s.describePool(v, now),
		Evidence: append([]contract.Event{}, job.Events...), Missing: []string{}}
	if out.Job.QueuedAt == nil {
		out.Missing = append(out.Missing, "queued timestamp")
	}
	if out.Job.ObservedAt == nil {
		out.Missing = append(out.Missing, "latest GitHub observation")
	} else if job.Status != "completed" && now.Sub(*out.Job.ObservedAt) > 2*time.Minute {
		out.Missing = append(out.Missing, "recent GitHub observation")
	}
	if v.ObservedAt.IsZero() {
		out.Missing = append(out.Missing, "successful pool reconciliation")
	} else {
		out.Evidence = append(out.Evidence, contract.Event{Kind: "pool_observed", At: v.ObservedAt, Source: "controller", Detail: "Last successful reconciliation"})
		if now.Sub(v.ObservedAt) > 2*time.Minute {
			out.Missing = append(out.Missing, "recent pool reconciliation")
		}
	}
	if job.Status == "in_progress" {
		out.Reason = "running"
		out.Message = "GitHub reports this job is running."
		out.NextStep = "Follow the job in GitHub."
		return out
	}
	if job.Status == "completed" {
		out.Reason = "completed"
		out.Message = "GitHub reports this job completed."
		if job.Conclusion != "" {
			out.Message += " Result: " + job.Conclusion + "."
		}
		out.NextStep = "Review the job result and timeline."
		return out
	}
	if job.CancelRequested {
		out.Reason = "cancellation_requested"
		out.Message = "Cancellation was recorded for this GitHub run."
		out.NextStep = "Wait for GitHub to confirm the run outcome."
		return out
	}
	if v.Policy.Paused {
		out.Reason = "pool_paused"
		out.Message = "The pool is paused. New capacity will not start."
		out.NextStep = "Resume the pool to admit waiting work."
		return out
	}
	if job.Placement != nil && !s.cfg.regionalEnabled() && !acceptsLocation(job, s.cfg.Region) {
		out.Reason = "allowed_locations_unavailable"
		out.Message = "Requested location is not configured for this installation."
		out.NextStep = "Wait for capacity in the permitted location."
		return out
	}
	if job.Placement != nil {
		switch job.Placement.Rule {
		case "allowed_locations_unavailable":
			out.Reason = job.Placement.Rule
			out.Message = job.Placement.Reason
			out.NextStep = "Wait for capacity in the permitted location."
			return out
		case "regional_failover":
			out.Reason = job.Placement.Rule
			out.Message = "Selected " + job.Placement.RequestedLocation + ": " + job.Placement.Reason
			out.NextStep = "Follow worker provisioning in the permitted alternate region."
			return out
		}
	}
	if job.Execution != nil && job.Execution.Mode == "container" {
		out.Reason = "container_capacity"
		out.Message = "The reviewed workload is waiting for an isolated container slot on its opted-in host pool."
		out.NextStep = "Review available shared host capacity and the executor decision."
		return out
	}
	if job.Execution != nil && job.Execution.Mode == "pending" {
		out.Reason = "executor_verification"
		out.Message = "SpotCI is verifying the requested executor route and trusted workflow."
		out.NextStep = "Wait for executor verification."
		return out
	}
	var workers []*worker
	for _, w := range v.Workers {
		workers = append(workers, w)
	}
	sort.Slice(workers, func(i, j int) bool { return runnerID(workers[i]) < runnerID(workers[j]) })
	var running []int64
	for _, w := range workers {
		out.Evidence = append(out.Evidence, contract.Event{Kind: "worker_seen", At: w.Seen, Source: "worker", Detail: "Worker " + runnerID(w) + " phase " + w.Phase})
		for _, active := range v.Active {
			if active.ID == w.Assigned && active.Status == "in_progress" && active.ID != job.ID {
				running = append(running, active.ID)
				for _, e := range active.Events {
					if e.Kind == "running" {
						e.Detail = fmt.Sprintf("Running job %d started", active.ID)
						out.Evidence = append(out.Evidence, e)
					}
				}
			}
		}
		if now.Sub(w.Seen) > 2*time.Minute {
			out.Missing = append(out.Missing, "recent worker heartbeat")
		}
	}
	if len(running) >= out.Pool.Limit {
		out.Reason = "pool_limit"
		out.Message = fmt.Sprintf("The pool limit is %d. Its workers are running jobs %v.", out.Pool.Limit, running)
		out.NextStep = "Wait for a running job to finish or temporarily raise the pool limit."
		return out
	}
	if len(v.Requests) > 0 {
		out.Reason = "capacity_requested"
		out.Message = "The controller requested a worker and has not observed its supervisor yet."
		out.NextStep = "Wait for the worker to boot."
		return out
	}
	for _, w := range workers {
		switch w.Phase {
		case "boot", "claiming":
			out.Reason = "worker_booting"
			out.Message = "A pool worker is starting or registering with GitHub."
		case "retire":
			out.Reason = "worker_retiring"
			out.Message = "A pool worker is retiring."
		default:
			continue
		}
		out.NextStep = "Refresh to follow worker progress."
		return out
	}
	if len(workers) > len(running) {
		out.Reason = "awaiting_assignment"
		out.Message = "A worker is registered and GitHub has not reported an assignment."
		out.NextStep = "Refresh to follow GitHub assignment."
		return out
	}
	out.Reason = "awaiting_capacity"
	out.Message = "The job is queued and no worker is recorded in the pool."
	out.NextStep = "Refresh to follow the next capacity reconciliation."
	return out
}

func (s *Server) authorizeRead(r *http.Request) error {
	_, err := s.authorize(r, s.cfg.APISA, s.cfg.MCPSA, s.cfg.OperatorPrincipal)
	return err
}

func (s *Server) readHandler(fn func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := s.authorizeRead(r); err != nil {
			fail(w, 403, "identity denied")
			return
		}
		fn(w, r)
	}
}

func (s *Server) fleetHTTP(w http.ResponseWriter, r *http.Request) {
	v, err := s.store.ReadPool(r.Context())
	if err != nil {
		fail(w, 503, "pool observation unavailable")
		return
	}
	recent, err := s.store.ListJobs(r.Context(), jobFilter{}, 8, 0)
	if err != nil {
		fail(w, 503, "job history unavailable")
		return
	}
	now := s.now().UTC()
	p := s.describePool(v, now)
	out := contract.FleetSummary{RunnerParity: parityAt(v.RunnerParity, now), ObservedAt: now, Health: "healthy", Project: s.cfg.Project, InstallationID: s.cfg.InstallationID,
		Pool: p, Running: p.Running, Queued: p.Queued, Recent: []contract.JobSummary{}, Attention: []contract.Explanation{}}
	if p.SourceObservedAt == nil || now.Sub(*p.SourceObservedAt) > 2*time.Minute {
		out.Health = "degraded"
	}
	for _, job := range v.Active {
		if job.ObservedAt == nil || now.Sub(*job.ObservedAt) > 2*time.Minute {
			out.Health = "degraded"
			break
		}
	}
	for _, j := range recent {
		out.Recent = append(out.Recent, summarize(j, p.ID, now))
	}
	var queued []contract.Job
	for _, j := range v.Active {
		if j.Status == "queued" {
			queued = append(queued, j)
		}
	}
	sort.Slice(queued, func(i, j int) bool {
		a, b := summarize(queued[i], p.ID, now), summarize(queued[j], p.ID, now)
		if a.QueuedAt != nil && b.QueuedAt != nil && !a.QueuedAt.Equal(*b.QueuedAt) {
			return a.QueuedAt.Before(*b.QueuedAt)
		}
		if (a.QueuedAt != nil) != (b.QueuedAt != nil) {
			return a.QueuedAt != nil
		}
		return a.ID < b.ID
	})
	if len(queued) > 0 {
		e := s.explain(queued[0], v, now)
		out.OldestWaiting = &e.Job
		out.Attention = append(out.Attention, e)
	}
	writeJSON(w, out)
}

func parseJobFilter(r *http.Request) (jobFilter, int, int64, error) {
	q := r.URL.Query()
	f := jobFilter{repository: q.Get("repository"), status: q.Get("status")}
	if f.repository == "" {
		f.repository = q.Get("repo")
	}
	if f.status != "" && rank(f.status) == 0 {
		return f, 0, 0, errors.New("invalid status")
	}
	var err error
	if raw := q.Get("run_id"); raw != "" {
		f.runID, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || f.runID <= 0 {
			return f, 0, 0, errors.New("invalid run id")
		}
	}
	if raw := q.Get("attempt"); raw != "" {
		f.attempt, err = strconv.Atoi(raw)
		if err != nil || f.attempt <= 0 {
			return f, 0, 0, errors.New("invalid attempt")
		}
	}
	limit := 25
	if raw := q.Get("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 100 {
			return f, 0, 0, errors.New("limit must be between 1 and 100")
		}
	}
	var before int64
	if raw := q.Get("cursor"); raw != "" {
		data, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil || !strings.HasPrefix(string(data), f.prefix()) {
			return f, 0, 0, errors.New("invalid cursor")
		}
		before, err = strconv.ParseInt(strings.TrimPrefix(string(data), f.prefix()), 10, 64)
		if err != nil || before <= 0 {
			return f, 0, 0, errors.New("invalid cursor")
		}
	}
	return f, limit, before, nil
}

func (s *Server) jobsHTTP(w http.ResponseWriter, r *http.Request) {
	f, limit, before, err := parseJobFilter(r)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	out := contract.JobPage{ObservedAt: s.now().UTC(), Jobs: []contract.JobSummary{}}
	if pool := r.URL.Query().Get("pool"); pool != "" && pool != s.cfg.Pool {
		writeJSON(w, out)
		return
	}
	list, err := s.store.ListJobs(r.Context(), f, limit+1, before)
	if err != nil {
		fail(w, 503, "job history unavailable")
		return
	}
	if len(list) > limit {
		list = list[:limit]
		out.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(f.prefix() + strconv.FormatInt(list[len(list)-1].ID, 10)))
	}
	for _, j := range list {
		out.Jobs = append(out.Jobs, summarize(j, s.cfg.Pool, out.ObservedAt))
	}
	writeJSON(w, out)
}

func (s *Server) explainHTTP(w http.ResponseWriter, r *http.Request) {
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
	v, err := s.store.ReadPool(r.Context())
	if err != nil {
		fail(w, 503, "pool observation unavailable")
		return
	}
	for _, active := range v.Active {
		if active.ID == id {
			job = active
			break
		}
	}
	if err := s.currentSizing(r.Context(), &job); err != nil {
		fail(w, 503, "sizing unavailable")
		return
	}
	writeJSON(w, s.explain(job, v, s.now().UTC()))
}

func (s *Server) poolsHTTP(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id != "" && id != s.cfg.Pool {
		fail(w, 404, "pool not found")
		return
	}
	v, err := s.store.ReadPool(r.Context())
	if err != nil {
		fail(w, 503, "pool observation unavailable")
		return
	}
	now := s.now().UTC()
	p := s.describePool(v, now)
	if id != "" {
		writeJSON(w, p)
		return
	}
	writeJSON(w, contract.PoolPage{ObservedAt: now, Pools: []contract.Pool{p}})
}

func (s *Server) runnersHTTP(w http.ResponseWriter, r *http.Request) {
	v, err := s.store.ReadPool(r.Context())
	if err != nil {
		fail(w, 503, "pool observation unavailable")
		return
	}
	id := r.PathValue("id")
	if id != "" {
		for _, wkr := range v.Workers {
			if runnerID(wkr) == id {
				writeJSON(w, describeRunner(wkr, s.cfg.Pool))
				return
			}
		}
		wr, err := s.store.ReadWorker(r.Context(), id)
		if errors.Is(err, ErrNotFound) {
			fail(w, 404, "runner not found")
			return
		}
		if err != nil {
			fail(w, 503, "runner unavailable")
			return
		}
		wr.Phase = "retired"
		writeJSON(w, describeRunner(&wr, s.cfg.Pool))
		return
	}
	limit := 25
	if raw := r.URL.Query().Get("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 100 {
			fail(w, 400, "limit must be between 1 and 100")
			return
		}
	}
	var before string
	if cursor := r.URL.Query().Get("cursor"); cursor != "" {
		data, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || !strings.HasPrefix(string(data), "runner/") || len(data) <= 7 || len(data) > 512 {
			fail(w, 400, "invalid runner cursor")
			return
		}
		before = strings.TrimPrefix(string(data), "runner/")
	}
	history, err := s.store.ListWorkers(r.Context(), limit+1, before)
	if err != nil {
		fail(w, 503, "runner history unavailable")
		return
	}
	out := contract.RunnerPage{ObservedAt: s.now().UTC(), Runners: []contract.Runner{}}
	activeIDs := map[string]bool{}
	for _, wkr := range v.Workers {
		activeID := runnerID(wkr)
		activeIDs[activeID] = true
		if before == "" || activeID < before {
			out.Runners = append(out.Runners, describeRunner(wkr, s.cfg.Pool))
		}
	}
	for _, wr := range history {
		if !activeIDs[runnerID(&wr)] {
			out.Runners = append(out.Runners, describeRunner(&wr, s.cfg.Pool))
		}
	}
	sort.Slice(out.Runners, func(i, j int) bool { return out.Runners[i].ID > out.Runners[j].ID })
	if len(out.Runners) > limit {
		out.Runners = out.Runners[:limit]
		out.NextCursor = base64.RawURLEncoding.EncodeToString([]byte("runner/" + out.Runners[len(out.Runners)-1].ID))
	}
	writeJSON(w, out)
}

func jobOutcome(job contract.Job) string {
	if job.Status == "completed" && job.Conclusion == "success" {
		return "success"
	}
	if job.Status == "completed" && (job.Conclusion == "cancelled" || job.CancelRequested) {
		return "canceled"
	}
	started, exited, loss := false, false, false
	for _, event := range job.Events {
		switch event.Kind {
		case "running":
			started = true
		case "worker_exit":
			exited = true
		case "worker_lost":
			loss = true
		}
	}
	if loss {
		return "infrastructure_loss"
	}
	if job.Status != "completed" {
		return ""
	}
	if started && exited && job.Conclusion == "failure" {
		return "job_failure"
	}
	return "missing_evidence"
}
