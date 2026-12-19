package main

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/q32llc/spotci/internal/jobclient"
	awsidentity "github.com/q32llc/spotci/internal/providers/aws/identity"
)

func (c config) api(ctx context.Context) (*jobclient.Client, error) {
	switch c.provider {
	case "", "gcp":
		api, err := jobclient.New(c.url, c.token)
		if err == nil {
			api.ExpectAccount(c.account)
		}
		return api, err
	case "aws":
		return c.awsAPI(ctx)
	default:
		return nil, fmt.Errorf("unknown provider %q", c.provider)
	}
}

func (c config) awsAPI(ctx context.Context) (*jobclient.Client, error) {
	var options []func(*awsconfig.LoadOptions) error
	if c.awsProfile != "" {
		options = append(options, awsconfig.WithSharedConfigProfile(c.awsProfile))
	}
	if c.awsRegion != "" {
		options = append(options, awsconfig.WithRegion(c.awsRegion))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, options...)
	if err != nil {
		return nil, err
	}
	if cfg.Region == "" {
		return nil, fmt.Errorf("AWS API region is required (use --aws-region)")
	}
	credentials := cfg.Credentials
	if c.awsRole != "" {
		credentials = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(sts.NewFromConfig(cfg), c.awsRole, func(o *stscreds.AssumeRoleOptions) { o.RoleSessionName = "spotci-operator" }))
	}
	return jobclient.NewSigned(c.url, awsidentity.NewSigner(credentials, cfg.Region))
}
