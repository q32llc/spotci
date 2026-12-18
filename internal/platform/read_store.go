package platform

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"cloud.google.com/go/datastore"
	"github.com/q32llc/spotci/internal/contract"
)

type jobFilter struct {
	repository string
	runID      int64
	attempt    int
	status     string
}

func (f jobFilter) prefix() string {
	raw, _ := json.Marshal([]any{strings.ToLower(f.repository), f.runID, f.attempt, f.status})
	return base64.RawURLEncoding.EncodeToString(raw) + "/"
}

func (f jobFilter) matches(j contract.Job) bool {
	return (f.repository == "" || strings.EqualFold(f.repository, j.Repository)) &&
		(f.runID == 0 || f.runID == j.RunID) && (f.attempt == 0 || f.attempt == j.Attempt) &&
		(f.status == "" || f.status == j.Status)
}

// Each filter combination has a key-ordered index scoped to the installation.
// These small index entities allow bounded range queries without composite
// index deployment or reading historical job payloads to find matches.
func (s *Datastore) jobIndexKeys(j contract.Job) map[string]*datastore.Key {
	keys := make(map[string]*datastore.Key, 16)
	for mask := 0; mask < 16; mask++ {
		f := jobFilter{}
		if mask&1 != 0 {
			f.repository = j.Repository
		}
		if mask&2 != 0 {
			f.runID = j.RunID
		}
		if mask&4 != 0 {
			f.attempt = j.Attempt
		}
		if mask&8 != 0 {
			f.status = j.Status
		}
		name := fmt.Sprintf("%s%020d", f.prefix(), j.ID)
		keys[name] = datastore.NameKey("SpotCIJobIndex", name, s.poolKey())
	}
	return keys
}

