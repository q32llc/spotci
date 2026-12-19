package runtime

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/aws/aws-lambda-go/events"
)

// Runtime accepts the specific event sources provisioned for the installation.
// IAM invocation permissions must restrict the function to these sources.
type Runtime struct {
	Gateway     Gateway
	QueueARN    string
	ScheduleARN string
	Pool        string
	Reconcile   func(context.Context) error
}

func (r Runtime) Handle(ctx context.Context, raw json.RawMessage) (any, error) {
	var kind struct {
		Version string              `json:"version"`
		Source  string              `json:"source"`
		Records []events.SQSMessage `json:"Records"`
	}
	if err := json.Unmarshal(raw, &kind); err != nil {
		return nil, err
	}
	if kind.Version == "2.0" {
		var request events.APIGatewayV2HTTPRequest
		if err := json.Unmarshal(raw, &request); err != nil {
			return nil, err
		}
		return r.Gateway.Handle(ctx, request)
	}
	if r.Reconcile == nil {
		return nil, errors.New("unexpected non-HTTP event")
	}
	if len(kind.Records) > 0 {
		for _, record := range kind.Records {
			var body struct{ Action, Pool string }
			if r.QueueARN == "" || record.EventSource != "aws:sqs" || record.EventSourceARN != r.QueueARN ||
				json.Unmarshal([]byte(record.Body), &body) != nil || body.Action != "reconcile" || body.Pool != r.Pool {
				return nil, errors.New("unexpected reconciliation queue event")
			}
		}
		return nil, r.Reconcile(ctx)
	}
	if kind.Source == "aws.events" {
		var event events.CloudWatchEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			return nil, err
		}
		if r.ScheduleARN == "" || len(event.Resources) != 1 || event.Resources[0] != r.ScheduleARN || event.DetailType != "Scheduled Event" {
			return nil, errors.New("unexpected scheduled reconciliation event")
		}
		return nil, r.Reconcile(ctx)
	}
	return nil, errors.New("unsupported AWS runtime event")
}
