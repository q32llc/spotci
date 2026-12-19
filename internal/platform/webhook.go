package platform

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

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
	if err = s.dispatchPending(r.Context()); err != nil {
		slog.Warn("enqueue reconciliation failed", "error", err)
	}
	w.WriteHeader(202)
}
