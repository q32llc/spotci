package platform

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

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
	// Group lookup is only needed for rare historical/ambiguous records, and
	// only during authoritative GitHub API refresh. Keep webhook admission
	// independent of GitHub request availability.
	var unresolved *unresolvedRegistration
	err := s.observeJobState(ctx, in, at, source, &unresolved)
	if err != nil || unresolved == nil {
		return err
	}
	resolved, err := s.resolveObservedRunner(ctx, *unresolved, in.RunnerID)
	if err != nil {
		slog.Warn("Could not confirm historical runner identity", "error", err)
		return nil
	}
	if resolved {
		return s.observeJobState(ctx, in, at, source, nil)
	}
	return nil
}

func (s *Server) observeJobState(ctx context.Context, in contract.Job, at time.Time, source string, unresolved **unresolvedRegistration) error {
	s.cfg.normalizeJobLocations(&in)
	facts := githubStageFacts(in, at, source)
	return s.store.Update(ctx, func(st *state, j jobs) error {
		if unresolved != nil {
			*unresolved = nil
		}
		in := in
		incoming := in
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
			if in.Conclusion == "" {
				in.Conclusion = old.Conclusion
			}
		} else {
			in.Events = nil
			in.Execution = initialExecution(in.Labels)
		}
		conflict := mergeRunnerIdentity(&in, incoming, old)
		for _, fact := range facts {
			if fact.Kind == "finished" {
				fact.Detail = in.Conclusion
			}
			in.Events = mergeStage(in.Events, fact)
		}
		if !conflict && in.RunnerIdentityObserved && rank(in.Status) >= 2 {
			var matching *worker
			for _, wr := range st.Workers {
				if runnerMatches(in, wr.RunnerID, wr.RunnerName) {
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
				} else if unresolved != nil && (source == "github API" || source == discoverySource) &&
					incoming.RunnerID == in.RunnerID && incoming.RunnerName == in.RunnerName {
					var archived *worker
					if err == nil {
						archived = &wr
					}
					*unresolved = s.unresolvedRegistration(st, in, archived)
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
		if source == "github webhook" {
			st.requestDispatch()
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
	if !runnerMatches(*job, wr.RunnerID, wr.RunnerName) {
		return false
	}
	wr.Assigned = job.ID
	job.InstanceID = wr.InstanceID
	job.Generation = wr.Generation
	for _, e := range wr.Events {
		job.Events = addEvent(job.Events, e.Kind, e.At, e.Source, e.Detail)
	}
	return true
}

// Only an actual GitHub observation containing both fields establishes the
// runner identity. Partial observations can retain established facts but may
// never assemble a new identity from independently missing fields.
func mergeRunnerIdentity(out *contract.Job, incoming, old contract.Job) bool {
	hasPair := incoming.RunnerID > 0 && incoming.RunnerName != ""
	oldPair := old.RunnerIdentityObserved && old.RunnerID > 0 && old.RunnerName != ""
	conflict := (incoming.RunnerID > 0 && old.RunnerID > 0 && incoming.RunnerID != old.RunnerID) ||
		(incoming.RunnerName != "" && old.RunnerName != "" && incoming.RunnerName != old.RunnerName)
	if oldPair {
		out.RunnerID, out.RunnerName = old.RunnerID, old.RunnerName
		out.RunnerIdentityObserved = true
		out.RunnerIdentityConflict = old.RunnerIdentityConflict
		if conflict && rank(incoming.Status) >= rank(old.Status) {
			out.RunnerIdentityConflict = true
		}
		if hasPair && !conflict {
			out.RunnerIdentityConflict = false
		}
		return conflict || out.RunnerIdentityConflict
	}
	out.RunnerIdentityObserved = hasPair
	out.RunnerIdentityConflict = false
	if hasPair {
		out.RunnerID, out.RunnerName = incoming.RunnerID, incoming.RunnerName
		if conflict {
			out.InstanceID, out.Generation = "", 0
		}
		return false
	}
	if conflict {
		out.InstanceID, out.Generation = "", 0
		return true
	}
	if out.RunnerID == 0 {
		out.RunnerID = old.RunnerID
	}
	if out.RunnerName == "" {
		out.RunnerName = old.RunnerName
	}
	return false
}

func runnerMatches(job contract.Job, runnerID int64, runnerName string) bool {
	return job.RunnerIdentityObserved && !job.RunnerIdentityConflict && runnerID > 0 && runnerName != "" &&
		job.RunnerID == runnerID && job.RunnerName == runnerName
}

func workerOwnsJob(w *worker, job contract.Job) bool {
	return w.Assigned == job.ID && job.InstanceID == w.InstanceID && job.Generation == w.Generation &&
		runnerMatches(job, w.RunnerID, w.RunnerName)
}
