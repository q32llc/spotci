package identity

import (
	"net/http"
	"testing"
)

const account = "123456789012"

func TestVerifiedIAMRole(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "https://controller.example/worker", nil)
	ec2 := "arn:aws:sts::123456789012:assumed-role/spotci-worker/i-0123456789abcdef0"
	req.Header.Set("X-SpotCI-Identity", ec2)
	if _, err := Verify(req, ""); err == nil {
		t.Fatal("trusted client-supplied header")
	}
	cases := []struct {
		name, account, arn, principal, instance string
		allowed                                 bool
	}{
		{"worker", account, ec2, "arn:aws:iam::123456789012:role/spotci-worker", "i-0123456789abcdef0", true},
		{"operator", account, "arn:aws:sts::123456789012:assumed-role/operator/alice", "arn:aws:iam::123456789012:role/operator", "", true},
		{"user", account, "arn:aws:iam::123456789012:user/ci/admin", "arn:aws:iam::123456789012:user/ci/admin", "", true},
		{"wrong account", "999999999999", ec2, "", "", false},
		{"missing account", "", ec2, "", "", false},
		{"malformed arn", account, "invalid", "", "", false},
		{"root", account, "arn:aws:iam::123456789012:root", "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			verified := req.WithContext(WithIAMCaller(req.Context(), c.account, c.arn))
			claims, err := Verify(verified, "")
			if (err == nil) != c.allowed {
				t.Fatalf("unexpected result: %+v, %v", claims, err)
			}
			if c.allowed && (claims.Principal != c.principal || claims.Account != account || claims.InstanceID != c.instance || claims.InstanceName != c.instance) {
				t.Fatalf("wrong identity: %+v", claims)
			}
		})
	}
}
