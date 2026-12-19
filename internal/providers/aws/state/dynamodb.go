// Package state implements pool-scoped optimistic transactions in DynamoDB.
// A single revision item serializes commits. Strongly consistent reads are
// validated against that revision before being used or returned.
package state

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	records "github.com/q32llc/spotci/internal/state"
)

const (
	partitionAttribute = "pool"
	sortAttribute      = "record"
	payloadAttribute   = "data"
	revisionAttribute  = "revision"
	revisionKey        = "#revision"
	maxAttempts        = 8
	// Reserve space for keys, attribute names and the transaction revision.
	maxPayload          = 390 * 1024
	maxTransactionBytes = 3900 * 1024
	maxWrites           = 99
)

type Client interface {
	GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	BatchGetItem(context.Context, *dynamodb.BatchGetItemInput, ...func(*dynamodb.Options)) (*dynamodb.BatchGetItemOutput, error)
	Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
	TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error)
}

type Backend struct {
	client Client
	table  string
	pool   string
}

func New(client Client, table, pool string) *Backend {
	return &Backend{client: client, table: table, pool: pool}
}

type item map[string]types.AttributeValue

func stringValue(s string) types.AttributeValue { return &types.AttributeValueMemberS{Value: s} }
func numberValue(n uint64) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: strconv.FormatUint(n, 10)}
}
func nativeKey(k records.Key) string { return k.Kind + "/" + k.Name }

func (b *Backend) key(sort string) item {
	return item{partitionAttribute: stringValue(b.pool), sortAttribute: stringValue(sort)}
}
func (b *Backend) readItem(ctx context.Context, key string) (item, error) {
	out, err := b.client.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(b.table), Key: b.key(key), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return nil, err
	}
	return out.Item, nil
}
func (b *Backend) revision(ctx context.Context) (uint64, error) {
	row, err := b.readItem(ctx, revisionKey)
	if err != nil {
		return 0, err
	}
	if len(row) == 0 {
		return 0, nil
	}
	v, ok := row[revisionAttribute].(*types.AttributeValueMemberN)
	if !ok {
		return 0, errors.New("invalid DynamoDB pool revision")
	}
	return strconv.ParseUint(v.Value, 10, 64)
}

func (b *Backend) Read(ctx context.Context, fn func(records.Reader) error) error {
	return b.retry(ctx, func(version uint64) (bool, error) {
		tx := newTransaction(b, ctx)
		fnErr := fn(tx)
		current, err := b.revision(ctx)
		if err != nil {
			return false, err
		}
		if current != version {
			return true, nil
		}
		return false, fnErr
	})
}
func (b *Backend) Update(ctx context.Context, fn func(records.Transaction) error) error {
	return b.retry(ctx, func(version uint64) (bool, error) {
		tx := newTransaction(b, ctx)
		if err := fn(tx); err != nil {
			current, readErr := b.revision(ctx)
			if readErr != nil {
				return false, readErr
			}
			if current != version {
				return true, nil
			}
			return false, err
		}
		if len(tx.writes) == 0 {
			current, err := b.revision(ctx)
			return current != version, err
		}
		err := tx.commit(version)
		return isContention(err), err
	})
}
func (b *Backend) retry(ctx context.Context, fn func(uint64) (bool, error)) error {
	for i := 0; i < maxAttempts; i++ {
		version, err := b.revision(ctx)
		if err != nil {
			return err
		}
		again, err := fn(version)
		if !again {
			return err
		}
		if i == maxAttempts-1 {
			break
		}
		timer := time.NewTimer(time.Duration(1<<i) * 5 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return errors.New("DynamoDB pool contention retry limit reached")
}
func isContention(err error) bool {
	var cancelled *types.TransactionCanceledException
	if !errors.As(err, &cancelled) {
		return false
	}
	for _, reason := range cancelled.CancellationReasons {
		if reason.Code == nil {
			continue
		}
		switch *reason.Code {
		case "ConditionalCheckFailed", "TransactionConflict":
			return true
		}
	}
	return false
}

var _ records.Backend = (*Backend)(nil)
