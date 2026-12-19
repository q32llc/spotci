package state

import (
	"bytes"
	"errors"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	records "github.com/q32llc/spotci/internal/state"
)

func (t *transaction) GetMany(keys []records.Key) ([][]byte, error) {
	missing := make(map[string]struct{})
	found := make(map[string][]byte)
	for _, k := range keys {
		id := nativeKey(k)
		if staged, ok := t.writes[k]; ok {
			if staged.deleted {
				return nil, records.ErrNotFound
			}
			found[id] = staged.data
		} else {
			missing[id] = struct{}{}
		}
	}
	batch := make([]map[string]types.AttributeValue, 0, 100)
	for id := range missing {
		batch = append(batch, t.backend.key(id))
		if len(batch) == 100 {
			if err := t.batchRead(batch, found); err != nil {
				return nil, err
			}
			batch = batch[:0]
		}
	}
	if len(batch) > 0 {
		if err := t.batchRead(batch, found); err != nil {
			return nil, err
		}
	}
	out := make([][]byte, len(keys))
	for i, k := range keys {
		data, ok := found[nativeKey(k)]
		if !ok {
			return nil, records.ErrNotFound
		}
		out[i] = bytes.Clone(data)
	}
	return out, nil
}
func (t *transaction) batchRead(batch []map[string]types.AttributeValue, found map[string][]byte) error {
	request := map[string]types.KeysAndAttributes{
		t.backend.table: {Keys: batch, ConsistentRead: aws.Bool(true)},
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		out, err := t.backend.client.BatchGetItem(t.ctx, &dynamodb.BatchGetItemInput{RequestItems: request})
		if err != nil {
			return err
		}
		for _, row := range out.Responses[t.backend.table] {
			id, ok := row[sortAttribute].(*types.AttributeValueMemberS)
			if !ok {
				return errors.New("invalid DynamoDB batch record key")
			}
			data, err := payload(row)
			if err != nil {
				return err
			}
			found[id.Value] = data
		}
		request = out.UnprocessedKeys
		if len(request) == 0 {
			return nil
		}
		if attempt == maxAttempts-1 {
			break
		}
		timer := time.NewTimer(time.Duration(1<<attempt) * 5 * time.Millisecond)
		select {
		case <-t.ctx.Done():
			timer.Stop()
			return t.ctx.Err()
		case <-timer.C:
		}
	}
	return errors.New("DynamoDB batch read retry limit reached")
}
