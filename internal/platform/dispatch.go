package platform

import "context"

// requestDispatch is written inside the same transaction as a demand change.
// Reconciliation wakes are idempotent; an ambiguous enqueue or failed
// acknowledgement may yield a duplicate, but may never lose pending demand.
func (st *state) requestDispatch() { st.DispatchRevision++ }

func (st *state) ackDispatch(revision uint64) {
	if revision > st.DispatchedRevision && revision <= st.DispatchRevision {
		st.DispatchedRevision = revision
	}
}

func (s *Server) dispatchPending(ctx context.Context) error {
	if s.dispatcher == nil {
		return nil
	}
	v, err := s.store.ReadPool(ctx)
	if err != nil {
		return err
	}
	if v.DispatchRevision <= v.DispatchedRevision {
		return nil
	}
	if err := s.dispatcher.Dispatch(ctx); err != nil {
		return err
	}
	return s.store.Update(ctx, func(st *state, _ jobs) error {
		st.ackDispatch(v.DispatchRevision)
		return nil
	})
}
