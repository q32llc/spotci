# AWS installation modules

The root module creates a SpotCI installation in a customer AWS account. Set
`account_id` to the account verified during installer preflight. The AWS
provider rejects credentials for any other account.

- `foundation` provisions the worker VPC and public subnets, DynamoDB table,
  SQS wakeup and dead-letter queues, private artifact bucket, Secrets Manager
  entries and worker/operator roles. It optionally enables a monthly budget
  email alert for the AWS account.
- `runtime` provisions the controller and webhook Lambda functions, their
  IAM-authenticated API, periodic reconciliation, and an authenticated public
  console/MCP gateway with a Cognito user pool.
- `workers` provisions a launch template and Spot-only EC2 Auto Scaling group.
  The initial desired capacity and minimum are zero. SpotCI manages desired
  capacity, within the hard Terraform limit.

Supply the signed controller and gateway Lambda bootstrap ZIP files, the
verified account-local worker AMI ID and GitHub App installation settings.
The worker instance role can invoke the worker endpoint only. Operator tools
use the dedicated operator IAM role or the configured Cognito account.
Cognito sends the admin-created operator an invitation by email. The user's
IAM principal needs permission to assume the generated operator role.

Use `terraform init` and review a saved plan before applying. To initialize
the secrets before deploying the runtime, apply a targeted foundation plan,
then set the values of the output `github_key_secret_arn` and
`webhook_secret_arn` with Secrets Manager. The Terraform configuration
contains only secret names and ARNs. A full plan subsequently creates the
runtime and worker services.

The `controller_url` output is the IAM API origin. The `webhook_url`
output is the GitHub App webhook callback. The `gateway_url` is the browser
and MCP origin. The `dead_letter_queue_url` identifies failed wakeup
deliveries. Reconciliation also runs every minute, so pending demand can
recover independently of an individual wakeup delivery.

Worker networking uses short-lived public IPv4 addresses with outbound
Internet access and no inbound security group rules. This avoids a permanent
NAT gateway charge. The launch template requires IMDSv2 and an encrypted,
delete-on-termination root volume. The supported worker AMI includes the
supervisor, runner and job credential isolation.

## Retention

For a retained-data uninstall, drain the workers before planning removal of
the runtime and worker modules. Leave the foundation resources in place.
This retains the job database, artifact bucket, secrets, and their associated
costs. Inspect the plan and resource inventory. Full removal requires
explicitly disabling `protect_state`, setting `force_destroy_artifacts`
according to the retention choice, and selecting the Secrets Manager recovery
window. Separately remove unused AMIs and snapshots built outside Terraform
when no remaining release depends on them.

## Local validation

```sh
terraform -chdir=terraform/aws init -backend=false
terraform -chdir=terraform/aws validate
terraform -chdir=terraform/aws test
```

The test suite uses the AWS mock provider and checks the installation plan
and Spot worker capacity and identity settings without cloud credentials.
