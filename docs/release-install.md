# Install SpotCI from a signed release

SpotCI runs in your own Google Cloud project. Use a dedicated project with billing enabled, a region and zone with compute quota, and a GitHub organization where you can manage a GitHub App and runner group. Install Terraform 1.8+, gcloud, Python 3.12+, jq and OpenSSL 3. Authenticate gcloud and Application Default Credentials with your own project administrator identity.

## Verify the release

Obtain the three release files (`manifest.json`, `manifest.sig` and `spotci.tar.gz`) from the official release publication. Obtain `scripts/release.py`, `release-key.pem`, and `release-key.sha256` independently through the trusted SpotCI source repository and confirm the SHA-256 fingerprint of the release key through the release publisher's authenticated announcement. Keep that fingerprint pinned in your deployment configuration. If the key rotates, verify the replacement fingerprint independently before accepting new releases.

With your trusted verifier and public key in the current directory, verify the release without running its contents:

```sh
python3 release.py verify --bundle ./download --public-key release-key.pem \
  --fingerprint "$SPOTCI_RELEASE_KEY_FINGERPRINT"
```

Verification authenticates the manifest, checks the full archive digest and validates the service image digest and runner image identity. The release contains ready-to-run CLI executables, Terraform and installation scripts. It requires no SpotCI service account or enterprise entitlement.

## Create the foundation

Set `FOUNDATION_ONLY=1` for the initial setup, choose the project and region explicitly, and run the trusted verifier:

```sh
FOUNDATION_ONLY=1 python3 release.py install --bundle ./download \
  --public-key release-key.pem --fingerprint "$SPOTCI_RELEASE_KEY_FINGERPRINT" \
  --project my-ci-project --region us-central1 --destination ./spotci-foundation
```

The command verifies the downloaded package before executing its installation scripts. If setup is interrupted, rerun with a new empty destination and the same project and region. Terraform resumes from the remote project state.

Create a private organization-owned GitHub App with a `workflow_job` webhook, Actions write permission on the selected repository for recovery and cancellation, and organization self-hosted runners write permission. Optional repository Contents read permission lets sizing reuse verified workflow-file identities across source commits; without it, sizing uses the exact commit. Its webhook URL will be `https://spotci-webhook-PROJECT_NUMBER.REGION.run.app/webhooks/github`. Install the App on the selected private repository. Create a runner group restricted to that repository and disallow public repositories. Record the App ID, installation ID and group ID. The released `scripts/register-github-app.py` helper can create the App and upload its generated credentials to your project.

Store the App PEM and webhook secret directly in your project's Secret Manager:

```sh
gcloud secrets versions add spotci-github-app-key --project=my-ci-project --data-file=/path/to/app.pem
gcloud secrets versions add spotci-github-webhook-secret --project=my-ci-project --data-file=/path/to/webhook-secret
```

## Start SpotCI

The publisher must grant public read access to the signed service image and runner image. Configure your GitHub installation and operator identity, then deploy from the same verified release:

```sh
ZONE=us-central1-a GITHUB_ORG=my-org GITHUB_REPOSITORY=my-org/private-repo \
GITHUB_APP_ID=123 GITHUB_INSTALLATION_ID=456 GITHUB_RUNNER_GROUP_ID=789 \
OPERATOR_MEMBER=user:operator@example.com VIEWER_MEMBER=user:operator@example.com \
python3 release.py install --bundle ./download \
  --public-key release-key.pem --fingerprint "$SPOTCI_RELEASE_KEY_FINGERPRINT" \
  --project my-ci-project --region us-central1 --destination ./spotci-installed
```

For the first project, Google Cloud may require OAuth consent setup through Cloud Console. Set `IAP_INITIAL_SETUP=1` if needed, complete Identity-Aware Proxy setup, then repeat the install without that setting. Use a new empty destination for each run. The console URL is printed with the deployment outputs.

Run a workflow with `runs-on: [self-hosted, spotci]`; open the console to see the job timeline. Choose the executable under `bin/` that matches your operating system and architecture, and copy it to a location on your `PATH` named `spotci`. Set `SPOTCI_URL` to your console origin. For delegated access, set `OPERATOR_MEMBER` to the primary operator and use `ADDITIONAL_OPERATOR_MEMBERS` and `ADDITIONAL_VIEWER_MEMBERS` as JSON arrays of explicit Google user members. For example, `ADDITIONAL_OPERATOR_MEMBERS='["user:operator@example.com"]'`. Each user signs in using their own identity, and operation audit entries record that identity. See [job lookup and operator authentication](docs/job-lookup.md).

