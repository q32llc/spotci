<img src="spotci.png" width="88" alt="SpotCI">

# SpotCI

**Run GitHub Actions on Google Cloud for less.**

SpotCI is a free, open-source runner manager for Google Cloud. It starts discounted Spot VMs when your builds need them, retires them after jobs finish and scales to zero when CI is idle. Your code runs in your own cloud project.

[Install SpotCI](#install) · [Connect your agent](#manage-ci-with-your-agent) · [Estimate savings](https://spotci.dev/#savings)

## Why SpotCI?

- **Lower CI costs.** Use Spot pricing, adaptive worker sizing and optional container execution. Pay Google Cloud directly.
- **Keep control of your builds.** Use your own GitHub App, cloud project and permissions. The default runner is a disposable VM for each job.
- **Manage CI with your agent.** Inspect jobs, diagnose queues, investigate interruptions, review sizing and apply authorized changes with the CLI or MCP.
- **Free at any scale.** Apache 2.0 licensed, with no software subscription or vendor account required.

## Install

You need a Google Cloud project with billing enabled and a GitHub organization where you can manage a private repository, GitHub App and runner group. Follow the [step-by-step installation guide](docs/install.md) to deploy from source. It covers cloud setup, permissions, GitHub registration and the authenticated console.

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

Run the workflow in GitHub Actions, then open your SpotCI console to see its status, worker and timeline. The runner retires when the job completes.

## Manage CI with your agent

Give your coding agent the [SpotCI agent guide](docs/agent/agents.txt) and ask it to review your CI spending, assess whether self-hosting is worthwhile, and help you get started.

Already running SpotCI? Open **Connect agent** in your console to set up MCP, or use the CLI:

```sh
spotci whoami --json
spotci doctor --json
spotci fleet --json
spotci jobs explain --json
spotci jobs sizing JOB_ID --json
```

The CLI and MCP can inspect jobs, explain queues, review worker sizing, collect diagnostics and manage capacity with an authorized operator. See [agent setup](docs/agent/README.md) and [CLI authentication](docs/job-lookup.md).

## Documentation

- [Install SpotCI from source](docs/install.md)
- [Connect an agent and operate CI](docs/agent/README.md)
- [Inspect jobs and authenticate the CLI](docs/job-lookup.md)
- [Estimate and measure total CI costs](docs/costs.md)
- [Add a runner provider](docs/providers.md)
- [Disposable VMs and isolated container execution](docs/executors.md)
- [Signed release format, upgrades, rollback and diagnostics](docs/release-install.md)

## License

[Apache License 2.0](LICENSE)
