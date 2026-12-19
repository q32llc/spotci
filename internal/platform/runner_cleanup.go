package platform

import (
	"context"
	"errors"
	"strings"
)

func (s *Server) workerReference(w *worker) RunnerReference {
	group := s.cfg.RunnerGroupID
	// Historical slot registrations were archived in worker history.
	if strings.HasPrefix(w.RunnerName, "spotci-slot-") {
		group = s.cfg.Containers.RunnerGroupID
	}
	return w.runnerReference(group)
}

// Resolve any ambiguous registration to its immutable numeric ID and commit
// that identity before sending DELETE. A busy runner or lost DELETE response
// can then be retried without resolving a possibly reused name again.
func (s *Server) removeWorkerRegistration(ctx context.Context, w *worker) error {
	ref := s.workerReference(w)
	if ref.ID == 0 && ref.Name != "" {
		id, err := s.github.FindRunner(ctx, ref)
		if err != nil || id == 0 {
			return err
		}
		err = s.persistWorkerRunnerID(ctx, w, ref, id, false)
		if err != nil {
			return err
		}
		ref.ID = id
	}
	return s.github.Remove(ctx, ref)
}

func (s *Server) removeContainerRegistration(ctx context.Context, registration containerRegistration) error {
	ref := registration.runnerReference(s.cfg.Containers.RunnerGroupID)
	if ref.ID == 0 && ref.Name != "" {
		id, err := s.github.FindRunner(ctx, ref)
		if err != nil || id == 0 {
			return err
		}
		err = s.persistContainerRunnerID(ctx, registration, ref, id)
		if err != nil {
			return err
		}
		ref.ID = id
	}
	return s.github.Remove(ctx, ref)
}

func (s *Server) persistWorkerRunnerID(ctx context.Context, w *worker, ref RunnerReference, id int64, historical bool) error {
	return s.store.Update(ctx, func(st *state, j jobs) error {
		current := st.Workers[w.InstanceID]
		if historical {
			archived, err := j.GetWorker(ref.Name)
			if err != nil {
				return err
			}
			current = &archived
		}
		if current == nil || current.InstanceID != w.InstanceID || current.Generation != w.Generation || current.Name != w.Name ||
			current.RunnerName != ref.Name || (current.RunnerID != 0 && current.RunnerID != id) ||
			s.workerReference(current).GroupID != ref.GroupID {
			return errors.New("worker registration identity changed")
		}
		current.RunnerID, current.RunnerGroupID = id, ref.GroupID
		if historical {
			return j.PutWorker(*current)
		}
		return nil
	})
}

func (s *Server) persistContainerRunnerID(ctx context.Context, registration containerRegistration, ref RunnerReference, id int64) error {
	return s.store.Update(ctx, func(st *state, _ jobs) error {
		key := registration.Identity.Key()
		current, ok := st.ContainerRegistrations[key]
		if !ok || current.Identity != registration.Identity || current.RunnerName != ref.Name ||
			(current.RunnerID != 0 && current.RunnerID != id) ||
			current.runnerReference(s.cfg.Containers.RunnerGroupID).GroupID != ref.GroupID {
			return errors.New("container registration identity changed")
		}
		current.RunnerID, current.RunnerGroupID = id, ref.GroupID
		st.ContainerRegistrations[key] = current
		return nil
	})
}
