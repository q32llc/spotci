package platform

import (
	"context"
	"errors"
	"testing"
)

type dispatchFunc func(context.Context) error

func (d dispatchFunc) Dispatch(ctx context.Context) error { return d(ctx) }

func TestDispatchOutboxPreservesNewerAndFailedWakeups(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	request := func() error {
		return store.Update(ctx, func(st *state, _ jobs) error { st.requestDispatch(); return nil })
	}
	if err := request(); err != nil {
		t.Fatal(err)
	}
	unavailable := errors.New("queue unavailable")
	s := &Server{store: store, dispatcher: dispatchFunc(func(context.Context) error { return unavailable })}
	if err := s.dispatchPending(ctx); !errors.Is(err, unavailable) {
		t.Fatal(err)
	}
	view, err := store.ReadPool(ctx)
	if err != nil || view.DispatchedRevision != 0 || view.DispatchRevision != 1 {
		t.Fatalf("lost pending wakeup: %+v %v", view, err)
	}
	// A webhook arrives during successful queue submission. Acknowledging that
	// submission must preserve the subsequent wakeup.
	s.dispatcher = dispatchFunc(func(context.Context) error { return request() })
	if err := s.dispatchPending(ctx); err != nil {
		t.Fatal(err)
	}
	view, err = store.ReadPool(ctx)
	if err != nil || view.DispatchedRevision != 1 || view.DispatchRevision != 2 {
		t.Fatalf("newer wakeup lost: %+v %v", view, err)
	}
	calls := 0
	s.dispatcher = dispatchFunc(func(context.Context) error { calls++; return nil })
	if err := s.dispatchPending(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.dispatchPending(ctx); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("acknowledged wakeup submitted %d times", calls)
	}
}
