package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
)

type fakeSQS struct {
	input *sqs.SendMessageInput
	err   error
}

func (f *fakeSQS) SendMessage(_ context.Context, in *sqs.SendMessageInput, _ ...func(*sqs.Options)) (*sqs.SendMessageOutput, error) {
	f.input = in
	return &sqs.SendMessageOutput{}, f.err
}
func TestDispatch(t *testing.T) {
	client := &fakeSQS{}
	d := New(client, "https://sqs.example/queue", "pool")
	if err := d.Dispatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	var body map[string]string
	if err := json.Unmarshal([]byte(aws.ToString(client.input.MessageBody)), &body); err != nil {
		t.Fatal(err)
	}
	if body["action"] != "reconcile" || body["pool"] != "pool" || aws.ToString(client.input.QueueUrl) != "https://sqs.example/queue" {
		t.Fatalf("wrong dispatch: %+v", client.input)
	}
	client.err = errors.New("unavailable")
	if err := d.Dispatch(context.Background()); !errors.Is(err, client.err) {
		t.Fatalf("lost notification error: %v", err)
	}
}
