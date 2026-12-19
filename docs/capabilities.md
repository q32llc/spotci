# Google Cloud and AWS capabilities

Both installation paths run private GitHub Actions workflows in infrastructure you control. SpotCI uses a consistent workflow label and job model across clouds, with cloud-specific installation and identity settings.

Private GitHub Actions jobs run on disposable Spot VMs on both providers. Workers return to zero after jobs finish. Use the tables below to choose the installation and execution features appropriate for your workload.

## Installation and execution

| Capability | Google Cloud | AWS |
| --- | --- | --- |
| Installation | [Source](https://github.com/q32llc/spotci/blob/main/docs/install.md) or [signed release](https://github.com/q32llc/spotci/blob/main/docs/release-install.md) | [Signed AWS release](https://github.com/q32llc/spotci/blob/main/docs/aws-install.md) and verified worker AMI in your account and region |
| GitHub admission | Customer-owned GitHub App and runner group restricted to the selected private repository | Same |
| Worker architecture | Linux x86-64 | Linux x86-64 |
| Disposable workers | Compute Engine Spot VMs | EC2 Spot instances, with encrypted root volumes removed at termination |
| Idle worker capacity | Zero by default | Zero |
| Worker limit | Configurable from 1 to 20, subject to quota | Configurable from 1 to 20, subject to quota |
| Worker shapes | Supported adaptive E2 catalog, with a default size and configured cost rates | A single configured vCPU/memory shape. Eligible EC2 instance types must be equivalent and support x86-64 |
| Geographic placement | A single region by default, with an optional second region and aggregate capacity limit | A single AWS region, with at least two availability zones and Spot allocation across eligible types |
| Compute purchase mode | Spot-only | Spot-only |
| Adaptive worker sizing | Included with workload measurements and supported operator sizing controls | Fixed shape in the standard AWS installer |
| Speculative prewarming | Opt-in, with a configured spending allowance | Unavailable in the standard AWS installer |
| Shared container pools | Opt-in for approved private workflows. See [executor configuration](https://github.com/q32llc/spotci/blob/main/docs/executors.md) | Unavailable |
| Rootless Docker on disposable VMs | Supported | Included in the worker AMI |

AWS jobs may wait for Spot capacity. Configure eligible equivalent instance types that are available in multiple availability zones in the selected region and confirm sufficient EC2 Spot quota before installation.

## Operator interfaces

| Capability | Google Cloud | AWS |
| --- | --- | --- |
| CLI authentication | Google identity through the installation's IAP-protected console | AWS IAM with the configured profile or authorized operator role and region |
| Local MCP | Stdio server through the CLI and configured Google identity | Stdio server through the CLI and authorized AWS IAM credentials |
| Browser console | Google sign-in through IAP | Cognito sign-in through the installation's gateway |
| Remote MCP | Optional Google OAuth endpoint | Cognito OAuth endpoint at the installation's gateway |
| Jobs, timelines and queue diagnosis | Shared job, runner and pool inspection interfaces | Shared inspection interfaces for the configured EC2 fleet |
| Runner parity | Compare Compute Engine workers, configured container slots and GitHub registrations | Compare EC2 workers and GitHub registrations |
| Operator actions | Preview and confirm capacity changes, pause/resume, runner drain, workflow cancellation and supported sizing or container-slot changes | Shared preview and confirmation interfaces for capacity changes, pause/resume, runner drain and workflow cancellation |
| Scoped offline diagnostics | Collect from Datastore and inspect or regenerate archives locally | Collect from DynamoDB and inspect or regenerate archives locally |
| Release lifecycle | Verified release installation, upgrade, rollback and teardown with explicit retention choices | Signed release installation, upgrade, rollback and teardown commands with explicit retention choices |

The [agent connection guide](agent/README.md) explains each provider's identity settings. Agents should inspect the configured fleet and available operations before suggesting a provider-specific change.

## Cost reporting

| Capability | Google Cloud | AWS |
| --- | --- | --- |
| Worker cost estimates | Configured regional worker-hour rates include allocated disk and network-address cost | Price actual instance types, runtime and allocated EBS and IPv4 resources using applicable regional rates |
| Whole-installation cost worksheet | The offline cost report accepts a custom worksheet of billing and usage inputs | AWS-specific worksheet, read-only usage collector and offline cost report |

Calculate costs using the same workload on each provider. Include successful and failed attempts, boot and retirement time, disk and address usage, retained images, supporting cloud services, data transfer and operator time. Zero idle workers may still leave recurring infrastructure costs.

See the [cost guide](costs.md) for measurement, rates and monthly cost comparisons. Use the estimate as a starting point and review actual billing before claiming savings.
