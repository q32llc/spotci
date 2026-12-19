package boot

import (
	"context"
	"errors"
	"fmt"
	awsidentity "github.com/q32llc/spotci/internal/providers/aws/identity"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func (d *Driver) Authorize(ctx context.Context, req *http.Request) error {
	target, err := url.Parse(d.controller)
	if err != nil || d.region == "" || req.URL.Scheme != target.Scheme || req.URL.Host != target.Host ||
		!strings.HasPrefix(req.URL.Path, target.Path+"/") {
		return errors.New("request is outside the discovered EC2 worker controller")
	}
	credentials, err := d.credentials.Retrieve(ctx)
	if err != nil {
		return fmt.Errorf("retrieve worker role credentials: %w", err)
	}
	if credentials.SessionToken == "" {
		return errors.New("worker credentials must be temporary instance-role credentials")
	}
	return awsidentity.SignRequest(ctx, d.signer, credentials, req, d.region, time.Now())
}
