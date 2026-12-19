package platform

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/q32llc/spotci/internal/contract"
)

func TestUnassignedOfferLifetime(t *testing.T) {
	now := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	queued := contract.Job{ID: 1, Status: "queued"}
	for _, tc := range []struct {
		name     string
		age      time.Duration
		demand   bool
		assigned int64
		want     bool
	}{
		{"surplus grace", time.Minute, false, 0, false},
		{"surplus expires despite heartbeat", surplusOfferGrace, false, 0, true},
		{"needed offer", maximumOfferAge - time.Minute, true, 0, false},
		{"needed offer hard timeout", maximumOfferAge, true, 0, true},
		{"assigned worker never withdrawn", maximumOfferAge + time.Minute, false, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &worker{Phase: "registered", RunnerID: 7, Candidate: 1,
				Assigned: tc.assigned, Seen: now, Events: []contract.Event{{Kind: "registered", At: now.Add(-tc.age)}}}
			v := poolView{}
			if tc.demand {
				v.Active = []contract.Job{queued}
			}
			if got := expiredOffer(v, w, now); got != tc.want {
				t.Fatalf("expired=%v want %v", got, tc.want)
			}
		})
	}
}

func TestSurplusRegistrationWithdrawnBeforeWorkerRetirement(t *testing.T) {
	ctx := context.Background()
	s, p, g, _ := fixture()
	now := s.now()
	s.cfg.RunnerGroupID = 5
	job := contract.Job{ID: 101, RunID: 201, Repository: s.cfg.Repository, Status: "completed", Conclusion: "success"}
	other := contract.Job{ID: 102, RunID: 202, Repository: s.cfg.Repository, Status: "in_progress", RunnerName: "external-runner"}
	g.jobs[other.ID] = other
	if err := s.store.Update(ctx, func(st *state, j jobs) error {
		if err := j.Put(job); err != nil {
			return err
		}
		if err := j.Put(other); err != nil {
			return err
		}
		st.Active[other.ID] = true
		st.Workers["11"] = &worker{InstanceID: "11", Name: "vm-11", Generation: 1, RunnerName: "spotci-11-1", RunnerID: 7,
			Candidate: job.ID, Phase: "registered", Seen: now, Events: []contract.Event{{Kind: "registered", At: now.Add(-3 * time.Minute)}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p.obs = Observation{Target: 1, Instances: []Instance{{ID: "11", Name: "vm-11", Action: "NONE"}}}
	g.removeErr = errors.New("GitHub runner is busy")
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	v, err := s.snapshot(ctx)
	if err != nil || v.Workers["11"].Phase != "registered" || p.deletes != 0 {
		t.Fatalf("busy offer was retired: %+v, deletes=%d, err=%v", v.Workers["11"], p.deletes, err)
	}
	g.removeErr = nil
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	v, err = s.snapshot(ctx)
	if err != nil || v.Workers["11"].Phase != "retire" || p.deletes != 0 {
		t.Fatalf("registration not withdrawn before retirement: %+v, deletes=%d, err=%v", v.Workers["11"], p.deletes, err)
	}
	if len(g.removedReferences) != 2 || g.removedReferences[1].ID != 7 || g.removedReferences[1].GroupID != 5 {
		t.Fatalf("withdrawal was not scoped to exact registration: %+v", g.removedReferences)
	}
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if p.deletes != 1 {
		t.Fatalf("withdrawn worker did not retire: deletes=%d", p.deletes)
	}
}

type offerAssignmentRace struct {
	*fakeGitHub
	assign func() error
}

func (g *offerAssignmentRace) Remove(ctx context.Context, ref RunnerReference) error {
	if err := g.fakeGitHub.Remove(ctx, ref); err != nil {
		return err
	}
	return g.assign()
}

func TestOfferWithdrawalPreservesConcurrentAssignment(t *testing.T) {
	ctx := context.Background()
	s, _, g, _ := fixture()
	now := s.now()
	offer := &worker{InstanceID: "11", Name: "vm-11", Generation: 1, RunnerID: 7,
		RunnerName: "spotci-11-1", Phase: "registered", Seen: now}
	if err := s.store.Update(ctx, func(st *state, _ jobs) error {
		copy := *offer
		st.Workers[offer.InstanceID] = &copy
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.github = &offerAssignmentRace{fakeGitHub: g, assign: func() error {
		return s.store.Update(ctx, func(st *state, _ jobs) error {
			st.Workers[offer.InstanceID].Assigned = 42
			return nil
		})
	}}
	withdrawn, err := s.withdrawOffer(ctx, offer, now)
	if err != nil || withdrawn {
		t.Fatalf("withdrawal superseded a concurrent assignment: withdrawn=%v err=%v", withdrawn, err)
	}
	v, err := s.snapshot(ctx)
	if err != nil || v.Workers[offer.InstanceID].Assigned != 42 || v.Workers[offer.InstanceID].Phase != "registered" {
		t.Fatalf("concurrent assignment was lost: %+v err=%v", v.Workers[offer.InstanceID], err)
	}
}
