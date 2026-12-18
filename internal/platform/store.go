package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"cloud.google.com/go/datastore"
	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/executor"
	"github.com/q32llc/spotci/internal/placement"
	"github.com/q32llc/spotci/internal/sizing"
)

var ErrNotFound = errors.New("job not found")
var errBusy = errors.New("pool operation in progress")

type worker struct {
	InstanceID          string
	Name                string
	Generation          int64
	RunnerName          string
	RunnerID            int64
	Candidate           int64
	Assigned            int64
	Phase               string
	DrainOperation      string
	AbsentAt            time.Time
	AbsentWhileRunning  bool
	Seen                time.Time
	Events              []contract.Event
	Size                string
	PoolName            string
	Location            string
	PlacementGeneration uint64
	RequestedAt         time.Time
	CompletedSeen       time.Time
	RetiredAt           time.Time
	Metrics             *contract.WorkerMetrics
	ExitSeen            bool
	WarmReservation     string
	WarmWorkloadKey     string
	WarmExpiresAt       time.Time
}

type poolPolicy struct {
	Version        int64
	Limit          int
	ScaleExpiresAt time.Time
	ScaleOperation string
	Paused         bool
}

type recoveryCandidate struct {
	Project      string
	WorkerID     string
	JobID        int64
	RunID        int64
	Attempt      int
	DetectedAt   time.Time
	RetryAttempt int
	RerunJobIDs  []int64
	Attribution  *contract.RecoveryAttribution
	Status       string
}

type state struct {
	ContainerAbsentAssigned map[string]bool
	ContainerLedger         executor.Ledger
	ContainerRegistrations  map[string]containerRegistration
	ContainerAbsent         map[string]time.Time
	ContainerRequestedAt    time.Time
	ContainerHostSeen       map[string]time.Time
	Active                  map[int64]bool
	Workers                 map[string]*worker
	Requests                map[int64]time.Time
	RequestSizes            map[int64]string
	RequestPools            map[int64]string
	RegionHealth            map[string]placement.PoolHealth
	NextPlacementGeneration uint64
	WarmBudget              sizing.Budget
	WarmPending             map[string]warmAllocation
	Policy                  poolPolicy
	PendingOperations       map[string]bool
	Recoveries              map[int64]recoveryCandidate
	ObservedAt              time.Time
	Worker                  *worker
	Candidate               int64
	RequestedAt             time.Time
	Lease                   string
	LeaseUntil              time.Time
}

type jobs interface {
	Get(id int64) (contract.Job, error)
	Put(job contract.Job) error
	GetWorker(name string) (worker, error)
	PutWorker(worker) error
	GetMeta(kind, key string, dst any) error
	PutMeta(kind, key string, src any) error
	DeleteMeta(kind, key string) error
}

type Store interface {
	Update(context.Context, func(*state, jobs) error) error
	GetJob(context.Context, int64) (contract.Job, error)
	ReadPool(context.Context) (poolView, error)
	ListJobs(context.Context, jobFilter, int, int64) ([]contract.Job, error)
	ReadWorker(context.Context, string) (worker, error)
	ListWorkers(context.Context, int, string) ([]worker, error)
	GetMeta(context.Context, string, string, any) error
	ListAudit(context.Context, auditFilter, int, string) ([]contract.OperationAudit, error)
	WarmCandidates(context.Context, time.Time, time.Time, int) ([]string, error)
}

type record struct {
	Data []byte `datastore:",noindex"`
}

type Datastore struct {
	client      *datastore.Client
	pool        string
	migrationMu sync.Mutex
	migrated    bool
}

func NewDatastore(ctx context.Context, project, pool string) (*Datastore, error) {
	client, err := datastore.NewClient(ctx, project)
	if err != nil {
		return nil, err
	}
	return &Datastore{client: client, pool: pool}, nil
}

