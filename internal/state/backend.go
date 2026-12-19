// Package state defines durable, pool-scoped record storage. Drivers preserve
// atomic read/modify/write decisions and consistent ordered index reads.
package state

import (
	"context"
	"errors"
)

var ErrNotFound = errors.New("record not found")

type Key struct {
	Kind string
	Name string
}

type Record struct {
	Key  Key
	Data []byte
}

// Range bounds compare the record name lexically. Empty bounds are unbounded.
// Lower is inclusive unless After is set; Upper is always exclusive.
type Range struct {
	Kind       string
	Lower      string
	Upper      string
	After      bool
	Descending bool
	KeysOnly   bool
	Limit      int
}

type Reader interface {
	Get(Key) ([]byte, error)
	GetMany([]Key) ([][]byte, error)
	Scan(Range) ([]Record, error)
}

type Transaction interface {
	Reader
	Put(Key, []byte) error
	Delete(Key) error
}

// Backend is scoped to an installation pool. Write callbacks may be retried
// on contention and must not perform external effects. A failed callback does
// not commit any writes. Read callbacks observe a consistent snapshot.
type Backend interface {
	Read(context.Context, func(Reader) error) error
	Update(context.Context, func(Transaction) error) error
}
