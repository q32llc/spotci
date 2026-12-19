package remoteauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"cloud.google.com/go/datastore"
	"github.com/q32llc/spotci/internal/remoteauth"
)

func hash(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

type Datastore struct{ client *datastore.Client }

func NewDatastore(ctx context.Context, project, database string) (*Datastore, error) {
	client, err := datastore.NewClientWithDatabase(ctx, project, database)
	if err != nil {
		return nil, err
	}
	return &Datastore{client: client}, nil
}

func recordKey(key string) *datastore.Key { return datastore.NameKey("SpotCIOAuth", hash(key), nil) }

type entity struct {
	Data    []byte    `datastore:",noindex"`
	Expires time.Time `datastore:",omitempty"`
}

type datastoreTxn struct {
	tx      *datastore.Transaction
	pending map[string]*remoteauth.Record
}

func (t *datastoreTxn) Get(key string) (remoteauth.Record, error) {
	if p, ok := t.pending[key]; ok {
		if p == nil {
			return remoteauth.Record{}, remoteauth.ErrMissing
		}
		return *p, nil
	}
	var value entity
	if err := t.tx.Get(recordKey(key), &value); err != nil {
		if errors.Is(err, datastore.ErrNoSuchEntity) {
			return remoteauth.Record{}, remoteauth.ErrMissing
		}
		return remoteauth.Record{}, err
	}
	var r remoteauth.Record
	err := json.Unmarshal(value.Data, &r)
	return r, err
}

func (t *datastoreTxn) Put(key string, r remoteauth.Record) error {
	t.pending[key] = &r
	return nil
}

func (t *datastoreTxn) Delete(key string) error {
	t.pending[key] = nil
	return nil
}

func (s *Datastore) Update(ctx context.Context, fn func(remoteauth.Transaction) error) error {
	_, err := s.client.RunInTransaction(ctx, func(tx *datastore.Transaction) error {
		t := &datastoreTxn{tx: tx, pending: map[string]*remoteauth.Record{}}
		if err := fn(t); err != nil {
			return err
		}
		for key, r := range t.pending {
			if r == nil {
				if err := tx.Delete(recordKey(key)); err != nil {
					return err
				}
				continue
			}
			data, err := json.Marshal(r)
			if err != nil {
				return err
			}
			if _, err = tx.Put(recordKey(key), &entity{Data: data, Expires: r.Expires}); err != nil {
				return err
			}
		}
		return nil
	})
	return err
}