func (s *Datastore) poolKey() *datastore.Key { return datastore.NameKey("SpotCIPool", s.pool, nil) }
func (s *Datastore) jobKey(id int64) *datastore.Key {
	return datastore.NameKey("SpotCIJob", strconv.FormatInt(id, 10), s.poolKey())
}
func (s *Datastore) workerKey(name string) *datastore.Key {
	return datastore.NameKey("SpotCIWorker", name, s.poolKey())
}

type transactionJobs struct {
	store    *Datastore
	tx       *datastore.Transaction
	pending  map[int64]contract.Job
	workers  map[string]worker
	metadata map[string][]byte
}

func (j *transactionJobs) Get(id int64) (contract.Job, error) {
	if job, ok := j.pending[id]; ok {
		return job, nil
	}
	var r record
	if err := j.tx.Get(j.store.jobKey(id), &r); err != nil {
		if errors.Is(err, datastore.ErrNoSuchEntity) {
			return contract.Job{}, ErrNotFound
		}
		return contract.Job{}, err
	}
	var job contract.Job
	err := json.Unmarshal(r.Data, &job)
	return job, err
}
func (j *transactionJobs) Put(job contract.Job) error { j.pending[job.ID] = job; return nil }
func (j *transactionJobs) GetWorker(name string) (worker, error) {
	if wr, ok := j.workers[name]; ok {
		return wr, nil
	}
	var r record
	if err := j.tx.Get(j.store.workerKey(name), &r); err != nil {
		if errors.Is(err, datastore.ErrNoSuchEntity) {
			return worker{}, ErrNotFound
		}
		return worker{}, err
	}
	var wr worker
	err := json.Unmarshal(r.Data, &wr)
	return wr, err
}
func (j *transactionJobs) PutWorker(wr worker) error {
	j.workers[runnerID(&wr)] = wr
	return nil
}

func (s *Datastore) Update(ctx context.Context, fn func(*state, jobs) error) error {
	_, err := s.client.RunInTransaction(ctx, func(tx *datastore.Transaction) error {
		var r record
		st := state{Active: map[int64]bool{}}
		err := tx.Get(s.poolKey(), &r)
		if err == nil {
			if err = json.Unmarshal(r.Data, &st); err != nil {
				return err
			}
		} else if !errors.Is(err, datastore.ErrNoSuchEntity) {
			return err
		}
		if st.Active == nil {
			st.Active = map[int64]bool{}
		}
		st.normalize()
		j := &transactionJobs{store: s, tx: tx, pending: map[int64]contract.Job{}, workers: map[string]worker{}, metadata: map[string][]byte{}}
		if err = fn(&st, j); err != nil {
			return err
		}
		for id, job := range j.pending {
			if err = s.indexJob(tx, job); err != nil {
				return err
			}
			data, err := json.Marshal(job)
			if err != nil {
				return err
			}
			if _, err = tx.Put(s.jobKey(id), &record{Data: data}); err != nil {
				return err
			}
		}
		for name, wr := range j.workers {
			data, err := json.Marshal(wr)
			if err != nil {
				return err
			}
			if _, err = tx.Put(s.workerKey(name), &record{Data: data}); err != nil {
				return err
			}
		}
		for id, data := range j.metadata {
			kind, key := splitMeta(id)
			if data == nil {
				if err := tx.Delete(s.metaKey(kind, key)); err != nil {
					return err
				}
				continue
			}
			if _, err := tx.Put(s.metaKey(kind, key), &record{Data: data}); err != nil {
				return err
			}
		}
		data, err := json.Marshal(st)
		if err != nil {
			return err
		}
		_, err = tx.Put(s.poolKey(), &record{Data: data})
		return err
	})
	return err
}

func (s *Datastore) GetJob(ctx context.Context, id int64) (contract.Job, error) {
	var r record
	if err := s.client.Get(ctx, s.jobKey(id), &r); err != nil {
		if errors.Is(err, datastore.ErrNoSuchEntity) {
			return contract.Job{}, ErrNotFound
		}
		return contract.Job{}, err
	}
	var job contract.Job
	err := json.Unmarshal(r.Data, &job)
	return job, err
}

