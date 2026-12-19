package platform

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

func TestVMRunnerAssociationRequiresNumericAndName(t *testing.T) {
	ctx := context.Background()
	s, p, g, _, _ := operationFixture()
	observe(t, s, g, 1, 10, 1, "queued", "", "")
	reconcileOK(t, s)
	runner := bootWorker(t, s, p, "11")
	job := g.jobs[1]
	job.Status, job.RunnerName = "in_progress", runner
	report := func(id int64) contract.Job {
		t.Helper()
		job.RunnerID = id
		if err := s.observeJob(ctx, job, s.now(), "github webhook"); err != nil {
			t.Fatal(err)
		}
		stored, err := s.store.GetJob(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}
	if got := report(0); got.InstanceID != "" || got.RunnerIdentityObserved {
		t.Fatalf("name-only observation claimed worker: %+v", got)
	}
	if got := report(999); got.InstanceID != "" {
		t.Fatalf("stale numeric ID claimed current worker: %+v", got)
	}
	// A separate job with the exact numeric runner identity may still use
	// this registration. The stale job did not assign or retire it.
	job.ID, job.RunID = 2, 20
	got := report(7)
	if !got.RunnerIdentityObserved || got.InstanceID != "11" || got.Generation != 1 {
		t.Fatalf("exact runner observation did not bind worker: %+v", got)
	}
	job.Status, job.Conclusion = "completed", "failure"
	got = report(999)
	if !got.RunnerIdentityConflict || got.RunnerID != 7 || got.Status != "completed" || got.Conclusion != "failure" {
		t.Fatalf("late conflict corrupted established pair or terminal facts: %+v", got)
	}
	st, err := s.snapshot(ctx)
	if err != nil || st.Workers["11"].Phase == "retire" || workerOwnsJob(st.Workers["11"], got) {
		t.Fatalf("conflicting completion retired or owned worker: %+v %v", st.Workers["11"], err)
	}
	got = report(7)
	if got.RunnerIdentityConflict || !got.RunnerIdentityObserved {
		t.Fatalf("authoritative match did not restore identity: %+v", got)
	}
}

func TestLegacyRunningWorkerLossRequiresAuthoritativeIdentity(t *testing.T) {
	for _, exact := range []bool{true, false} {
		name := "missing"
		if exact {
			name = "exact"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s, p, g, _, now := operationFixture()
			observe(t, s, g, 1, 10, 1, "queued", "", "")
			reconcileOK(t, s)
			runner := bootWorker(t, s, p, "11")
			observe(t, s, g, 1, 10, 1, "in_progress", "", runner)
			if err := s.store.Update(ctx, func(_ *state, j jobs) error {
				job, err := j.Get(1)
				if err != nil {
					return err
				}
				job.RunnerIdentityObserved = false
				return j.Put(job)
			}); err != nil {
				t.Fatal(err)
			}
			raw := g.jobs[1]
			if !exact {
				raw.RunnerID = 0
				g.jobs[1] = raw
			}
			g.runs[10] = runObservation{ID: 10, Attempt: 1, Status: "in_progress"}
			p.obs = Observation{}
			reconcileOK(t, s)
			if len(g.reruns) != 0 {
				t.Fatal("first absence dispatched recovery")
			}
			*now = now.Add(31 * time.Second)
			raw.Status, raw.Conclusion = "completed", "failure"
			g.jobs[1] = raw
			if err := s.observeJob(ctx, raw, *now, "github API"); err != nil {
				t.Fatal(err)
			}
			g.runs[10] = runObservation{ID: 10, Attempt: 1, Status: "completed", Conclusion: "failure"}
			reconcileOK(t, s)
			reconcileOK(t, s)
			if exact && len(g.reruns) != 1 || !exact && len(g.reruns) != 0 {
				t.Fatalf("unexpected recovery calls for exact=%t: %v", exact, g.reruns)
			}
			if !exact {
				job, err := s.store.GetJob(ctx, 1)
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, e := range job.Events {
					found = found || e.Kind == "loss_identity_unconfirmed"
				}
				if !found {
					t.Fatalf("missing unconfirmed loss diagnostic: %+v", job.Events)
				}
			}
		})
	}
}

