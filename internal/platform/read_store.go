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

	"github.com/q32llc/spotci/internal/contract"
	records "github.com/q32llc/spotci/internal/state"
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
func (s *RecordStore) jobIndexKeys(j contract.Job) map[string]records.Key {
	keys := make(map[string]records.Key, 16)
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
		keys[name] = records.Key{Kind: "SpotCIJobIndex", Name: name}
	}
	return keys
}

func (s *RecordStore) indexJob(tx records.Transaction, job contract.Job) error {
	keys := s.jobIndexKeys(job)
	data, err := tx.Get(s.jobKey(job.ID))
	if err == nil {
		var old contract.Job
		if err = json.Unmarshal(data, &old); err != nil {
			return err
		}
		for name, key := range s.jobIndexKeys(old) {
			if _, ok := keys[name]; ok {
				delete(keys, name)
			} else if err := tx.Delete(key); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, records.ErrNotFound) {
		return err
	}
	for _, key := range keys {
		if err := tx.Put(key, nil); err != nil {
			return err
		}
	}
	return nil
}

// Legacy C1 jobs stored only a JSON blob. Backfill in bounded resumable
// batches. Index the latest records transactionally with the checkpoint.
func (s *RecordStore) ensureHistoryIndex(ctx context.Context) error {
	s.migrationMu.Lock()
	defer s.migrationMu.Unlock()
	if s.migrated {
		return nil
	}
	marker := records.Key{Kind: "SpotCIReadModel", Name: "job-index-v1"}
	for {
		done := false
		err := s.backend.Update(ctx, func(tx records.Transaction) error {
			done = false
			previous, err := tx.Get(marker)
			if err == nil && len(previous) == 0 {
				done = true
				return nil
			}
			if err != nil && !errors.Is(err, records.ErrNotFound) {
				return err
			}
			rows, err := tx.Scan(records.Range{Kind: "SpotCIJob", Lower: string(previous), After: true, Limit: 4})
			if err != nil {
				return err
			}
			for _, row := range rows {
				var job contract.Job
				if err := json.Unmarshal(row.Data, &job); err != nil {
					return err
				}
				for _, key := range s.jobIndexKeys(job) {
					if err := tx.Put(key, nil); err != nil {
						return err
					}
				}
			}
			var checkpoint []byte
			if len(rows) > 0 {
				checkpoint = []byte(rows[len(rows)-1].Key.Name)
			} else {
				done = true
			}
			return tx.Put(marker, checkpoint)
		})
		if err != nil {
			return err
		}
		if done {
			s.migrated = true
			return nil
		}
	}
}
func (s *RecordStore) ListJobs(ctx context.Context, f jobFilter, limit int, before int64) ([]contract.Job, error) {
	if err := s.ensureHistoryIndex(ctx); err != nil {
		return nil, err
	}
	prefix := f.prefix()
	upper := prefix + "~"
	if before > 0 {
		upper = fmt.Sprintf("%s%020d", prefix, before)
	}
	var out []contract.Job
	err := s.backend.Read(ctx, func(tx records.Reader) error {
		indices, err := tx.Scan(records.Range{Kind: "SpotCIJobIndex", Lower: prefix, Upper: upper, Descending: true, KeysOnly: true, Limit: limit})
		if err != nil {
			return err
		}
		keys := make([]records.Key, len(indices))
		for i, index := range indices {
			id, err := strconv.ParseInt(strings.TrimPrefix(index.Key.Name, prefix), 10, 64)
			if err != nil {
				return err
			}
			keys[i] = s.jobKey(id)
		}
		out = make([]contract.Job, len(keys))
		rows, err := tx.GetMany(keys)
		if err != nil {
			return err
		}
		for i, row := range rows {
			if err := json.Unmarshal(row, &out[i]); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}
func (s *RecordStore) ReadPool(ctx context.Context) (poolView, error) {
	var v poolView
	err := s.backend.Read(ctx, func(tx records.Reader) error {
		var st state
		err := decodeRecord(tx, s.poolKey(), &st)
		if errors.Is(err, ErrNotFound) {
			v = poolView{}
			return nil
		}
		if err != nil {
			return err
		}
		v = viewState(st)
		keys := make([]records.Key, 0, len(st.Active))
		for id := range st.Active {
			keys = append(keys, s.jobKey(id))
		}
		rows, err := tx.GetMany(keys)
		if err != nil {
			return err
		}
		for _, row := range rows {
			var job contract.Job
			if err := json.Unmarshal(row, &job); err != nil {
				return err
			}
			v.Active = append(v.Active, job)
		}
		return nil
	})
	return v, err
}
func (s *RecordStore) ReadWorker(ctx context.Context, id string) (worker, error) {
	var w worker
	err := s.readRecord(ctx, s.workerKey(id), &w)
	return w, err
}

func (s *MemoryStore) ReadPool(_ context.Context) (poolView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := viewState(s.state)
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

func (s *RecordStore) ListWorkers(ctx context.Context, limit int, before string) ([]worker, error) {
	var out []worker
	err := s.backend.Read(ctx, func(tx records.Reader) error {
		rows, err := tx.Scan(records.Range{Kind: "SpotCIWorker", Upper: before, Descending: true, Limit: limit})
		if err != nil {
			return err
		}
		out = make([]worker, len(rows))
		for i, row := range rows {
			if err := json.Unmarshal(row.Data, &out[i]); err != nil {
				return err
			}
			out[i].Phase = "retired"
		}
		return nil
	})
	return out, err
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
