# Connect a SpotCI agent

Open **Connect agent** in your installation's console and copy its generated URL or client configuration. For a remote client that supports Streamable HTTP and MCP OAuth, add that URL as an MCP server and sign in with your authorized installation identity.

For a local Google Cloud client, first sign in with gcloud, then create an installation profile in your config directory (usually ~/.config/spotci/profiles/dev.json).

```json
{"url":"https://ci.example.org","account":"you@example.org"}
```

Use your actual installation URL and account. This profile selects a gcloud account without modifying its global configuration. Existing SpotCI operator credentials can be selected with an optional auth_file field.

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

For an AWS installation, authenticate your AWS CLI with the authorized role
or profile. Use the controller URL and region printed by the installer.

```sh
spotci whoami --provider aws --url https://CONTROLLER_ENDPOINT --aws-region us-east-1 --aws-profile dev
spotci doctor --provider aws --url https://CONTROLLER_ENDPOINT --aws-region us-east-1 --aws-profile dev
codex mcp add spotci -- spotci mcp serve --stdio --provider aws --url https://CONTROLLER_ENDPOINT --aws-region us-east-1 --aws-profile dev
```

Add `--aws-role ROLE_ARN` when your AWS profile needs to assume the dedicated
SpotCI operator role. See the [AWS installation guide](../aws-install.md).

Ask “Why is my oldest job waiting?” The agent should identify the same waiting job as the console Overview and `spotci jobs explain --profile dev`. A failed identity check requires selecting the correct profile or signing in again. Stale observations and missing lifecycle events must be reported explicitly.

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

Keep the same retry key after an uncertain response. An agent can use the equivalent `scale_pool` preview and `commit_operation` tools. Other preview tools are `pause_pool`, `resume_pool`, `drain_runner` (specify the worker generation), `stop_slot` (specify the exact shared container slot ID and generation), and `cancel_run` (specify the entire workflow run ID). Review and explicitly confirm each proposed action.

## Inspect automatic worker sizing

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

## Inspect regional placement

Installations can optionally enable a second location. An unchanged workflow can use either permitted location when preferred capacity is occupied or unavailable. To keep a job in a selected logical location, use its additional runner label:

```yaml
runs-on: [self-hosted, spotci, spotci-region-primary]
```

Use `spotci-region-secondary` to restrict a job to the configured second location. A restricted job remains queued when that location has no permitted capacity. Check the console's regional placement evidence, `spotci jobs explain JOB_ID`, or MCP `explain_job` and `get_pool`.
