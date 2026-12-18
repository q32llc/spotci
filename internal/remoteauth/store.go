package remoteauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"cloud.google.com/go/datastore"
)

var errMissing = errors.New("authorization record not found")

// Records live in the authorization database. Bearer secrets are used only
// through their hashed keys; a grant's revocation invalidates its token family.
type record struct {
	Kind, ClientID, ClientName, Redirect, Challenge, State, Resource, Scope string
	Redirects                                                               []string
	BrowserHash, GoogleVerifier, GoogleNonce                                string
	Email, Subject, Family                                                  string
	Expires                                                                 time.Time
	Used, Revoked                                                           bool
}

type transaction interface {
	Get(string) (record, error)
	Put(string, record) error
	Delete(string) error
}

type Store interface {
	Update(context.Context, func(transaction) error) error
}

type Datastore struct{ client *datastore.Client }

func NewDatastore(ctx context.Context, project, database string) (*Datastore, error) {
	client, err := datastore.NewClientWithDatabase(ctx, project, database)
	if err != nil {
		return nil, err
	}
	return &Datastore{client: client}, nil
}

func hash(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func recordKey(key string) *datastore.Key { return datastore.NameKey("SpotCIOAuth", hash(key), nil) }

type entity struct {
	Data    []byte    `datastore:",noindex"`
	Expires time.Time `datastore:",omitempty"`
}

type datastoreTxn struct {
	tx      *datastore.Transaction
	pending map[string]*record
}

func (t *datastoreTxn) Get(key string) (record, error) {
	if p, ok := t.pending[key]; ok {
		if p == nil {
			return record{}, errMissing
		}
		return *p, nil
	}
	var value entity
	if err := t.tx.Get(recordKey(key), &value); err != nil {
		if errors.Is(err, datastore.ErrNoSuchEntity) {
			return record{}, errMissing
		}
		return record{}, err
	}
	var r record
	err := json.Unmarshal(value.Data, &r)
	return r, err
}

func (t *datastoreTxn) Put(key string, r record) error {
	t.pending[key] = &r
	return nil
}

func (t *datastoreTxn) Delete(key string) error {
	t.pending[key] = nil
	return nil
}

func (s *Datastore) Update(ctx context.Context, fn func(transaction) error) error {
	_, err := s.client.RunInTransaction(ctx, func(tx *datastore.Transaction) error {
		t := &datastoreTxn{tx: tx, pending: map[string]*record{}}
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
