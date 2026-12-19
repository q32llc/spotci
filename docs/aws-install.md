# Install SpotCI in AWS

SpotCI runs disposable EC2 Spot runners in your AWS account, using your
GitHub App. The controller, webhook and operator gateway run as
request-driven Lambda functions behind API Gateway. The worker fleet starts
at zero and scales with admitted GitHub demand.

## Prepare

- A signed AWS SpotCI release bundle and the trusted publisher's public-key
  SHA-256 fingerprint. Follow [Download and verify SpotCI](https://github.com/q32llc/spotci/blob/main/docs/download.md) with `provider=aws`.
- A private worker AMI in the chosen account and region, with a signed
  reference matching the release revision. The verified AWS release includes
  a prebuilt worker bundle and AMI builder. See [Build an AWS worker AMI](https://github.com/q32llc/spotci/tree/main/image/aws).
- AWS CLI, Terraform 1.8 or later, Python 3.12 or later, OpenSSL 3, and a temporary AWS
  role session authorized to create the installation resources.
- A customer-owned GitHub App installed on the private repository and
  runner group. Keep the App private key and webhook secret in local files
  accessible only to your user. They are written directly to Secrets Manager.
  The worker instance role has permission to invoke only the authenticated worker API.

Choose the AWS account and region explicitly. Authenticate with your intended
deployment role or AWS CLI profile, and compare its account with your selected
account before provisioning.

```sh
AWS_ACCOUNT_ID=123456789012
AWS_REGION=us-east-1
aws sts get-caller-identity
```

To register a new GitHub App, first reserve the controller endpoint in your
selected AWS account and region. Use the intended pool name in both tags.

```sh
aws apigatewayv2 create-api --region "$AWS_REGION" --name spotci-controller \
  --protocol-type HTTP --tags 'spotci:managed=true,spotci:pool=spotci'
```

Record the returned `ApiId` as `existing_controller_api_id` in the installation
configuration. GitHub requires an HTTPS webhook URL when registering the App.
Use the returned `ApiEndpoint` plus `/webhooks/github` with the helper:

```sh
python3 spotci-source/scripts/register-github-app.py --provider aws --org acme \
  --webhook-url https://API_ID.execute-api.us-east-1.amazonaws.com/webhooks/github \
  --secret-dir ./github-app --result ./github-app/app.json
```

Complete the browser flow, restrict the App to the intended private repository,
and record its App ID, installation ID and GitHub runner group ID. The installer
checks the reserved API and adopts it into Terraform. Keep the private key and
webhook secret protected until installation imports them into Secrets Manager.

Create an installation JSON configuration such as:

```json
{
  "account_id": "123456789012",
  "region": "us-east-1",
  "pool": "spotci",
  "existing_controller_api_id": "abc123def4",
  "github_org": "acme",
  "github_repository": "acme/private-repo",
  "github_app_id": "12345",
  "github_installation_id": 67890,
  "github_runner_group_id": 1,
  "operator_trusted_principal_arn": "arn:aws:iam::123456789012:role/MyOperator",
  "operator_email": "engineer@example.com",
  "max_capacity": 2,
  "instance_types": ["m6i.large", "m6a.large", "m5.large"],
  "budget_email": "engineer@example.com",
  "budget_limit_usd": 50
}
```

The budget sends alerts. Worker count is bounded by the configured maximum.
Public IPv4 addresses and encrypted EBS volumes are allocated only for active
workers. The retained AMI snapshots, Secrets Manager entries and usage-based
services contribute to the total bill. Use the [total-cost report](costs.md) to account for these costs and compare them with your current CI bill.

## Build a private worker AMI

After downloading and verifying the release, extract its signed contents using
the trusted source verifier. Run these commands from the working directory
containing `spotci-source/` and `spotci-aws-release/`.

```sh
python3 spotci-source/scripts/release.py extract-aws \
  --bundle ./spotci-aws-release --public-key spotci-source/release-key.pem \
  --fingerprint "$SPOTCI_RELEASE_KEY_FINGERPRINT" --destination ./verified-aws-release
```

Generate your own Ed25519 AMI signing key in a private local directory. This
key signs the AMI reference for your account and region. Keep the private key
protected and retain its public key and fingerprint for upgrades and rollback. Reuse your existing image signing key for subsequent AMI builds.

```sh
umask 077
mkdir -m 700 image-signing && openssl genpkey -algorithm ED25519 -out image-signing/ami-private-key.pem
openssl pkey -in image-signing/ami-private-key.pem -pubout \
  -out image-signing/ami-public-key.pem
openssl pkey -pubin -in image-signing/ami-public-key.pem -outform DER | \
  openssl dgst -sha256 -r | awk '{print $1}' > image-signing/ami-public-key.sha256
AMI_KEY_SHA256=$(cat image-signing/ami-public-key.sha256)
```

Use the AWS identity authorized to build resources in your intended account.
Choose an official Canonical Ubuntu Server 24.04 LTS x86-64 EBS-backed AMI
available in your selected AWS region. The builder checks the publisher
account, architecture, image state and image name. In the standard commercial
AWS partition, Canonical's publisher account is `099720109477`. See
[Canonical's image selection guide](https://ubuntu.com/aws/docs/aws-how-to/instances/find-ubuntu-images/).

List the eligible base images in the selected region.

```sh
aws ec2 describe-images --region "$AWS_REGION" --owners 099720109477 \
  --filters 'Name=name,Values=ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-amd64-server-*' \
    'Name=architecture,Values=x86_64' 'Name=root-device-type,Values=ebs' 'Name=state,Values=available' \
  --query 'reverse(sort_by(Images, &CreationDate))[:5].[ImageId,Name,CreationDate]' --output table
```

Verify your AWS account and select a specific AMI ID from the list. Record
that ID for subsequent builds. Replace the example ID below with the selected
image. The verified release contains the prebuilt worker bundle, so you can
build and sign the private AMI without compiling the worker locally.

```sh
BASE_AMI=ami-0123456789abcdef0
./verified-aws-release/image/aws/build.py \
  --account "$AWS_ACCOUNT_ID" --region "$AWS_REGION" --base-image "$BASE_AMI" \
  --release-bundle ./spotci-aws-release \
  --release-public-key spotci-source/release-key.pem \
  --release-fingerprint "$SPOTCI_RELEASE_KEY_FINGERPRINT" \
  --signing-key image-signing/ami-private-key.pem \
  --output ./ami-release --retain-ami
```

The builder writes a signed AMI reference to `ami-release/`. The retained
AMI and its snapshots remain billable until removed. See
[Build an AWS worker AMI](https://github.com/q32llc/spotci/tree/main/image/aws)
for build permissions, resumption and image retention.

## Verify and install

Run the matching CLI executable from the verified release (the example uses
Linux x86-64). Supply the signed AMI reference, the trusted public key for the
AMI builder, and a stable destination for the installation's Terraform state.

```sh
./verified-aws-release/bin/spotci-linux-amd64 install --provider aws \
  --config ./installation.json \
  --bundle ./spotci-aws-release --public-key spotci-source/release-key.pem \
  --fingerprint "$SPOTCI_RELEASE_KEY_FINGERPRINT" \
  --ami-reference ./ami-release --ami-public-key image-signing/ami-public-key.pem \
  --ami-fingerprint "$AMI_KEY_SHA256" \
  --destination ./installation-state \
  --github-key-file ./github-app/github-app-key.pem \
  --webhook-secret-file ./github-app/github-webhook-secret
```

The first invocation previews the Terraform plan. Add `--apply` to deploy.
The installer checks the selected account, instance type equivalence,
availability zones, quota, release signatures and image ownership.
It applies the foundation, populates empty secrets and applies the runtime
and worker infrastructure. If setup is interrupted, rerun with the same
destination and config. Terraform manages the existing resources and
populated secrets are preserved.

Keep the installation state directory private, durable and backed up. Use
the same directory for operations on the installation. Terraform applies
a state lock to its local state file.

The installer prints the webhook URL, controller URL, operator role and
gateway URL. Set the App webhook to the printed webhook URL, enable the
workflow job and workflow run events, then configure your workflow:

```yaml
runs-on: [self-hosted, spotci]
```

Use the operator role with the existing CLI or the printed gateway URL:

```sh
spotci --help
SPOTCI_URL=https://CONTROLLER_ENDPOINT spotci doctor --provider aws \
  --aws-region us-east-1 --aws-role arn:aws:iam::123456789012:role/spotci-operator
```

For remote MCP, use the gateway's `/mcp` endpoint and sign in to the configured
Cognito operator account. To access the console, open the gateway URL.

## Diagnostics and cost reporting

Export a scoped job archive without relying on a running console. Specify the
AWS account, state table, repository, installation ID, pool, job ID and time
window. The caller needs read access to the selected DynamoDB records.

```sh
spotci diagnostics collect --provider aws --source dynamodb \
  --aws-profile my-profile --aws-region us-east-1 --aws-table spotci-state \
  --project 123456789012 --installation-id 67890 --repository acme/private-repo \
  --pool spotci --job 123456 --since 2026-01-01T00:00:00Z \
  --until 2026-01-02T00:00:00Z --output diagnostics.zip
spotci diagnostics inspect --archive diagnostics.zip
```

See [total cost reporting](costs.md) for the AWS usage collector and cost worksheet.

## Upgrade, rollback and remove

Build or select a signed worker AMI matching the new release revision. Run the
same command using `upgrade` and the new release/AMI references, retaining the
installation state directory and configuration. Preview first, then add
`--apply`. New jobs use the updated launch template.

To roll back, use `rollback` with a previously verified release and its matching
AMI reference. Keep the former AMI available for rollback until the upgraded
installation has been verified. Both operations update the existing installation
through Terraform.

Run the same command using `uninstall` and an explicit retention policy:

- `--retention retain-data` removes the worker fleet and runtime, retaining
  foundation resources, job state, artifacts and secrets for later recovery.
- `--retention purge` removes these resources and immediately deletes managed
  secrets. The signed worker AMI, backing snapshots, external GitHub App and
  local installation records are independently managed and retained.

The command prints the Terraform plan. Add `--apply` to enact the selected
retention policy. After apply, it prints remaining Terraform-managed resources.

## Publish a signed release from source

A maintainer can package the immutable controller and gateway Lambda ZIPs,
Terraform, installer and CLI binaries from a committed revision:

```sh
python scripts/release.py pack-aws --version v1.0.0 --revision HEAD \
  --signing-key /path/to/release-private-key.pem --output ./spotci-aws-release
```

The publisher signs the archive and Lambda artifact digests. The installation
account separately signs its private worker AMI reference. Both are verified
before applying infrastructure.
