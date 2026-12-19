package state

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	records "github.com/q32llc/spotci/internal/state"
)

type fakeDynamo struct {
	mu       sync.Mutex
	data     map[string]item
	conflict bool
	commits  int
	getCalls int
}

func newFake() *fakeDynamo                       { return &fakeDynamo{data: make(map[string]item)} }
func nativeString(v types.AttributeValue) string { return v.(*types.AttributeValueMemberS).Value }
func (f *fakeDynamo) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !aws.ToBool(in.ConsistentRead) {
		return nil, errors.New("eventual read")
	}
	f.getCalls++
	return &dynamodb.GetItemOutput{Item: f.data[nativeString(in.Key[sortAttribute])]}, nil
}
func (f *fakeDynamo) BatchGetItem(_ context.Context, in *dynamodb.BatchGetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.BatchGetItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &dynamodb.BatchGetItemOutput{Responses: make(map[string][]map[string]types.AttributeValue)}
	for table, request := range in.RequestItems {
		if !aws.ToBool(request.ConsistentRead) {
			return nil, errors.New("eventual batch read")
		}
		for _, key := range request.Keys {
			if row, ok := f.data[nativeString(key[sortAttribute])]; ok {
				out.Responses[table] = append(out.Responses[table], row)
			}
		}
	}
	return out, nil
}
func (f *fakeDynamo) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !aws.ToBool(in.ConsistentRead) {
		return nil, errors.New("eventual query")
	}
	lower := nativeString(in.ExpressionAttributeValues[":lower"])
	upper := nativeString(in.ExpressionAttributeValues[":upper"])
	keys := make([]string, 0)
	for k := range f.data {
		if k >= lower && k <= upper {
			keys = append(keys, k)
		}
	}
	ascending := aws.ToBool(in.ScanIndexForward)
	sort.Slice(keys, func(i, j int) bool {
		if ascending {
			return keys[i] < keys[j]
		}
		return keys[i] > keys[j]
	})
	if len(in.ExclusiveStartKey) > 0 {
		cursor := nativeString(in.ExclusiveStartKey[sortAttribute])
		for i, k := range keys {
			if k == cursor {
				keys = keys[i+1:]
				break
			}
		}
	}
	out := &dynamodb.QueryOutput{}
	// Force pagination even when a query requests several items.
	pageSize := 2
	if in.Limit != nil && int(*in.Limit) < pageSize {
		pageSize = int(*in.Limit)
	}
	if len(keys) > pageSize {
		out.LastEvaluatedKey = item{sortAttribute: stringValue(keys[pageSize-1])}
		keys = keys[:pageSize]
	}
	for _, k := range keys {
		out.Items = append(out.Items, f.data[k])
	}
	return out, nil
}
func (f *fakeDynamo) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if in.ClientRequestToken == nil {
		return nil, errors.New("missing request token")
	}
	guard := in.TransactItems[0].Put
	revision := f.data[revisionKey]
	expected := guard.ExpressionAttributeValues[":previous"]
	match := false
	if expected == nil {
		match = len(revision) == 0
	} else if len(revision) > 0 {
		match = expected.(*types.AttributeValueMemberN).Value == revision[revisionAttribute].(*types.AttributeValueMemberN).Value
	}
	if !match || f.conflict {
		f.conflict = false
		return nil, &types.TransactionCanceledException{CancellationReasons: []types.CancellationReason{{Code: aws.String("ConditionalCheckFailed")}}}
	}
	for _, w := range in.TransactItems {
		if w.Put != nil {
			f.data[nativeString(w.Put.Item[sortAttribute])] = w.Put.Item
		}
		if w.Delete != nil {
			delete(f.data, nativeString(w.Delete.Key[sortAttribute]))
		}
	}
	f.commits++
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

func TestDynamoBackendContract(t *testing.T) {
	ctx := context.Background()
	client := newFake()
	first := New(client, "table", "pool")
	second := New(client, "table", "pool")
	key := records.Key{Kind: "jobs", Name: "claim"}
	// Two independent controllers contend for an atomic increment.
	var wg sync.WaitGroup
	for _, backend := range []*Backend{first, second} {
		wg.Add(1)
		go func(b *Backend) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				err := b.Update(ctx, func(tx records.Transaction) error {
					n := 0
					val, err := tx.Get(key)
					if err == nil {
						n, err = strconv.Atoi(string(val))
					}
					if err != nil && !errors.Is(err, records.ErrNotFound) {
						return err
					}
					return tx.Put(key, []byte(strconv.Itoa(n+1)))
				})
				if err != nil {
					t.Error(err)
					return
				}
			}
		}(backend)
	}
	wg.Wait()
	if err := first.Read(ctx, func(tx records.Reader) error {
		v, err := tx.Get(key)
		if err != nil {
			return err
		}
		if string(v) != "20" {
			t.Fatalf("lost update: %s", v)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Explicit stale revision must force the callback to rerun.
	client.conflict = true
	attempts := 0
	if err := first.Update(ctx, func(tx records.Transaction) error {
		attempts++
		return tx.Put(records.Key{Kind: "jobs", Name: "revision"}, []byte("done"))
	}); err != nil || attempts != 2 {
		t.Fatalf("retry: %d, %v", attempts, err)
	}
	// Query applies exclusive upper bounds and pagination even in descending order.
	if err := first.Update(ctx, func(tx records.Transaction) error {
		for _, id := range []string{"1", "2", "3", "4", "5"} {
			if err := tx.Put(records.Key{Kind: "index", Name: id}, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := second.Read(ctx, func(tx records.Reader) error {
		rows, err := tx.Scan(records.Range{Kind: "index", Lower: "1", After: true, Upper: "5", Descending: true, KeysOnly: true, Limit: 3})
		if err != nil {
			return err
		}
		var ids []string
		for _, r := range rows {
			ids = append(ids, r.Key.Name)
		}
		if strings.Join(ids, ",") != "4,3,2" {
			t.Fatalf("range result: %v", ids)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Over-limit writes fail before sending a partial transaction.
	commits := client.commits
	err := first.Update(ctx, func(tx records.Transaction) error {
		for i := 0; i <= maxWrites; i++ {
			if err := tx.Put(records.Key{Kind: "overflow", Name: strconv.Itoa(i)}, nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil || client.commits != commits {
		t.Fatalf("over-limit transaction committed: %v", err)
	}
	err = first.Update(ctx, func(tx records.Transaction) error { return tx.Put(key, make([]byte, maxPayload+1)) })
	if err == nil || client.commits != commits {
		t.Fatalf("over-limit payload committed: %v", err)
	}
}