## Upgrade and rollback

Download the desired signed release and verify it against your pinned release key. Repeat the installation command using `upgrade` and a fresh empty destination. The bootstrap reuses the installation settings saved in Terraform state unless explicitly overridden, including capacity, machine types, verified hourly rates, optional warm allowance and delegated identities. It applies the signed images, checks Cloud Run readiness and records the healthy revision and private installation settings in the installation state bucket. Existing worker instances use opportunistic instance-template updates. If readiness fails, bootstrap restores the previously recorded healthy images. To explicitly roll back, run the same command with `rollback` and the previous signed release bundle.

## Uninstall

Stop submitting workflows and let active workers finish. Use the currently installed signed release. Teardown checks all worker size groups and pending capacity; opted-in warm spending is disabled before the idle check. Choose `--retention foundation` to remove the runtime and preserve foundation resources for reinstall, or `--retention archive` to additionally remove the worker network and reconciliation queue. Both options retain the installation databases, history/build/state buckets, secrets and registry so you can inspect or retrieve data after uninstalling. The command reports retained resources. Revoke the GitHub App installation manually if retiring it permanently.

```sh
python3 release.py uninstall --bundle ./download --public-key release-key.pem \
  --fingerprint "$SPOTCI_RELEASE_KEY_FINGERPRINT" --project my-ci-project \
  --region us-central1 --destination ./spotci-uninstall --retention archive
```

## Collect diagnostics offline

Use your project's Google Application Default Credentials with Datastore read permission to collect a single job, even if the console and controller are unavailable. Select the project, GitHub installation, repository, job and time interval explicitly. The collection performs a single scoped job lookup and exports structured lifecycle evidence. It omits job names, references, raw event details, credentials, logs and unrelated jobs.

```sh
spotci diagnostics collect --source datastore --project my-ci-project \
  --installation-id 456 --repository my-org/private-repo --job 123456 \
  --since 2026-12-17T00:00:00Z --until 2026-12-17T12:00:00Z \
  --output incident.zip
spotci diagnostics inspect --archive incident.zip
spotci diagnostics regenerate --archive incident.zip --exclude job.json \
  --output reviewed-incident.zip
spotci diagnostics inspect --archive reviewed-incident.zip
```

Use `--source api --url https://YOUR-CONSOLE` to collect through the authenticated console when it is available. Each archive contains a versioned manifest describing the selected scope, source, file names, lengths and checksums. Inspection verifies the manifest and displays the contents and whole-archive SHA-256. Regeneration creates a new local private file with a new checksum. You can repeat `--exclude` to remove files at collection or regeneration. The CLI never uploads the archive.

### Optional second region

The default installation uses a single region. To enable a second one, set `SECONDARY_REGION` and `SECONDARY_ZONE` in the installation environment. Set `PRIMARY_REGION_LIMIT` and `SECONDARY_REGION_LIMIT` if either region needs a lower worker limit than the installation's `MAX_CAPACITY`. All configured regions share that aggregate capacity limit. Regional settings are retained across verified upgrades and rollback.

Existing workflows can keep `runs-on: [self-hosted, spotci]`. To restrict a job to a logical location, add `spotci-region-primary` or `spotci-region-secondary`. The console and CLI show both the requested and actual location, including failover evidence. A restricted job waits if its permitted location is unavailable.

### Optional shared container executor

Use a release whose signed manifest includes both `container_host_image` and its immutable `container_host_image_id`. The release publisher can supply these when packaging with `--container-host-image` and `--container-host-image-id` or by staging a build manifest containing the verified pair. The image must be distinct from the disposable VM runner image. Installation checks the pinned numeric identity.

Set `SPOTCI_CONTAINER_CONFIG` to the reviewed configuration described in [job executors](docs/executors.md), including the selected private repository, restricted runner group, exact approved reusable workflow and caller revision. Optional shared executor settings are retained across upgrade, rollback and uninstall; managed host groups and disks participate in the idle teardown check. By default, shared container execution is disabled.

### Reinstall after archive retention

Cloud Tasks reserves a deleted queue name for a period after deletion. Reinstalling an archived installation automatically selects a fresh reconciliation queue name and records it in foundation state and the healthy installation settings. A first install uses `spotci-reconcile`. To identify a new queue explicitly, set `SPOTCI_RECONCILE_QUEUE_NAME` to an unused name beginning with `spotci-reconcile-`. The installer refuses to replace an existing active foundation queue. The controller and webhook always use the exact active foundation queue, including on rollback.