func TestAbsentContainerHostRecoveryRequiresExactRunner(t *testing.T) {
	for _, wrongID := range []int64{0, 999} {
		t.Run(fmt.Sprintf("neighbor-runner-%d", wrongID), func(t *testing.T) {
			ctx := context.Background()
			s, provider, github, route := containerFixture(t)
			now := s.now()
			s.now = func() time.Time { return now }
			for i := int64(1); i <= 2; i++ {
				job := contract.Job{ID: i, InstallationID: s.cfg.InstallationID, Repository: s.cfg.Repository, RunID: 100 + i, Attempt: 1, Name: "unit", SHA: route.Approval.Variant, Status: "queued"}
				job.Labels = []string{"self-hosted", routeLabel(route, job)}
				if err := s.observeJob(ctx, job, now, "github webhook"); err != nil {
					t.Fatal(err)
				}
				github.jobs[i] = job
			}
			if err := s.resolveExecutionChoices(ctx); err != nil {
				t.Fatal(err)
			}
			if err := s.reconcileContainerHost(ctx); err != nil {
				t.Fatal(err)
			}
			provider.obs.Instances = []Instance{{ID: "11", Name: "vm-11", Action: "NONE"}}
			host, ok := s.containerHost(ctx, "11", "vm-11")
			if !ok {
				t.Fatal("managed host identity rejected")
			}
			known := []contract.ContainerIdentity{}
			for i := int64(1); i <= 2; i++ {
				result, err := s.containerEvent(ctx, host, contract.ContainerEvent{Kind: "poll", KnownSlots: known})
				if err != nil || result.Action != "run" {
					t.Fatalf("could not claim slot %d: %+v %v", i, result, err)
				}
				identity := result.Assignment.Identity
				known = append(known, identity)
				runtime := fmt.Sprintf("runtime-%d", i)
				if _, err := s.containerEvent(ctx, host, contract.ContainerEvent{Kind: "started", Identity: &identity, RuntimeID: runtime}); err != nil {
					t.Fatal(err)
				}
				job := github.jobs[i]
				job.Status, job.RunnerName = "in_progress", result.RunnerName
				job.RunnerID = 101
				if i == 2 {
					job.RunnerID = wrongID
				}
				if err := s.observeJob(ctx, job, now, "github webhook"); err != nil {
					t.Fatal(err)
				}
				stored, err := s.store.GetJob(ctx, i)
				if err != nil || (i == 1 && stored.InstanceID != "11") || (i == 2 && stored.InstanceID != "") {
					t.Fatalf("incorrect slot identity: %+v %v", stored, err)
				}
			}
			observe := func(obs Observation) {
				t.Helper()
				if err := s.recoverAbsentContainerHosts(ctx, obs); err != nil {
					t.Fatal(err)
				}
			}
			observe(Observation{})
			now = now.Add(time.Minute)
			observe(Observation{})
			if len(github.removedReferences) != 0 {
				t.Fatal("transient absence retired registrations")
			}
			observe(provider.obs)
			now = now.Add(2 * time.Minute)
			observe(Observation{})
			if len(github.removedReferences) != 0 {
				t.Fatal("reappearance did not reset absence timer")
			}
			now = now.Add(2 * time.Minute)
			observe(Observation{})
			if len(github.removedReferences) != 2 {
				t.Fatalf("lost registrations not cleaned: %+v", github.removedReferences)
			}
			deleted := map[int64]bool{}
			for _, ref := range github.removedReferences {
				if ref.GroupID != 8 {
					t.Fatalf("cleanup escaped container group: %+v", ref)
				}
				deleted[ref.ID] = true
			}
			if !deleted[101] || !deleted[102] {
				t.Fatalf("cleanup missed exact registrations: %v", deleted)
			}
			if err := s.store.Update(ctx, func(st *state, _ jobs) error {
				if len(st.ContainerRegistrations) != 0 || len(st.ContainerLedger.Slots) != 0 || len(st.Recoveries) != 1 {
					t.Fatalf("incorrect loss cleanup or recovery count: %+v %+v", st.ContainerRegistrations, st.Recoveries)
				}
				rec := st.Recoveries[1]
				if rec.RunnerID != 101 || rec.WorkerID != "11" || rec.Generation != int64(known[0].Generation) {
					t.Fatalf("incorrect recovery ownership: %+v", rec)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
