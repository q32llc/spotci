package state

import (
	"bytes"
	"errors"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	records "github.com/q32llc/spotci/internal/state"
)

func inRange(k records.Key, r records.Range) bool {
	return k.Kind == r.Kind && (r.Lower == "" || (k.Name > r.Lower || (!r.After && k.Name == r.Lower))) && (r.Upper == "" || k.Name < r.Upper)
}
func (t *transaction) Scan(r records.Range) ([]records.Record, error) {
	if r.Limit == 0 {
		return nil, nil
	}
	prefix := r.Kind + "/"
	lower, upper := prefix+r.Lower, r.Kind+"0"
	if r.Upper != "" {
		upper = prefix + r.Upper
	}
	query := &dynamodb.QueryInput{
		TableName: aws.String(t.backend.table), ConsistentRead: aws.Bool(true), ScanIndexForward: aws.Bool(!r.Descending),
		KeyConditionExpression:    aws.String("#pool = :pool AND #record BETWEEN :lower AND :upper"),
		ExpressionAttributeNames:  map[string]string{"#pool": partitionAttribute, "#record": sortAttribute},
		ExpressionAttributeValues: item{":pool": stringValue(t.backend.pool), ":lower": stringValue(lower), ":upper": stringValue(upper)},
	}
	if r.KeysOnly {
		query.ProjectionExpression = aws.String("#record")
	}
	// Staged writes can hide native rows. Read enough candidates to ensure
	// that the requested limit remains correct after merging.
	limit := r.Limit + len(t.writes)
	if r.Limit >= 0 && limit < 1 {
		limit = 1
	}
	results := make(map[records.Key][]byte)
	for {
		if r.Limit >= 0 {
			remaining := limit - len(results)
			if remaining < 1 {
				break
			}
			query.Limit = aws.Int32(int32(remaining))
		}
		out, err := t.backend.client.Query(t.ctx, query)
		if err != nil {
			return nil, err
		}
		for _, row := range out.Items {
			v, ok := row[sortAttribute].(*types.AttributeValueMemberS)
			if !ok {
				return nil, errors.New("invalid DynamoDB sort key")
			}
			if !strings.HasPrefix(v.Value, prefix) {
				continue
			}
			key := records.Key{Kind: r.Kind, Name: strings.TrimPrefix(v.Value, prefix)}
			if !inRange(key, r) {
				continue
			}
			data, err := payload(row)
			if err != nil {
				return nil, err
			}
			results[key] = data
		}
		if len(out.LastEvaluatedKey) == 0 {
			break
		}
		query.ExclusiveStartKey = out.LastEvaluatedKey
	}
	for k, m := range t.writes {
		if !inRange(k, r) {
			continue
		}
		if m.deleted {
			delete(results, k)
			continue
		}
		results[k] = m.data
	}
	keys := make([]records.Key, 0, len(results))
	for k := range results {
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
	recordsOut := make([]records.Record, len(keys))
	for i, k := range keys {
		recordsOut[i].Key = k
		if !r.KeysOnly {
			recordsOut[i].Data = bytes.Clone(results[k])
		}
	}
	return recordsOut, nil
}
