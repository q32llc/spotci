package platform

import (
	"context"

	"github.com/q32llc/spotci/internal/contract"
)

type unresolvedRegistration struct {
	ref        RunnerReference
	worker     *worker
	container  *containerRegistration
	historical bool
}

// Historical or ambiguous registration intents can lack a numeric ID. Select
// a unique local intent by name, then verify its exact numeric ID through the
// intended runner group outside the state transaction.
func (s *Server) unresolvedRegistration(st *state, job contract.Job, archived *worker) *unresolvedRegistration {
	var candidate *unresolvedRegistration
	add := func(next unresolvedRegistration) bool {
		if candidate != nil {
			return false
		}
		candidate = &next
		return true
	}
	for _, w := range st.Workers {
		if w.RunnerID == 0 && w.RunnerName == job.RunnerName {
			copy := *w
			if !add(unresolvedRegistration{ref: s.workerReference(w), worker: &copy}) {
				return nil
			}
		}
	}
	for _, registration := range st.ContainerRegistrations {
		if registration.RunnerID == 0 && registration.RunnerName == job.RunnerName {
			copy := registration
			if !add(unresolvedRegistration{ref: registration.runnerReference(s.cfg.Containers.RunnerGroupID), container: &copy}) {
				return nil
			}
		}
	}
	if archived != nil && archived.RunnerID == 0 && archived.RunnerName == job.RunnerName {
		if !add(unresolvedRegistration{ref: s.workerReference(archived), worker: archived, historical: true}) {
			return nil
		}
	}
	return candidate
}

func (s *Server) resolveObservedRunner(ctx context.Context, registration unresolvedRegistration, observedID int64) (bool, error) {
	id, err := s.github.FindRunner(ctx, registration.ref)
	if err != nil || id <= 0 || id != observedID {
		return false, err
	}
	if registration.worker != nil {
		err = s.persistWorkerRunnerID(ctx, registration.worker, registration.ref, id, registration.historical)
	} else {
		err = s.persistContainerRunnerID(ctx, *registration.container, registration.ref, id)
	}
	return err == nil, err
}
