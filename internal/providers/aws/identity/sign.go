package identity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// SignRequest authenticates the exact method, URL, headers and replayable body.
func SignRequest(ctx context.Context, signer *v4.Signer, credentials aws.Credentials, req *http.Request, region string, now time.Time) error {
	if region == "" {
		return errors.New("AWS API region is required")
	}
	hash := sha256.New()
	if req.Body != nil && req.Body != http.NoBody {
		if req.GetBody == nil {
			return errors.New("request body is not replayable for signing")
		}
		body, err := req.GetBody()
		if err != nil {
			return err
		}
		defer body.Close()
		if _, err = io.Copy(hash, body); err != nil {
			return err
		}
	}
	req.Header.Del("X-SpotCI-Identity")
	return signer.SignHTTP(ctx, credentials, req, hex.EncodeToString(hash.Sum(nil)), "execute-api", region, now.UTC())
}

// NewSigner resolves renewable credentials for each API request.
func NewSigner(credentials aws.CredentialsProvider, region string) func(context.Context, *http.Request) error {
	signer := v4.NewSigner()
	return func(ctx context.Context, req *http.Request) error {
		creds, err := credentials.Retrieve(ctx)
		if err != nil {
			return err
		}
		return SignRequest(ctx, signer, creds, req, region, time.Now())
	}
}
