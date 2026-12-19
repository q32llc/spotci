// Package state implements the shared record backend using Datastore.
package state

import (
	"context"
	"errors"

	"cloud.google.com/go/datastore"
	records "github.com/q32llc/spotci/internal/state"
)

type entity struct {
	Data []byte `datastore:",noindex"`
}

type Backend struct {
	client *datastore.Client
	pool   *datastore.Key
}

func New(ctx context.Context, project, pool string) (*Backend, error) {
	client, err := datastore.NewClient(ctx, project)
	if err != nil {
		return nil, err
	}
	return &Backend{client: client, pool: datastore.NameKey("SpotCIPool", pool, nil)}, nil
}

func (b *Backend) key(key records.Key) *datastore.Key {
	if key.Kind == "SpotCIPool" {
		return b.pool
	}
	return datastore.NameKey(key.Kind, key.Name, b.pool)
}

type transaction struct {
	backend *Backend
	tx      *datastore.Transaction
	ctx     context.Context
}

func (b *Backend) Read(ctx context.Context, fn func(records.Reader) error) error {
	_, err := b.client.RunInTransaction(ctx, func(tx *datastore.Transaction) error {
		return fn(&transaction{backend: b, tx: tx, ctx: ctx})
	}, datastore.ReadOnly)
	return err
}

func (b *Backend) Update(ctx context.Context, fn func(records.Transaction) error) error {
	_, err := b.client.RunInTransaction(ctx, func(tx *datastore.Transaction) error {
		return fn(&transaction{backend: b, tx: tx, ctx: ctx})
	})
	return err
}

func (t *transaction) Get(k records.Key) ([]byte, error) {
	var r entity
	err := t.tx.Get(t.backend.key(k), &r)
	if errors.Is(err, datastore.ErrNoSuchEntity) {
		return nil, records.ErrNotFound
	}
	return r.Data, err
}
func (t *transaction) GetMany(keys []records.Key) ([][]byte, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	native := make([]*datastore.Key, len(keys))
	for i, k := range keys {
		native[i] = t.backend.key(k)
	}
	rs := make([]entity, len(keys))
	if err := t.tx.GetMulti(native, rs); err != nil {
		return nil, err
	}
	out := make([][]byte, len(rs))
	for i, r := range rs {
		out[i] = r.Data
	}
	return out, nil
}
func (t *transaction) Put(k records.Key, data []byte) error {
	_, err := t.tx.Put(t.backend.key(k), &entity{Data: data})
	return err
}
func (t *transaction) Delete(k records.Key) error {
	return t.tx.Delete(t.backend.key(k))
}
func (t *transaction) Scan(r records.Range) ([]records.Record, error) {
	q := datastore.NewQuery(r.Kind).Ancestor(t.backend.pool).Limit(r.Limit).Transaction(t.tx)
	key := func(name string) *datastore.Key { return t.backend.key(records.Key{Kind: r.Kind, Name: name}) }
	if r.Lower != "" {
		op := ">="
		if r.After {
			op = ">"
		}
		q = q.FilterField("__key__", op, key(r.Lower))
	}
	if r.Upper != "" {
		q = q.FilterField("__key__", "<", key(r.Upper))
	}
	direction := "__key__"
	if r.Descending {
		direction = "-__key__"
	}
	q = q.Order(direction)
	var rows []entity
	var keys []*datastore.Key
	var err error
	if r.KeysOnly {
		keys, err = t.backend.client.GetAll(t.ctx, q.KeysOnly(), nil)
	} else {
		keys, err = t.backend.client.GetAll(t.ctx, q, &rows)
	}
	if err != nil {
		return nil, err
	}
	out := make([]records.Record, len(keys))
	for i, k := range keys {
		out[i].Key = records.Key{Kind: k.Kind, Name: k.Name}
		if !r.KeysOnly {
			out[i].Data = rows[i].Data
		}
	}
	return out, nil
}

var _ records.Backend = (*Backend)(nil)
