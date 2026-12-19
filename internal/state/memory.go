package state

import (
	"bytes"
	"context"
	"sort"
	"sync"
)

// Memory is a deterministic transactional backend for contract tests. It
// implements snapshot reads and commits a transaction's writes atomically.
type Memory struct {
	mu   sync.Mutex
	data map[Key][]byte
}

func NewMemory() *Memory { return &Memory{data: make(map[Key][]byte)} }

type memoryTx map[Key][]byte

func (m *Memory) Read(ctx context.Context, fn func(Reader) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn(memoryTx(m.data))
}
func (m *Memory) Update(ctx context.Context, fn func(Transaction) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	tx := make(memoryTx, len(m.data))
	for k, v := range m.data {
		tx[k] = v
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.data = tx
	return nil
}
func (t memoryTx) Get(k Key) ([]byte, error) {
	v, ok := t[k]
	if !ok {
		return nil, ErrNotFound
	}
	return bytes.Clone(v), nil
}
func (t memoryTx) GetMany(keys []Key) ([][]byte, error) {
	out := make([][]byte, len(keys))
	for i, k := range keys {
		v, err := t.Get(k)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}
func (t memoryTx) Put(k Key, data []byte) error {
	t[k] = bytes.Clone(data)
	return nil
}
func (t memoryTx) Delete(k Key) error {
	delete(t, k)
	return nil
}
func (t memoryTx) Scan(r Range) ([]Record, error) {
	keys := make([]Key, 0)
	for k := range t {
		if k.Kind != r.Kind || (r.Lower != "" && (k.Name < r.Lower || (r.After && k.Name == r.Lower))) || (r.Upper != "" && k.Name >= r.Upper) {
			continue
		}
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if r.Descending {
			return keys[i].Name > keys[j].Name
		}
		return keys[i].Name < keys[j].Name
	})
	if r.Limit >= 0 && len(keys) > r.Limit {
		keys = keys[:r.Limit]
	}
	out := make([]Record, len(keys))
	for i, k := range keys {
		out[i].Key = k
		if !r.KeysOnly {
			out[i].Data = bytes.Clone(t[k])
		}
	}
	return out, nil
}

var _ Backend = (*Memory)(nil)
