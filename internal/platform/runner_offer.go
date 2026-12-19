package platform

import (
	"context"
	"log/slog"
	"time"
)

const (
	surplusOfferGrace = 2 * time.Minute
	maximumOfferAge   = 30 * time.Minute
)

// An issued JIT registration is an offer until GitHub assigns a job. A
// heartbeat proves that the VM is alive, but must not renew that offer.
func unassignedOffer(w *worker) bool {
	return w.Phase == "registered" && w.Assigned == 0 && w.RunnerID > 0
}

func offerRegisteredAt(w *worker) time.Time {
	for i := len(w.Events) - 1; i >= 0; i-- {
		if w.Events[i].Kind == "registered" {
			return w.Events[i].At
		}
	}
	// Older persisted workers may lack their registration event. Use their
	// durable request timestamp when available, otherwise their last observation.
	if !w.RequestedAt.IsZero() {
		return w.RequestedAt
	}
	return w.Seen
}

func expiredOffer(v poolView, w *worker, now time.Time) bool {
	if !unassignedOffer(w) {
		return false
	}
	age := now.Sub(offerRegisteredAt(w))
	return v.Policy.Paused || w.DrainOperation != "" ||
		age >= maximumOfferAge || (age >= surplusOfferGrace && !v.hasDemand(w.Candidate))
}

// Withdraw the exact GitHub registration before requesting VM retirement.
// GitHub refuses deletion of a busy runner, including a newly assigned job
// whose webhook has not reached us yet. Keep the capacity reserved and retry
// on a later pass while that outcome is uncertain.
func (s *Server) withdrawOffer(ctx context.Context, offer *worker, now time.Time) (bool, error) {
	if err := s.removeWorkerRegistration(ctx, offer); err != nil {
		slog.Warn("Unassigned runner withdrawal deferred", "runner", offer.RunnerID, "error", err)
		return false, nil
	}
	retired := false
	err := s.store.Update(ctx, func(st *state, j jobs) error {
		retired = false
		w := st.Workers[offer.InstanceID]
		if w == nil || w.Generation != offer.Generation || w.RunnerID != offer.RunnerID ||
			w.RunnerName != offer.RunnerName || !unassignedOffer(w) {
			return nil
		}
		w.Phase = "retire"
		st.requestDispatch()
		retired = true
		return recordWorkerEvent(w, j, "retirement_requested", now, "controller", "Unassigned runner registration withdrawn")
	})
	return retired, err
}
