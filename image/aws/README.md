# Build an AWS worker AMI

Build a private SpotCI worker image in the account and region where it will run.
The image is tied to a committed SpotCI revision, a pinned Canonical Ubuntu
24.04 x86-64 base AMI and the SHA-256 of the provisioned runner bundle.

Use an AWS CLI session with temporary deployment-role credentials. The
publisher needs access to EC2 image and instance lifecycle operations and
temporary VPC and S3 resources. Supply an explicit base AMI ID. The builder
creates an outbound-only VPC, subnet, internet gateway, route table, security
group and private S3 bucket when those are omitted.

From the core checkout:

```sh
image/aws/build.py \
  --account 123456789012 --region us-east-1 \
  --base-image ami-0123456789abcdef0 \
  --revision HEAD --signing-key /path/to/image-private-key.pem \
  --output /path/to/aws-image-release --retain-ami
```

The verified AWS release includes the prebuilt worker bundle and startup
script. Build from it without a Go compiler or source checkout by running:

```sh
./verified-aws-release/image/aws/build.py \
  --account 123456789012 --region us-east-1 \
  --base-image ami-0123456789abcdef0 \
  --release-bundle ./spotci-aws-release \
  --release-public-key ./release-key.pem --release-fingerprint RELEASE_KEY_SHA256 \
  --signing-key /path/to/image-private-key.pem \
  --output ./aws-image-release --retain-ami
```

The builder verifies the original release archive signature, archive digest,
worker bundle digest and startup script digest before using the packaged
revision. To reuse an existing network, specify both `--subnet` and
`--security-group`. Add `--bucket` to reuse an existing private build bucket.
The builder verifies ownership and rejects a security group with inbound rules.

The builder starts a temporary on-demand EC2 instance with a 20 GiB
encrypted EBS volume. It grants the instance no IAM profile or SSH key.
The instance downloads the checksummed runner bundle via a short-lived
presigned S3 URL. Provisioning uses the same runner version, supervisor, and
rootless Docker rules as the Google Cloud image. The publisher captures the
AMI only after the builder stops and publishes its matching success marker.
The builder instance, uploaded bundle, and builder-owned temporary network and
bucket are deleted afterward. The retained AMI and its backing snapshots remain
billable until removed. To validate the build without retaining an AMI, use
`--discard-ami`.

If an interrupted build leaves temporary resources, repeat the command with
`--resume` and the same arguments and output directory. The durable journal
identifies resources owned by that attempt. The builder completes cleanup and
retries an unfinished build, or reuses a verified signed AMI from a completed
build.

Generate and retain a customer-owned Ed25519 image signing key as described in the [AWS installation guide](https://github.com/q32llc/spotci/blob/main/docs/aws-install.md). The release publisher signs the distributed software, and your image signing key signs the private AMI reference. The output directory
contains `ami-reference.json` and its detached signature `ami-reference.sig`.
Before using the image, verify the signature, exact revision and account,
and that EC2 reports the matching private AMI as available:

```sh
python image/aws/verify.py --bundle /path/to/aws-image-release \
  --public-key /path/to/image-public-key.pem \
  --fingerprint AMI_KEY_SHA256 \
  --account 123456789012 --region us-east-1 \
  --revision COMMIT_SHA
```

The launch template must require IMDSv2 with hop limit 1, and disable the
IPv6 metadata endpoint. Attach only the worker instance profile, whose
IAM trust principal is the EC2 service and whose permissions are limited
to the worker IAM-authenticated API Gateway route. Run worker configuration
as root through instance user data before starting the baked supervisor:

```sh
install -d -m 0700 /etc/spotci
cat >/etc/spotci/worker.env <<'ENV'
SPOTCI_WORKER_PROVIDER=aws
SPOTCI_CONTROLLER_URL=https://example.execute-api.us-east-1.amazonaws.com
SPOTCI_CONTROLLER_REGION=us-east-1
ENV
chmod 0600 /etc/spotci/worker.env
systemctl enable --now spotci-supervisor.service
```

The supervisor uses the EC2 instance identity document, temporary instance
profile credentials and SigV4 authentication. The controller takes the
verified role session identity from API Gateway, checks it against its
worker role allowlist and verifies the instance and generation in the
fleet. The job runs under an unprivileged account and its mapped rootless
container UIDs. The isolation service rejects access to IPv4 link-local
metadata and both cloud IPv6 metadata endpoints before the runner starts.
