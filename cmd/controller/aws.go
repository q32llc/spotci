package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/q32llc/spotci/internal/platform"
	"github.com/q32llc/spotci/internal/providers/aws/compute"
	"github.com/q32llc/spotci/internal/providers/aws/dispatch"
	awsidentity "github.com/q32llc/spotci/internal/providers/aws/identity"
	"github.com/q32llc/spotci/internal/providers/aws/runtime"
	awsstate "github.com/q32llc/spotci/internal/providers/aws/state"
)

func newAWSServer(ctx context.Context, cfg platform.Config) (*platform.Server, error) {
	if cfg.WorkerDriver() != "aws" {
		return nil, fmt.Errorf("unsupported AWS worker provider %q", cfg.WorkerDriver())
	}
	if cfg.Containers.Enabled {
		return nil, errors.New("AWS shared container pools are not available")
	}
	table := os.Getenv("SPOTCI_AWS_STATE_TABLE")
	if table == "" || cfg.Queue == "" || cfg.Project == "" {
		return nil, errors.New("AWS state table, queue and account are required")
	}
	cloud, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, err
	}
	if cloud.Region == "" {
		return nil, errors.New("AWS runtime region is required")
	}
	secrets := secretsmanager.NewFromConfig(cloud)
	path, cleanup, err := installationSecret(ctx, secrets, cfg)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if cfg.Mode == "controller" {
		cfg.PrivateKeyFile = path
	} else {
		cfg.WebhookSecretFile = path
	}
	provider := compute.New(autoscaling.NewFromConfig(cloud), cfg.Project, cfg.Region, cfg.Pool, cfg.MaxCapacity)
	return platform.NewServerWithDependencies(cfg, platform.Dependencies{
		Store:       platform.NewRecordStore(awsstate.New(dynamodb.NewFromConfig(cloud), table, cfg.Pool)),
		PoolFactory: provider.ForPool,
		Dispatcher:  dispatch.New(sqs.NewFromConfig(cloud), cfg.Queue, cfg.Pool),
		Identity:    awsidentity.Verify,
	})
}

// installationSecret reads the customer-owned secret directly under the
// Lambda execution role. Only the GitHub constructors need its temporary file.
func installationSecret(ctx context.Context, client *secretsmanager.Client, cfg platform.Config) (string, func(), error) {
	identifier := os.Getenv("SPOTCI_AWS_GITHUB_KEY_SECRET_ARN")
	if cfg.Mode == "webhook" {
		identifier = os.Getenv("SPOTCI_AWS_WEBHOOK_SECRET_ARN")
	}
	if identifier == "" {
		return "", nil, errors.New("AWS GitHub secret ARN is required")
	}
	result, err := client.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: aws.String(identifier)})
	if err != nil {
		return "", nil, fmt.Errorf("read installation secret: %w", err)
	}
	data := result.SecretBinary
	if result.SecretString != nil {
		data = []byte(*result.SecretString)
	}
	if len(data) == 0 {
		return "", nil, errors.New("installation secret is empty")
	}
	file, err := os.CreateTemp("", "spotci-installation-secret-*")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.Remove(file.Name()) }
	_, err = file.Write(data)
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		cleanup()
		return "", nil, errors.Join(err, closeErr)
	}
	return file.Name(), cleanup, nil
}

func startLambda(cfg platform.Config, server *platform.Server) {
	adapter := runtime.Runtime{
		Gateway: runtime.Gateway{APIID: os.Getenv("SPOTCI_AWS_API_ID"), Origin: cfg.ControllerURL, Handler: server.Handler()},
		Pool:    cfg.Pool,
	}
	if cfg.Mode == "controller" {
		adapter.QueueARN = os.Getenv("SPOTCI_AWS_QUEUE_ARN")
		adapter.ScheduleARN = os.Getenv("SPOTCI_AWS_SCHEDULE_ARN")
		adapter.Reconcile = server.Reconcile
	}
	lambda.Start(adapter.Handle)
}
