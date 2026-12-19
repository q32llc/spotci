package main

import (
	"context"
	"errors"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/q32llc/spotci/internal/contract"
	"github.com/q32llc/spotci/internal/diagnostics"
	"github.com/q32llc/spotci/internal/platform"
	awsstate "github.com/q32llc/spotci/internal/providers/aws/state"
)

type dynamoDiagnosticReader struct{ store platform.Store }

func (r dynamoDiagnosticReader) ReadJob(ctx context.Context, scope diagnostics.Scope) (contract.Job, error) {
	return r.store.GetJob(ctx, scope.JobID)
}

func (c config) dynamoDiagnostics(ctx context.Context, scope diagnostics.Scope, table string) (diagnostics.Reader, error) {
	var options []func(*awsconfig.LoadOptions) error
	if c.awsProfile != "" {
		options = append(options, awsconfig.WithSharedConfigProfile(c.awsProfile))
	}
	if c.awsRegion != "" {
		options = append(options, awsconfig.WithRegion(c.awsRegion))
	}
	cloud, err := awsconfig.LoadDefaultConfig(ctx, options...)
	if err != nil {
		return nil, err
	}
	if cloud.Region == "" {
		return nil, errors.New("AWS diagnostics require a region")
	}
	caller, err := sts.NewFromConfig(cloud).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return nil, err
	}
	if caller.Account == nil || *caller.Account != scope.Project {
		return nil, errors.New("AWS diagnostic account does not match selected credentials")
	}
	return dynamoDiagnosticReader{store: platform.NewRecordStore(awsstate.New(dynamodb.NewFromConfig(cloud), table, scope.Pool))}, nil
}
