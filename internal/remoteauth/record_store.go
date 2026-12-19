package remoteauth

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/q32llc/spotci/internal/state"
)

// RecordStore persists OAuth grants in a provider-neutral transactional backend.
// The caller supplies a dedicated authorization partition.
type RecordStore struct{ backend state.Backend }

func NewRecordStore(backend state.Backend) *RecordStore { return &RecordStore{backend: backend} }

func (s *RecordStore) Update(ctx context.Context, fn func(Transaction) error) error {
	return s.backend.Update(ctx, func(tx state.Transaction) error { return fn(recordTransaction{tx}) })
}

type recordTransaction struct{ tx state.Transaction }

func (t recordTransaction) Get(key string) (Record, error) {
	var result Record
	data, err := t.tx.Get(state.Key{Kind: "oauth", Name: hash(key)})
	if errors.Is(err, state.ErrNotFound) {
		return result, ErrMissing
	}
	if err != nil {
		return result, err
	}
	err = json.Unmarshal(data, &result)
	return result, err
}
func (t recordTransaction) Put(key string, r Record) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return t.tx.Put(state.Key{Kind: "oauth", Name: hash(key)}, data)
}
func (t recordTransaction) Delete(key string) error {
	return t.tx.Delete(state.Key{Kind: "oauth", Name: hash(key)})
}
