// Package identity translates IAM-authenticated API Gateway caller information
// into the provider-neutral controller identity.
package identity

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws/arn"
	shared "github.com/q32llc/spotci/internal/identity"
)

type callerKey struct{}
type caller struct {
	account string
	userARN string
}

var instanceID = regexp.MustCompile(`^i-(?:[0-9a-f]{8}|[0-9a-f]{17})$`)

// WithIAMCaller is for the trusted Lambda integration adapter only. The values
// must come from API Gateway's successful AWS_IAM authorizer request context.
// Do not populate this context from client headers or request bodies.
func WithIAMCaller(ctx context.Context, accountID, userARN string) context.Context {
	return context.WithValue(ctx, callerKey{}, caller{account: accountID, userARN: userARN})
}

// Verify relies on the authenticated integration context, which binds the
// signature to the gateway route. It never accepts caller-supplied proof headers.
func Verify(req *http.Request, _ string) (shared.Claims, error) {
	authenticated, ok := req.Context().Value(callerKey{}).(caller)
	if !ok || authenticated.account == "" {
		return shared.Claims{}, errors.New("missing verified IAM caller")
	}
	callerARN, err := arn.Parse(authenticated.userARN)
	if err != nil || callerARN.AccountID != authenticated.account || callerARN.Region != "" {
		return shared.Claims{}, errors.New("invalid verified IAM caller ARN")
	}
	claims := shared.Claims{Account: callerARN.AccountID, Subject: callerARN.String()}
	resource := strings.Split(callerARN.Resource, "/")
	switch {
	case callerARN.Service == "sts" && len(resource) == 3 && resource[0] == "assumed-role" && resource[1] != "" && resource[2] != "":
		// Installations use pathless workload roles. The controller separately
		// checks the canonical role ARN against its exact principal allowlist.
		claims.Principal = arn.ARN{Partition: callerARN.Partition, Service: "iam", AccountID: callerARN.AccountID, Resource: "role/" + resource[1]}.String()
		if instanceID.MatchString(resource[2]) {
			claims.InstanceID, claims.InstanceName = resource[2], resource[2]
		}
	case callerARN.Service == "iam" && len(resource) >= 2 && resource[0] == "user" && resource[len(resource)-1] != "":
		claims.Principal = callerARN.String()
	default:
		return shared.Claims{}, errors.New("unsupported IAM caller")
	}
	return claims, nil
}

var _ shared.Verifier = Verify
