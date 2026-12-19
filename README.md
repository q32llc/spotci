<img src="spotci.png" width="88" alt="SpotCI">

# SpotCI

**Run GitHub Actions on your own cloud for less.**

SpotCI is a free, open-source runner manager for Google Cloud and AWS. It starts discounted Spot VMs when your builds need them, retires them after jobs finish and scales worker capacity to zero when CI is idle. Your code runs in your own cloud project or account.

[Install SpotCI](#install) · [Connect your agent](#manage-ci-with-your-agent) · [Compare CI costs](docs/costs.md)

## Why SpotCI?

- **Lower CI costs.** Use Spot pricing and disposable workers. Google Cloud also supports adaptive worker sizing and optional shared container execution.
- **Keep control of your builds.** Use your own GitHub App, cloud account and permissions. The default runner is a disposable VM for each job.
- **Manage CI with your agent.** Inspect jobs, diagnose queues and review the available operator actions through the console, CLI or MCP.
- **Free to self-host.** Apache 2.0 licensed, with no software subscription or SpotCI account required. Pay your cloud provider directly.

## Install

Choose the cloud account or project where your runners should execute. Both installation paths require billing, available Spot compute capacity and a GitHub organization where you can manage a private repository, GitHub App and runner group.

[Download and verify a signed release](docs/download.md) from the [SpotCI releases page](https://github.com/q32llc/spotci/releases).

| Provider | Installation |
| --- | --- |
| Google Cloud | [Install from source](docs/install.md) or [install from a signed release](docs/release-install.md). |
| AWS | [Install from a signed AWS release](docs/aws-install.md), using a matching, verified worker AMI in your AWS account. Start with a single region and equivalent x86-64 instance types across availability zones. |

See the [provider capability matrix](docs/capabilities.md) for the available features.

Once installed, change a workflow's runner label:

```yaml
name: SpotCI example
on: workflow_dispatch
jobs:
  hello:
    runs-on: [self-hosted, spotci]
    steps:
      - run: echo "Hello from SpotCI"
```

Run the workflow in GitHub Actions, then inspect its job status, worker and timeline in SpotCI. The disposable worker retires after the job completes.

## Manage CI with your agent

Give your coding agent the [SpotCI agent guide](docs/agent/agents.txt) and ask it to review your CI spending, assess whether self-hosting is worthwhile, and help you get started.

Already running SpotCI? Follow the [agent setup guide](docs/agent/README.md) to connect the CLI or MCP to your installation using its configured identity. Google Cloud uses Google sign-in. AWS supports IAM-authenticated local tools and provides a Cognito sign-in path for the console and remote MCP.

With your installation's URL and identity settings configured:

```sh
spotci whoami --json
spotci doctor --json
spotci fleet --json
spotci jobs explain --json
```

These commands inspect jobs and queue state. For an authorized operator, the CLI and MCP can also preview and commit supported capacity and workload changes. See the [provider capability matrix](docs/capabilities.md) and [agent setup](docs/agent/README.md).

## Estimate your CI costs

Compare your current CI bill with the projected total cost of your cloud installation. Include job execution, failed attempts, boot and retirement time, supporting cloud services, storage, networking and operator time. A fleet at zero workers can still incur supporting infrastructure costs.

The [cost guide](docs/costs.md) explains the AWS usage worksheet, collector and offline cost report. Use actual cloud billing data and regional prices when available.

## Documentation

- [Download and verify signed releases](docs/download.md)
- [Provider capability matrix](docs/capabilities.md)
- [Install in Google Cloud from source](docs/install.md)
- [Install in Google Cloud from a signed release](docs/release-install.md)
- [Install in AWS](docs/aws-install.md)
- [Connect an agent and operate CI](docs/agent/README.md)
- [Inspect jobs and authenticate the Google Cloud CLI](docs/job-lookup.md)
- [Estimate and measure total CI costs](docs/costs.md)
- [Google Cloud disposable VMs and isolated container execution](docs/executors.md)

## License

[Apache License 2.0](LICENSE)