func (s *Datastore) indexJob(tx *datastore.Transaction, job contract.Job) error {
	keys := s.jobIndexKeys(job)
	var r record
	err := tx.Get(s.jobKey(job.ID), &r)
	if err == nil {
		var old contract.Job
		if err = json.Unmarshal(r.Data, &old); err != nil {
			return err
		}
		for name, key := range s.jobIndexKeys(old) {
			if _, ok := keys[name]; ok {
				delete(keys, name)
			} else if err := tx.Delete(key); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, datastore.ErrNoSuchEntity) {
		return err
	}
	for _, key := range keys {
		if _, err := tx.Put(key, &record{}); err != nil {
			return err
		}
	}
	return nil
}

// Legacy C1 jobs stored only a JSON blob. Backfill in bounded resumable
// batches. Index the latest records transactionally with the checkpoint.
func (s *Datastore) ensureHistoryIndex(ctx context.Context) error {
	s.migrationMu.Lock()
	defer s.migrationMu.Unlock()
	if s.migrated {
		return nil
	}
	marker := datastore.NameKey("SpotCIReadModel", "job-index-v1", s.poolKey())
	for {
		var r record
		err := s.client.Get(ctx, marker, &r)
		if err == nil && len(r.Data) == 0 {
			s.migrated = true
			return nil
		}
		if err != nil && !errors.Is(err, datastore.ErrNoSuchEntity) {
			return err
		}
		previous := string(r.Data)
		q := datastore.NewQuery("SpotCIJob").Ancestor(s.poolKey()).Order("__key__").Limit(20).KeysOnly()
		if previous != "" {
			q = q.FilterField("__key__", ">", datastore.NameKey("SpotCIJob", previous, s.poolKey()))
		}
		keys, err := s.client.GetAll(ctx, q, nil)
		if err != nil {
			return err
		}
		_, err = s.client.RunInTransaction(ctx, func(tx *datastore.Transaction) error {
			var checkpoint record
			err := tx.Get(marker, &checkpoint)
			if err != nil && !errors.Is(err, datastore.ErrNoSuchEntity) {
				return err
			}
			if (err == nil && len(checkpoint.Data) == 0) || string(checkpoint.Data) != previous {
				return nil
			}
			if len(keys) > 0 {
				rs := make([]record, len(keys))
				if err := tx.GetMulti(keys, rs); err != nil {
					return err
				}
				var indices []*datastore.Key
				for _, r := range rs {
					var job contract.Job
					if err := json.Unmarshal(r.Data, &job); err != nil {
						return err
					}
					for _, key := range s.jobIndexKeys(job) {
						indices = append(indices, key)
					}
				}
				if _, err := tx.PutMulti(indices, make([]record, len(indices))); err != nil {
					return err
				}
				checkpoint.Data = []byte(keys[len(keys)-1].Name)
			} else {
				checkpoint.Data = nil
			}
			_, err = tx.Put(marker, &checkpoint)
			return err
		})
		if err != nil {
			return err
		}
	}
}

func (s *Datastore) ListJobs(ctx context.Context, f jobFilter, limit int, before int64) ([]contract.Job, error) {
	if err := s.ensureHistoryIndex(ctx); err != nil {
		return nil, err
	}
	prefix := f.prefix()
	upper := prefix + "~"
	if before > 0 {
		upper = fmt.Sprintf("%s%020d", prefix, before)
	}
	key := func(name string) *datastore.Key { return datastore.NameKey("SpotCIJobIndex", name, s.poolKey()) }
	q := datastore.NewQuery("SpotCIJobIndex").Ancestor(s.poolKey()).
		FilterField("__key__", ">=", key(prefix)).FilterField("__key__", "<", key(upper)).
		Order("-__key__").Limit(limit).KeysOnly()
	var out []contract.Job
	_, err := s.client.RunInTransaction(ctx, func(tx *datastore.Transaction) error {
		indices, err := s.client.GetAll(ctx, q.Transaction(tx), nil)
		if err != nil {
			return err
		}
		keys := make([]*datastore.Key, len(indices))
		for i, index := range indices {
			id, err := strconv.ParseInt(strings.TrimPrefix(index.Name, prefix), 10, 64)
			if err != nil {
				return err
			}
			keys[i] = s.jobKey(id)
		}
		out = make([]contract.Job, len(keys))
		if len(keys) == 0 {
			return nil
		}
		rs := make([]record, len(keys))
		if err := tx.GetMulti(keys, rs); err != nil {
			return err
		}
		for i, r := range rs {
			if err := json.Unmarshal(r.Data, &out[i]); err != nil {
				return err
			}
		}
		return nil
	}, datastore.ReadOnly)
	return out, err
}

func (s *Datastore) ReadPool(ctx context.Context) (poolView, error) {
	var v poolView
	_, err := s.client.RunInTransaction(ctx, func(tx *datastore.Transaction) error {
		var r record
		if err := tx.Get(s.poolKey(), &r); err != nil {
			if errors.Is(err, datastore.ErrNoSuchEntity) {
				v = poolView{}
				return nil
			}
			return err
		}
		var st state
		if err := json.Unmarshal(r.Data, &st); err != nil {
			return err
		}
		v = poolView{Worker: st.Worker, Candidate: st.Candidate, RequestedAt: st.RequestedAt, ObservedAt: st.ObservedAt}
		keys := make([]*datastore.Key, 0, len(st.Active))
		for id := range st.Active {
			keys = append(keys, s.jobKey(id))
		}
		rs := make([]record, len(keys))
		if len(keys) > 0 {
			if err := tx.GetMulti(keys, rs); err != nil {
				return err
			}
		}
		for _, r := range rs {
			var job contract.Job
			if err := json.Unmarshal(r.Data, &job); err != nil {
				return err
			}
			v.Active = append(v.Active, job)
		}
		return nil
	}, datastore.ReadOnly)
	return v, err
}

func (s *Datastore) ReadWorker(ctx context.Context, id string) (worker, error) {
	var r record
	if err := s.client.Get(ctx, s.workerKey(id), &r); err != nil {
		if errors.Is(err, datastore.ErrNoSuchEntity) {
			return worker{}, ErrNotFound
		}
		return worker{}, err
	}
	var w worker
	err := json.Unmarshal(r.Data, &w)
	return w, err
}

func (s *MemoryStore) ReadPool(_ context.Context) (poolView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := poolView{Worker: s.state.Worker, Candidate: s.state.Candidate, RequestedAt: s.state.RequestedAt, ObservedAt: s.state.ObservedAt}
	for id := range s.state.Active {
		job, err := s.records.Get(id)
		if err != nil {
			return v, err
		}
		v.Active = append(v.Active, job)
	}
	return v, nil
}
func (s *MemoryStore) ListJobs(_ context.Context, f jobFilter, limit int, before int64) ([]contract.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]contract.Job, 0)
	for _, job := range s.records.Jobs {
		if (before == 0 || job.ID < before) && f.matches(job) {
			out = append(out, job)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (s *MemoryStore) ReadWorker(_ context.Context, id string) (worker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.records.GetWorker(id)
}

func (s *Datastore) ListWorkers(ctx context.Context, limit int, before string) ([]worker, error) {
	q := datastore.NewQuery("SpotCIWorker").Ancestor(s.poolKey()).Order("-__key__").Limit(limit)
	if before != "" {
		q = q.FilterField("__key__", "<", s.workerKey(before))
	}
	var rs []record
	_, err := s.client.GetAll(ctx, q, &rs)
	if err != nil {
		return nil, err
	}
	out := make([]worker, len(rs))
	for i, r := range rs {
		if err := json.Unmarshal(r.Data, &out[i]); err != nil {
			return nil, err
		}
		out[i].Phase = "retired"
	}
	return out, nil
}

func (s *MemoryStore) ListWorkers(_ context.Context, limit int, before string) ([]worker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]worker, 0)
	for name, wr := range s.records.Workers {
		if before == "" || name < before {
			wr.Phase = "retired"
			out = append(out, wr)
		}
	}
	sort.Slice(out, func(i, j int) bool { return runnerID(&out[i]) > runnerID(&out[j]) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
