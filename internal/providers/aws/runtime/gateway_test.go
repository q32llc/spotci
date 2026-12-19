package runtime

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/aws/aws-lambda-go/events"
	awsidentity "github.com/q32llc/spotci/internal/providers/aws/identity"
)

func TestGatewayTrustsVerifiedIAMContext(t *testing.T) {
	const account = "123456789012"
	const worker = "arn:aws:sts::123456789012:assumed-role/spotci-worker/i-0123456789abcdef0"
	g := Gateway{APIID: "api", Origin: "https://api.example", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims, err := awsidentity.Verify(r, "")
		if err != nil || claims.InstanceID != "i-0123456789abcdef0" {
			w.WriteHeader(403)
			return
		}
		if r.URL.RawQuery != "x=1" {
			t.Fatalf("query %s", r.URL.RawQuery)
		}
		http.SetCookie(w, &http.Cookie{Name: "test", Value: "session", HttpOnly: true})
		w.WriteHeader(202)
	})}
	event := events.APIGatewayV2HTTPRequest{Version: "2.0", RawPath: "/worker", RawQueryString: "x=1",
		Headers: map[string]string{"X-SpotCI-Identity": worker}, RequestContext: events.APIGatewayV2HTTPRequestContext{APIID: "api", HTTP: events.APIGatewayV2HTTPRequestContextHTTPDescription{Method: "POST"}}}
	out, err := g.Handle(context.Background(), event)
	if err != nil || out.StatusCode != 403 {
		t.Fatalf("untrusted identity %+v %v", out, err)
	}
	event.RequestContext.Authorizer = &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{IAM: &events.APIGatewayV2HTTPRequestContextAuthorizerIAMDescription{AccountID: account, UserARN: worker}}
	out, err = g.Handle(context.Background(), event)
	if err != nil || out.StatusCode != 202 || len(out.Cookies) != 1 {
		t.Fatalf("verified request %+v %v", out, err)
	}
	event.RequestContext.APIID = "other"
	if _, err = g.Handle(context.Background(), event); err == nil {
		t.Fatal("accepted other gateway")
	}
}

func TestRuntimeQueueAndSchedule(t *testing.T) {
	calls := 0
	r := Runtime{QueueARN: "queue", ScheduleARN: "rule", Pool: "pool", Reconcile: func(context.Context) error { calls++; return nil }}
	for _, raw := range []string{
		`{"Records":[{"eventSource":"aws:sqs","eventSourceARN":"queue","body":"{\"action\":\"reconcile\",\"pool\":\"pool\"}"}]}`,
		`{"source":"aws.events","detail-type":"Scheduled Event","resources":["rule"]}`,
	} {
		if _, err := r.Handle(context.Background(), json.RawMessage(raw)); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 {
		t.Fatal(calls)
	}
	if _, err := r.Handle(context.Background(), json.RawMessage(`{"source":"aws.events","detail-type":"Scheduled Event","resources":["wrong"]}`)); err == nil {
		t.Fatal("wrong schedule accepted")
	}
}