// MemoryStore executes identical state transitions for deterministic tests.
type MemoryStore struct {
	mu      sync.Mutex
	state   state
	records memoryJobs
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{state: state{Active: map[int64]bool{}}, records: memoryJobs{Jobs: map[int64]contract.Job{}, Workers: map[string]worker{}, Meta: map[string][]byte{}}}
}

type memoryJobs struct {
	Jobs    map[int64]contract.Job
	Workers map[string]worker
	Meta    map[string][]byte
}

func (j memoryJobs) Get(id int64) (contract.Job, error) {
	job, ok := j.Jobs[id]
	if !ok {
		return job, ErrNotFound
	}
	return job, nil
}
func (j memoryJobs) Put(job contract.Job) error { j.Jobs[job.ID] = job; return nil }
func (j memoryJobs) GetWorker(name string) (worker, error) {
	wr, ok := j.Workers[name]
	if !ok {
		return worker{}, ErrNotFound
	}
	return wr, nil
}
func (j memoryJobs) PutWorker(wr worker) error { j.Workers[runnerID(&wr)] = wr; return nil }
func (s *MemoryStore) Update(_ context.Context, fn func(*state, jobs) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := json.Marshal(s.state)
	if err != nil {
		return err
	}
	var st state
	if err = json.Unmarshal(data, &st); err != nil {
		return err
	}
	data, err = json.Marshal(s.records)
	if err != nil {
		return err
	}
	var j memoryJobs
	if err = json.Unmarshal(data, &j); err != nil {
		return err
	}
	st.normalize()
	if j.Meta == nil {
		j.Meta = map[string][]byte{}
	}
	if err = fn(&st, j); err != nil {
		return err
	}
	s.state = st
	s.records = j
	return nil
}
func (s *MemoryStore) GetJob(_ context.Context, id int64) (contract.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.records.Get(id)
}

func withLease(ctx context.Context, store Store, owner string, now time.Time, fn func(context.Context) error) error {
	if err := store.Update(ctx, func(st *state, _ jobs) error {
		if st.LeaseUntil.After(now) {
			return errBusy
		}
		st.Lease = owner
		st.LeaseUntil = now.Add(3 * time.Minute)
		return nil
	}); err != nil {
		return err
	}
	// External calls complete before lease expiry. Release on any outcome.
	callCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	err := fn(callCtx)
	releaseCtx, cancelRelease := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelRelease()
	releaseErr := store.Update(releaseCtx, func(st *state, _ jobs) error {
		if st.Lease == owner {
			st.Lease = ""
			st.LeaseUntil = time.Time{}
		}
		return nil
	})
	if releaseErr != nil {
		return errors.Join(err, fmt.Errorf("release pool lease: %w", releaseErr))
	}
	return err
}

// Convert C1/C2 singleton state in place without losing an active worker.
func (st *state) normalize() {
	if st.RequestPools == nil {
		st.RequestPools = map[int64]string{}
	}
	if st.RegionHealth == nil {
		st.RegionHealth = map[string]placement.PoolHealth{}
	}
	if st.Workers == nil {
		st.Workers = map[string]*worker{}
	}
	if st.Requests == nil {
		st.Requests = map[int64]time.Time{}
	}
	if st.RequestSizes == nil {
		st.RequestSizes = map[int64]string{}
	}
	if st.WarmPending == nil {
		st.WarmPending = map[string]warmAllocation{}
	}
	if st.Active == nil {
		st.Active = map[int64]bool{}
	}
	if st.PendingOperations == nil {
		st.PendingOperations = map[string]bool{}
	}
	if st.Recoveries == nil {
		st.Recoveries = map[int64]recoveryCandidate{}
	}
	if st.Policy.Version == 0 {
		st.Policy.Version = 1
	}
	if st.Worker != nil {
		st.Workers[st.Worker.InstanceID] = st.Worker
		st.Worker = nil
	} else if st.Candidate != 0 && !st.RequestedAt.IsZero() {
		st.Requests[st.Candidate] = st.RequestedAt
	}
	st.Candidate = 0
	st.RequestedAt = time.Time{}
}
