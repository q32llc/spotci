// Package dispatch sends reconciliation wakeups through SQS.
package dispatch

import (
	"context"
	"encoding/json"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
)

type Client interface {
	SendMessage(context.Context, *sqs.SendMessageInput, ...func(*sqs.Options)) (*sqs.SendMessageOutput, error)
}
type Dispatcher struct {
	client   Client
	queueURL string
	pool     string
}

func New(client Client, queueURL, pool string) *Dispatcher {
	return &Dispatcher{client: client, queueURL: queueURL, pool: pool}
}
func (d *Dispatcher) Dispatch(ctx context.Context) error {
	body, err := json.Marshal(struct {
		Action string `json:"action"`
		Pool   string `json:"pool"`
	}{Action: "reconcile", Pool: d.pool})
	if err != nil {
		return err
	}
	_, err = d.client.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: aws.String(d.queueURL), MessageBody: aws.String(string(body))})
	return err
}
