<img src="spotci.png" width="88" alt="SpotCI dog with a cobalt eye patch">

# SpotCI

Run GitHub Actions on disposable Google Cloud Spot VMs in your own project. Follow a job from the GitHub queue to the worker that picked it up, and ask your agent to investigate delays against the same evidence you see in the console.

**Design stage.** The first release will target one private repository, one regional pool, and one job per VM. The examples in the [operator and agent specification](SPEC.md) describe planned behavior.

[Agent build queue](AGENTS.md)

## Open-source scope

Start with one workflow label. SpotCI will learn how much capacity your jobs need, explain its choices, and let you override them. Adaptive sizing and prewarming are part of the free core.

This repository owns the installer and Terraform, controller, worker image and supervisor, console, CLI, versioned API, MCP server and client setup, recovery, diagnostics, metrics, local audit history, and release tooling. Basic access control, safe operations and every single-installation agent capability belong here. The core must build, install, upgrade, and run independently with public dependencies and customer-owned credentials.

Enterprise extensions can coordinate multiple installations, enforce organization-wide policies, manage approvals and export compliance records. They consume published interfaces. Core releases require no enterprise service, entitlement check, or vendor account.

## License

[Apache License 2.0](LICENSE)

## Install

Phase C1 currently targets one selected private repository and a single disposable Spot VM at a time. Use a dedicated Google Cloud project with billing enabled, a region and zone with compute quota, and a GitHub organization where you can manage a GitHub App and runner group.

Use Go 1.26+, Terraform 1.8+, gcloud, Git, jq and Python 3. Authenticate gcloud and its Application Default Credentials as the intended project administrator. Verify the target project and billing identity before continuing.

Create the independent deployment foundation from a checkout of the trusted revision:

```sh
make bootstrap PROJECT=my-ci-project REGION=us-central1 FOUNDATION_ONLY=1
```

Create a private organization-owned GitHub App with a `workflow_job` webhook, Actions read permission on the selected repository, and organization Self-hosted runners write permission. Its webhook URL will be `https://spotci-webhook-PROJECT_NUMBER.REGION.run.app/webhooks/github`. Create a runner group restricted to the selected private repository and disallow public repositories. Install the App on that repository, then record the App ID, installation ID and group ID.

Store the App PEM and webhook secret directly in the foundation's Secret Manager secrets. Supply secret bytes via protected local files or stdin. Keep credentials out of the checkout and Terraform configuration.

```sh
gcloud secrets versions add spotci-github-app-key --project=my-ci-project --data-file=/path/to/app.pem
gcloud secrets versions add spotci-github-webhook-secret --project=my-ci-project --data-file=/path/to/webhook-secret
```

Deploy the selected revision using the same bootstrap command used for manual recovery:

```sh
make bootstrap PROJECT=my-ci-project REGION=us-central1 ZONE=us-central1-a \
  GITHUB_ORG=my-org GITHUB_REPOSITORY=my-org/private-repo \
  GITHUB_APP_ID=123 GITHUB_INSTALLATION_ID=456 GITHUB_RUNNER_GROUP_ID=789 \
  VIEWER_MEMBER=user:operator@example.com
```

The bootstrap tests the revision, builds a digest-pinned service image and immutable runner image, applies Terraform, checks Cloud Run readiness and saves a release manifest in the project state bucket. The first IAP configuration in a project outside a Google Cloud organization may require initial OAuth setup through Cloud Console. Use `IAP_INITIAL_SETUP=1` on the first bootstrap to deploy the IAM-private console, then enable IAP through Cloud Console and rerun bootstrap normally. Create a project-owned Google Web OAuth client, configure the IAP redirect URI `https://iap.googleapis.com/v1/oauth/clientIds/CLIENT_ID:handleRedirect`, and add `http://127.0.0.1:8765/callback` for local operator login. Configure IAP with the client ID and secret through [Google's custom OAuth client setup](https://cloud.google.com/run/docs/securing/identity-aware-proxy-cloud-run). Keep the client secret in a protected local file and IAP configuration. Use the printed console URL for job lookup.

Adaptive sizing starts from the default E2 shape and learns from completed worker measurements. All worker groups start at zero. Optional installation inputs are `MACHINE_TYPE` (default `e2-standard-2`), `SPOTCI_PREWARM_BUDGET_MICROS` (monthly speculative allowance, default zero), and `SPOTCI_PREWARM_MINUTES` (maximum warm window, default five when enabled). Estimated Iowa Spot worker rates include the boot disk and external IPv4 address. For other regions or updated rates, set `SPOTCI_SIZE_RATES` to a JSON map of verified shape names and total hourly micro-USD estimates. Unknown rates disable cost-driven downsizing and warm allocations. Actual charges vary.


Run a workflow with the label:

```yaml
jobs:
  smoke:
    runs-on: [self-hosted, spotci]
    steps:
      - run: echo "Hello from a disposable SpotCI worker"
```

Set `SPOTCI_URL` to the authenticated console origin. Use `make build` to compile the CLI. The job detail URL is `/jobs/<GitHub job ID>`.

```sh
bin/spotci auth login --client-id-file /path/to/web-client.json
bin/spotci jobs get 123456 --json
bin/spotci mcp serve --stdio
```

The CLI and local MCP server automatically refresh the saved operator identity credential. Login requests only `openid` and `email` scopes. The credential is owner-only and remains local. See [job lookup and operator authentication](docs/job-lookup.md). Automated CI uses GitHub App installation tokens and workload identity federation independently of operator login.

To enable remote MCP, configure a Google Web OAuth client with the exact HTTPS callback `https://spotci-mcp-PROJECT_NUMBER.REGION.run.app/oauth/google/callback`. Store its downloaded Web client JSON as an enabled version of `spotci-mcp-google-oauth-client` in the project's Secret Manager. Run bootstrap with `ENABLE_REMOTE_MCP=1`; it prints the installation's MCP URL. The console's **Connect agent** page provides local and remote configuration. Remote sign-in requires the Google user configured for the installation. See the [agent connection guide](docs/agent/README.md).

Keep the runner pool at zero when idle. The foundation retains the state and build buckets, registry, database, secrets and identities. Set a project-scoped billing budget and verify quota and idle costs before provisioning. Review the Terraform plan and the printed target before each deployment.

### GitHub App registration helper

The manifest flow can generate the App's credentials and upload them directly to Secret Manager. After the foundation step, run the helper with an authenticated `gh` CLI and the explicit project and organization. Open the printed loopback URL, authorize the App and install it only on the selected private repository.

```sh
python3 scripts/register-github-app.py --project my-ci-project --org my-org \
  --webhook-url https://spotci-webhook-PROJECT_NUMBER.us-central1.run.app/webhooks/github \
  --result /tmp/spotci-app.json
```

The result file contains the App ID and slug. To configure the independent hosted recovery identity, run `scripts/setup-recovery.sh` with `PROJECT` and `GITHUB_REPOSITORY` set, then configure the private workflow environment with the printed provider and service account.

## Job executors

See [disposable VM and opt-in container execution](docs/executors.md) for executor requirements, isolated Docker builds and shared host configuration.
