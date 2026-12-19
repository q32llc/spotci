package boot

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func metadataFixture(t *testing.T, pending *bool) *http.Client {
	t.Helper()
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		if req.URL.Path == "/latest/api/token" {
			if req.Method != http.MethodPut || req.Header.Get("X-aws-ec2-metadata-token-ttl-seconds") == "" {
				t.Error("invalid IMDSv2 token request")
			}
			rec.Header().Set("X-aws-ec2-metadata-token-ttl-seconds", "60")
			rec.Write([]byte("imdsv2-token"))
			return rec.Result(), nil
		}
		if req.Header.Get("X-aws-ec2-metadata-token") != "imdsv2-token" {
			t.Fatal("IMDSv1 request made")
		}
		switch req.URL.Path {
		case "/latest/dynamic/instance-identity/document":
			rec.Write([]byte(`{"instanceId":"i-0123456789abcdef0","region":"us-east-1","accountId":"123456789012"}`))
		case "/latest/meta-data/iam/security-credentials/":
			rec.Write([]byte("worker-role"))
		case "/latest/meta-data/iam/security-credentials/worker-role":
			rec.Write([]byte(`{"Code":"Success","AccessKeyId":"test-access-key","SecretAccessKey":"test-secret","Token":"test-session-token","Expiration":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`))
		case "/latest/meta-data/spot/instance-action":
			if !*pending {
				rec.WriteHeader(http.StatusNotFound)
				break
			}
			rec.Write([]byte(`{"action":"terminate","time":"2026-12-18T10:00:00Z"}`))
		default:
			t.Errorf("unexpected metadata request: %s", req.URL.Path)
			rec.WriteHeader(http.StatusNotFound)
		}
		return rec.Result(), nil
	})}
}

func TestIMDSv2IdentityAndSignedRequest(t *testing.T) {
	pending := false
	d := newDriver(metadataFixture(t, &pending), "http://metadata.example", "https://controller.example/prod")
	id, err := d.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if id.InstanceID != "i-0123456789abcdef0" || id.InstanceName != id.InstanceID || id.Generation != 1 {
		t.Fatalf("invalid identity: %+v", id)
	}
	payload := []byte(`{"event":"claim"}`)
	req, err := http.NewRequest(http.MethodPost, id.ControllerURL+"/worker", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if err := d.Authorize(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(req.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=test-access-key/") ||
		!strings.Contains(req.Header.Get("Authorization"), "/us-east-1/execute-api/aws4_request") ||
		req.Header.Get("X-Amz-Security-Token") != "test-session-token" {
		t.Error("missing SigV4 worker authorization")
	}
	if body, _ := io.ReadAll(req.Body); !bytes.Equal(body, payload) {
		t.Fatal("signing consumed request body")
	}
	outside, _ := http.NewRequest(http.MethodPost, "https://other.example/worker", nil)
	if err := d.Authorize(context.Background(), outside); err == nil {
		t.Fatal("signed a request to another host")
	}
	if d.interruptionPending(context.Background()) {
		t.Fatal("missing notice treated as interruption")
	}
	pending = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	called := false
	d.WatchInterruption(ctx, func() { called = true })
	if !called {
		t.Fatal("interruption notice did not stop execution")
	}
}

func TestIMDSv1FallbackRejected(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/latest/api/token" {
			t.Errorf("fell back to metadata path %s", req.URL.Path)
		}
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusForbidden)
		return rec.Result(), nil
	})}
	d := newDriver(client, "http://metadata.example", "https://controller.example")
	if _, err := d.Discover(context.Background()); err == nil {
		t.Fatal("discovery succeeded without an IMDSv2 token")
	}
}
