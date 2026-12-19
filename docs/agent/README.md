# Connect a SpotCI agent

Open **Connect agent** in your installation's console and copy its generated URL or client configuration. For a remote client that supports Streamable HTTP and MCP OAuth, add that URL as an MCP server and sign in with your authorized installation identity.

Choose the identity and local connection settings for your provider. See the [provider capability matrix](https://github.com/q32llc/spotci/blob/main/docs/capabilities.md) for supported operations.

## Google Cloud

For a local Google Cloud client, sign in with your installation's Google OAuth client using [CLI authentication](../job-lookup.md), or use an existing authorized gcloud identity. Create an installation profile in your config directory (usually ~/.config/spotci/profiles/dev.json).

```json
{"url":"https://ci.example.org","account":"you@example.org","auth_file":"/home/you/.config/spotci/operator-credentials.json"}
```

Use your actual installation URL, account and absolute path to the local credential file created by `spotci auth login`. Omit `auth_file` when using an authorized gcloud identity. The profile selects the account without modifying gcloud's global configuration.

Check the selected identity:

```sh
spotci whoami --profile dev
spotci doctor --profile dev
```

For Claude Desktop or another stdio client, add:

```json
{"mcpServers":{"spotci":{"command":"spotci","args":["mcp","serve","--stdio","--profile","dev"]}}}
```

For Codex CLI:

```sh
codex mcp add spotci -- spotci mcp serve --stdio --profile dev
```

## AWS

For local CLI and MCP access, authenticate your AWS profile for the intended account (for example, with AWS IAM Identity Center if your profile uses it). Use the controller URL and region printed by the installer. The `--aws-profile` option selects an AWS credentials profile.

```sh
spotci whoami --provider aws --url https://CONTROLLER_ENDPOINT --aws-region us-east-1 --aws-profile dev
spotci doctor --provider aws --url https://CONTROLLER_ENDPOINT --aws-region us-east-1 --aws-profile dev
codex mcp add spotci -- spotci mcp serve --stdio --provider aws --url https://CONTROLLER_ENDPOINT --aws-region us-east-1 --aws-profile dev
```

Add `--aws-role ROLE_ARN` when your AWS profile needs to assume the dedicated SpotCI operator role. For the browser and remote MCP, use the gateway URL and authorized Cognito account configured during installation. See the [AWS installation guide](https://github.com/q32llc/spotci/blob/main/docs/aws-install.md).

Local CLI and MCP requests use the authenticated AWS controller endpoint. Use the AWS provider, URL, region and identity flags for subsequent CLI commands as well.

## Diagnose a queue

Ask “Why is my oldest job waiting?” Compare the reported waiting job with the console Overview or `spotci jobs explain` using the corresponding provider and identity settings. A failed identity check requires selecting the correct profile or signing in again. Stale observations and missing lifecycle events must be reported explicitly.

Ask “Do my runners match across GitHub, SpotCI and the cloud?” Run `spotci doctor --json` or call the MCP `doctor` tool. Review `runner_parity.status`, the observation age and the exact discrepancies. Treat partial or stale inventory as unknown and investigate unmatched registrations before changing capacity.

## Confirm operator actions

Remote agents use the read and write permissions of the selected identity. An operator can reconnect with the `spotci.write` scope and the installation's consent flow for changes. Viewers can inspect queue and audit history.

A temporary limit increase can be previewed and then confirmed from the console or CLI. For example, with an authorized operator profile and the appropriate pool:

```sh
spotci operations preview scale_pool default --limit 2 --duration-seconds 60 --profile dev
```

Review the returned intent, affected jobs and expiry. To apply it, substitute its ID and a unique retry key:

```sh
spotci operations commit INTENT_ID --idempotency-key MY_RETRY_KEY --confirm --profile dev
spotci operations get INTENT_ID --profile dev
spotci audit list --profile dev
```

Keep the same retry key after an uncertain response. An agent can use the equivalent `scale_pool` preview and `commit_operation` tools. Other preview tools are `pause_pool`, `resume_pool`, `drain_runner` (specify the worker generation), and `cancel_run` (specify the entire workflow run ID). Google Cloud installations with shared container execution can also use `stop_slot` (specify the exact shared container slot ID and generation). Review and explicitly confirm each proposed action.

## Inspect automatic worker sizing on Google Cloud

The Google Cloud installer configures adaptive sizing. The standard AWS installer chooses a fixed vCPU/memory shape that may include equivalent x86-64 instance types.

Open a job's **Worker sizing** section to see its requested and actual worker, the reason and evidence for the decision, measured CPU and memory, estimated cost, and the next decision for comparable jobs.

```sh
spotci jobs sizing JOB_ID --profile dev
```

For machine-readable details, add `--json` or use the MCP `get_sizing` tool. Use `spotci pools get POOL_ID` to inspect the configured worker sizes. If an authorized operator needs to pin a size, undo the last sizing change, or restore automatic sizing, preview the change for an observed job's workload:

```sh
spotci operations preview pin_size JOB_ID --size SIZE_ID --profile dev
spotci operations preview undo_size JOB_ID --profile dev
spotci operations preview auto_size JOB_ID --profile dev
```

Review the returned decision and affected scope before confirming the selected intent. Existing running jobs continue using their current workers. Future allocations follow the confirmed workload policy.

## Inspect regional placement on Google Cloud

Google Cloud installations can optionally enable a second region. An unchanged workflow can use either permitted location when preferred capacity is occupied or unavailable. To keep a job in a selected logical location, use its additional runner label:

```yaml
runs-on: [self-hosted, spotci, spotci-region-primary]
```

Use `spotci-region-secondary` to restrict a job to the configured second location. A restricted job remains queued when that location has no permitted capacity. Check the console's regional placement evidence, `spotci jobs explain JOB_ID`, or MCP `explain_job` and `get_pool`.

AWS installations use a single region across multiple availability zones.

## Review CI costs

Compare your current CI bill with total installation costs, including failed attempts, VM startup time, disk and retained image storage, network costs, supporting services and operator time. For AWS, generate the cost worksheet using the CLI and then fill in billing and usage inputs.

```sh
spotci costs template --provider aws --region us-east-1 > costs.json
spotci costs report --input costs.json --json
```

The report preserves unknown quantities and missing rates. For the full usage collector and an explanation of estimates and billed amounts, see the [cost guide](https://github.com/q32llc/spotci/blob/main/docs/costs.md).
