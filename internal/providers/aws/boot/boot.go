// Package boot implements the EC2 supervisor boot contract using IMDSv2 and
// instance-profile credentials.
package boot

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials/ec2rolecreds"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/q32llc/spotci/internal/worker"
)

const metadataURL = "http://169.254.169.254"

type Driver struct {
	metadata    *imds.Client
	credentials aws.CredentialsProvider
	signer      *v4.Signer
	controller  string
	region      string
}

func New(client *http.Client, controllerURL, controllerRegion string) *Driver {
	driver := newDriver(client, metadataURL, controllerURL)
	driver.region = controllerRegion
	return driver
}

func newDriver(client *http.Client, metadataEndpoint, controllerURL string) *Driver {
	metadata := imds.New(imds.Options{
		HTTPClient: client, Endpoint: metadataEndpoint,
		EnableFallback: aws.FalseTernary,
	})
	credentials := aws.NewCredentialsCache(ec2rolecreds.New(func(o *ec2rolecreds.Options) {
		o.Client = metadata
	}))
	return &Driver{
		metadata: metadata, credentials: credentials, signer: v4.NewSigner(),
		controller: strings.TrimRight(controllerURL, "/"),
	}
}

func (d *Driver) Discover(ctx context.Context) (worker.Identity, error) {
	document, err := d.metadata.GetInstanceIdentityDocument(ctx, &imds.GetInstanceIdentityDocumentInput{})
	if err != nil {
		return worker.Identity{}, fmt.Errorf("read EC2 instance identity: %w", err)
	}
	id := worker.Identity{
		InstanceID: document.InstanceID, InstanceName: document.InstanceID,
		ControllerURL: d.controller, Generation: 1,
	}
	if err := id.Validate(); err != nil {
		return worker.Identity{}, err
	}
	if document.AccountID == "" || document.Region == "" || !strings.HasPrefix(document.InstanceID, "i-") {
		return worker.Identity{}, errors.New("incomplete EC2 identity document")
	}
	if d.region == "" {
		d.region = document.Region
	}
	return id, nil
}

var _ worker.Boot = (*Driver)(nil)
