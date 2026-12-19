package platform

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/q32llc/spotci/internal/contract"
	records "github.com/q32llc/spotci/internal/state"
)

const (
	operationKind      = "SpotCIOperation"
	auditKind          = "SpotCIAudit"
	auditOperationKind = "SpotCIAuditByOperation"
	idempotencyKind    = "SpotCICommitKey"
	cancelledRunKind   = "SpotCICancelledRun"
	retryKind          = "SpotCIRetryRun"
)

func metaID(kind, key string) string       { return kind + "/" + key }
func splitMeta(id string) (string, string) { kind, key, _ := strings.Cut(id, "/"); return kind, key }
func (s *RecordStore) metaKey(kind, key string) records.Key {
	return records.Key{Kind: kind, Name: key}
}
func (j *transactionJobs) GetMeta(kind, key string, dst any) error {
	if data, ok := j.metadata[metaID(kind, key)]; ok {
		if data == nil {
			return ErrNotFound
		}
		return json.Unmarshal(data, dst)
	}
	return decodeRecord(j.tx, j.store.metaKey(kind, key), dst)
}
func (j *transactionJobs) PutMeta(kind, key string, src any) error {
	data, err := json.Marshal(src)
	if err == nil {
		j.metadata[metaID(kind, key)] = data
	}
	return err
}
func (s *RecordStore) GetMeta(ctx context.Context, kind, key string, dst any) error {
	return s.readRecord(ctx, s.metaKey(kind, key), dst)
}

type auditFilter struct {
	operationID string
	since       time.Time
	until       time.Time
}

func (f auditFilter) cursorPrefix() string {
	return fmt.Sprintf("audit/%x/", sha256.Sum256([]byte(f.operationID+"|"+f.since.Format(time.RFC3339Nano)+"|"+f.until.Format(time.RFC3339Nano))))
}
func (s *RecordStore) ListAudit(ctx context.Context, f auditFilter, limit int, before string) ([]contract.OperationAudit, error) {
	kind, prefix := auditKind, ""
	if f.operationID != "" {
		kind, prefix = auditOperationKind, f.operationID+"/"
	}
	lower, upper := prefix, ""
	if prefix != "" {
		upper = prefix + "~"
	}
	if !f.since.IsZero() {
		lower = prefix + fmt.Sprintf("%020d", f.since.UnixNano())
	}
	if !f.until.IsZero() {
		upper = prefix + fmt.Sprintf("%020d", f.until.UnixNano())
	}
	if before != "" && (upper == "" || prefix+before < upper) {
		upper = prefix + before
	}
	var out []contract.OperationAudit
	err := s.backend.Read(ctx, func(tx records.Reader) error {
		rows, err := tx.Scan(records.Range{Kind: kind, Lower: lower, Upper: upper, Descending: true, Limit: limit})
		if err != nil {
			return err
		}
		out = make([]contract.OperationAudit, len(rows))
		for i, row := range rows {
			if err := json.Unmarshal(row.Data, &out[i]); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}
func (j memoryJobs) GetMeta(kind, key string, dst any) error {
	data, ok := j.Meta[metaID(kind, key)]
	if !ok {
		return ErrNotFound
	}
	return json.Unmarshal(data, dst)
}
func (j memoryJobs) PutMeta(kind, key string, src any) error {
	data, err := json.Marshal(src)
	if err == nil {
		j.Meta[metaID(kind, key)] = data
	}
	return err
}
func (s *MemoryStore) GetMeta(_ context.Context, kind, key string, dst any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.records.GetMeta(kind, key, dst)
}
func (s *MemoryStore) ListAudit(_ context.Context, f auditFilter, limit int, before string) ([]contract.OperationAudit, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []contract.OperationAudit
	for id, data := range s.records.Meta {
		kind, key := splitMeta(id)
		if kind != auditKind || (before != "" && key >= before) {
			continue
		}
		var a contract.OperationAudit
		if err := json.Unmarshal(data, &a); err != nil {
			return nil, err
		}
		if f.operationID != "" && a.OperationID != f.operationID || !f.since.IsZero() && a.At.Before(f.since) || !f.until.IsZero() && !a.At.Before(f.until) {
			continue
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (j *transactionJobs) DeleteMeta(kind, key string) error {
	j.metadata[metaID(kind, key)] = nil
	return nil
}
func (j memoryJobs) DeleteMeta(kind, key string) error { delete(j.Meta, metaID(kind, key)); return nil }

func (s *RecordStore) WarmCandidates(ctx context.Context, from, until time.Time, limit int) ([]string, error) {
	var out []string
	err := s.backend.Read(ctx, func(tx records.Reader) error {
		rows, err := tx.Scan(records.Range{Kind: warmCandidateKind, Lower: fmt.Sprintf("%020d", from.UnixNano()), Upper: fmt.Sprintf("%020d", until.UnixNano()), Limit: limit})
		if err != nil {
			return err
		}
		out = make([]string, len(rows))
		for i, row := range rows {
			if err := json.Unmarshal(row.Data, &out[i]); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}
func (s *MemoryStore) WarmCandidates(_ context.Context, from, until time.Time, limit int) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lower, upper := fmt.Sprintf("%020d", from.UnixNano()), fmt.Sprintf("%020d", until.UnixNano())
	var keys []string
	for id := range s.records.Meta {
		kind, key := splitMeta(id)
		if kind == warmCandidateKind && key >= lower && key < upper {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	if len(keys) > limit {
		keys = keys[:limit]
	}
	out := make([]string, len(keys))
	for i, key := range keys {
		if err := s.records.GetMeta(warmCandidateKind, key, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}
