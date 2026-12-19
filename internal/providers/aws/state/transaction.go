package state

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sort"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	records "github.com/q32llc/spotci/internal/state"
)

type mutation struct {
	data    []byte
	deleted bool
}
type transaction struct {
	backend *Backend
	ctx     context.Context
	writes  map[records.Key]mutation
}

func newTransaction(b *Backend, ctx context.Context) *transaction {
	return &transaction{backend: b, ctx: ctx, writes: make(map[records.Key]mutation)}
}
func (t *transaction) Get(k records.Key) ([]byte, error) {
	if w, ok := t.writes[k]; ok {
		if w.deleted {
			return nil, records.ErrNotFound
		}
		return bytes.Clone(w.data), nil
	}
	row, err := t.backend.readItem(t.ctx, nativeKey(k))
	if err != nil {
		return nil, err
	}
	if len(row) == 0 {
		return nil, records.ErrNotFound
	}
	return payload(row)
}
func payload(row item) ([]byte, error) {
	if value, ok := row[payloadAttribute].(*types.AttributeValueMemberB); ok {
		return value.Value, nil
	}
	if _, ok := row[payloadAttribute]; !ok {
		return nil, nil
	}
	return nil, errors.New("invalid DynamoDB record payload")
}
func (t *transaction) Put(k records.Key, data []byte) error {
	if len(data) > maxPayload {
		return fmt.Errorf("DynamoDB record exceeds supported payload limit (%s)", k.Kind)
	}
	t.writes[k] = mutation{data: bytes.Clone(data)}
	return nil
}
func (t *transaction) Delete(k records.Key) error {
	t.writes[k] = mutation{deleted: true}
	return nil
}

func (t *transaction) commit(version uint64) error {
	if len(t.writes) > maxWrites {
		return fmt.Errorf("DynamoDB transaction exceeds %d record writes", maxWrites)
	}
	total := 0
	keys := make([]records.Key, 0, len(t.writes))
	for k, m := range t.writes {
		keys = append(keys, k)
		total += len(k.Kind) + len(k.Name) + len(t.backend.pool) + len(m.data) + 128
	}
	if total > maxTransactionBytes {
		return errors.New("DynamoDB transaction exceeds supported payload size")
	}
	sort.Slice(keys, func(i, j int) bool { return nativeKey(keys[i]) < nativeKey(keys[j]) })
	table := aws.String(t.backend.table)
	revision := t.backend.key(revisionKey)
	revision[revisionAttribute] = numberValue(version + 1)
	condition := "#rev = :previous"
	values := item{":previous": numberValue(version)}
	if version == 0 {
		condition = "attribute_not_exists(#rev)"
		values = nil
	}
	items := []types.TransactWriteItem{{Put: &types.Put{
		TableName: table, Item: revision, ConditionExpression: aws.String(condition),
		ExpressionAttributeNames: map[string]string{"#rev": revisionAttribute}, ExpressionAttributeValues: values,
	}}}
	for _, key := range keys {
		native := t.backend.key(nativeKey(key))
		w := t.writes[key]
		if w.deleted {
			items = append(items, types.TransactWriteItem{Delete: &types.Delete{TableName: table, Key: native}})
			continue
		}
		if len(w.data) > 0 {
			native[payloadAttribute] = &types.AttributeValueMemberB{Value: w.data}
		}
		items = append(items, types.TransactWriteItem{Put: &types.Put{TableName: table, Item: native}})
	}
	_, err := t.backend.client.TransactWriteItems(t.ctx, &dynamodb.TransactWriteItemsInput{
		TransactItems: items, ClientRequestToken: aws.String(rand.Text()),
	})
	return err
}
