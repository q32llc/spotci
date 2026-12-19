package platform

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/q32llc/spotci/internal/contract"
	records "github.com/q32llc/spotci/internal/state"
)

func TestRecordStoreAtomicClaimAndIndex(t *testing.T) {
	ctx := context.Background()
	backend := records.NewMemory()
	first := NewRecordStore(backend)
	second := NewRecordStore(backend)
	job := contract.Job{ID: 123, Repository: "example/repo", Status: "queued"}
	if err := first.Update(ctx, func(st *state, j jobs) error {
		st.Active[job.ID] = true
		return j.Put(job)
	}); err != nil {
		t.Fatal(err)
	}
	// Both controllers contend for the same job and operation key.
	var wg sync.WaitGroup
	wins := make(chan bool, 2)
	for _, store := range []*RecordStore{first, second} {
		wg.Add(1)
		go func(store *RecordStore) {
			defer wg.Done()
			won := false
			err := store.Update(ctx, func(st *state, j jobs) error {
				var claimed bool
				err := j.GetMeta("test", "claim", &claimed)
				if err == nil {
					return nil
				}
				if !errors.Is(err, ErrNotFound) {
					return err
				}
				won = true
				if err := j.PutMeta("test", "claim", true); err != nil {
					return err
				}
				current, err := j.Get(job.ID)
				if err != nil {
					return err
				}
				current.Status = "in_progress"
				return j.Put(current)
			})
			if err != nil {
				t.Errorf("claim: %v", err)
			}
			wins <- won
		}(store)
	}
	wg.Wait()
	close(wins)
	n := 0
	for won := range wins {
		if won {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("claims won %d", n)
	}
	old, err := first.ListJobs(ctx, jobFilter{status: "queued"}, 10, 0)
	if err != nil || len(old) != 0 {
		t.Fatalf("old index: %v %v", old, err)
	}
	current, err := second.ListJobs(ctx, jobFilter{status: "in_progress"}, 10, 0)
	if err != nil || len(current) != 1 || current[0].ID != job.ID {
		t.Fatalf("new index: %v %v", current, err)
	}
	rollback := errors.New("rollback")
	if err := first.Update(ctx, func(st *state, j jobs) error {
		delete(st.Active, job.ID)
		if err := j.DeleteMeta("test", "claim"); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	pool, err := second.ReadPool(ctx)
	if err != nil || len(pool.Active) != 1 {
		t.Fatalf("pool rollback: %v %v", pool, err)
	}
	var claimed bool
	if err := second.GetMeta(ctx, "test", "claim", &claimed); err != nil || !claimed {
		t.Fatalf("claim rollback: %v", err)
	}
}
