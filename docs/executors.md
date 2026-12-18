# Job executors

Disposable Google Cloud VMs are the default. They can run Docker builds using a rootless daemon owned by the disposable job account. The worker image masks the system-wide Docker daemon and socket. The supervisor starts a private rootless daemon and the host firewall denies metadata requests from the runner UID and all of its mapped subordinate UIDs. The VM and its Docker storage are retired after the job.

## Opt-in shared containers

Use containers for reviewed, compatible workloads such as small test matrices. The container runner has no host filesystem mounts, Docker socket, deployment identity or access to cloud metadata and private host networks. It runs as a nonroot user in a bounded private workspace, with CPU, memory and process limits. Workloads requiring Docker, privileged operations, service containers, deployment credentials or unknown capabilities should use the default disposable VM label.

A container pool requires a dedicated private repository runner group restricted to the exact reviewed reusable workflow pinned by full commit SHA. The reusable workflow must define only reviewed jobs for this group, avoid privileged actions and deployment credentials, and use an explicit run-specific route label. For example, a reviewed unit test job can request:

```yaml
runs-on: [self-hosted, 'spotci-container-unit-${{ github.run_id }}-${{ github.run_attempt }}']
```

Give each independently approved matrix job its own route prefix. Do not use a generic `self-hosted` or `spotci` label on the restricted reusable workflow. Keep the caller revision and reusable workflow SHA in the installation approval configuration. The controller verifies the GitHub run event, caller path and SHA, repository, runner-group access restrictions and referenced reusable workflow SHA before issuing any container JIT registration. Unknown or unapproved routes are assigned a disposable VM using the requested route label.

Enable containers with the optional `SPOTCI_CONTAINER_CONFIG` JSON installation setting. Configure a dedicated container-host service account with only permission to invoke the controller. Set the distinct GitHub runner group ID, total slot limit, and one or more route approvals. Each approval specifies repository, caller `workflow` path, exact `job` name, `variant` (reviewed caller commit SHA), digest-pinned public runner `image`, and CPU/memory/PID/workspace limits. Each route has a unique `route_prefix` and pinned reusable `workflow_ref` (`owner/repo/.github/workflows/reusable.yml@SHA`). Use a `managed_pool` with distinct name, primary region, machine type and host resources to provision a shared host on approved demand. The managed group starts at zero, supports a single host, and retires it after all slots are cleaned up. Alternatively, explicitly configure `hosts` with customer-owned instance identities; those hosts have customer-managed lifecycles.

The managed host uses a separate pinned image, built from a clean trusted checkout with `IMAGE_EXECUTOR=container` and `CONTAINER_RUNNER_IMAGES` containing newline-separated public digest-pinned runner images. The runner image Dockerfile is `image/container-runner.Dockerfile` and requires a digest-pinned Ubuntu 24.04 base. Publish the reviewed runner image through your authorized registry and use its immutable digest in approvals. Build the shared host from the same release using the customer's approved image builder identity:

```sh
IMAGE_EXECUTOR=container CONTAINER_RUNNER_IMAGES="$RUNNER_IMAGE_DIGEST" \
IMAGE_BUCKET=my-project-spotci-build \
IMAGE_BUILDER_SERVICE_ACCOUNT=spotci-image-builder@my-project.iam.gserviceaccount.com \
IMAGE_SUBNETWORK=spotci-workers ./image/build.sh my-project us-central1-a RELEASE_ID
```

Supply the returned image URL as `SPOTCI_CONTAINER_HOST_IMAGE` and its numeric Compute Engine image identity as `SPOTCI_CONTAINER_HOST_IMAGE_ID` on bootstrap. The host service supervises several independent slots, each registered for a single job. An operator can preview and commit a stop for an exact slot ID and generation while adjacent slots continue. The job timeline, CLI and MCP expose the selected executor, reason, available resource measurements, and estimated cost. Container cost uses the configured host hourly estimate prorated by reserved CPU share and duration. Incomplete measurements are explicitly marked.

## Verified release and live acceptance

The release manifest optionally includes a distinct `container_host_image` and `container_host_image_id` for the managed executor. Install a signed release containing both fields, then provide the reviewed `SPOTCI_CONTAINER_CONFIG` configuration. The installer verifies the image identity and preserves the configuration with its installation settings. A managed pool can use the dedicated `spotci-container-host@PROJECT.iam.gserviceaccount.com` identity created by Terraform. The default release installation creates no shared capacity.

To run the GitHub-facing acceptance in a dedicated private repository:

1. Copy `scripts/executor-github/executor-slot.yml` to `.github/workflows/executor-slot.yml` in that repository. Review and commit the reusable workflow and record its full commit SHA.
2. Copy `scripts/executor-github/executor-demo.yml` to `.github/workflows/executor-demo.yml`, replacing `__SPOTCI_REPOSITORY__` and `__SPOTCI_REUSABLE_SHA__` with the exact repository and reusable workflow SHA. Review and commit the caller to the trusted main branch. Record that full caller SHA.
3. Create a separate organization runner group for the single selected private repository. Restrict it to the exact reusable workflow reference pinned by SHA. See the [GitHub runner group configuration](https://docs.github.com/en/rest/actions/self-hosted-runner-groups). Use the group's numeric ID in the configuration. Confirm that the API-reported job names match the configured approval names.
4. Configure the managed host and both approved routes. For example, use this template, with actual project/repository values, full reviewed SHAs and the public digest-pinned runner image:

```json
{
  "enabled": true,
  "service_account": "spotci-container-host@my-ci-project.iam.gserviceaccount.com",
  "runner_group_id": 1234,
  "max_slots": 2,
  "managed_pool": {
    "name": "spotci-workers-container",
    "region": "us-central1",
    "machine_type": "e2-standard-4",
    "host": {
      "max_slots": 2,
      "cpu_millis": 3000,
      "memory_mib": 12000,
      "workspace_mib": 4096,
      "hourly_cost_micros": 89774
    }
  },
  "routes": [
    {
      "route_prefix": "spotci-container-demo-alpha",
      "workflow_ref": "my-org/private-repo/.github/workflows/executor-slot.yml@REUSABLE_SHA",
      "approval": {
        "repository": "my-org/private-repo",
        "workflow": ".github/workflows/executor-demo.yml",
        "job": "Slot alpha / Isolated alpha",
        "variant": "CALLER_SHA",
        "image": "registry.example.com/runner@sha256:IMAGE_DIGEST",
        "limits": {"cpu_millis": 1000, "memory_mib": 2048, "pids": 256, "workspace_mib": 1024}
      }
    },
    {
      "route_prefix": "spotci-container-demo-beta",
      "workflow_ref": "my-org/private-repo/.github/workflows/executor-slot.yml@REUSABLE_SHA",
      "approval": {
        "repository": "my-org/private-repo",
        "workflow": ".github/workflows/executor-demo.yml",
        "job": "Slot beta / Isolated beta",
        "variant": "CALLER_SHA",
        "image": "registry.example.com/runner@sha256:IMAGE_DIGEST",
        "limits": {"cpu_millis": 1000, "memory_mib": 2048, "pids": 256, "workspace_mib": 1024}
      }
    }
  ]
}
```

The example hourly host estimate is in micro-USD, based on the Iowa E2 Spot list rate and estimated balanced disk and ephemeral public IPv4 charges as of December 18, 2026. Verify current regional rates and adjust before using the estimate elsewhere.

Save the configuration privately. Set `SPOTCI_CONTAINER_CONFIG` to the JSON during installation and use the same file for live acceptance. Require an otherwise idle installation with default capacity one and aggregate hard cap at least two. Sign in to GitHub and Google Cloud as the authorized project operator, with access to view jobs, dispatch this dedicated fixture and inspect its compute inventory.

```sh
PROJECT=my-ci-project REGION=us-central1 GITHUB_REPOSITORY=my-org/private-repo \
SPOTCI_URL=https://YOUR-CONSOLE \
SPOTCI_CONTAINER_CONFIG_FILE=/path/to/private-container-config.json \
make demo-executors
```

The driver previews and commits a temporary scale to two logical jobs, dispatches the reviewed workflow, verifies two distinct slots on the same actual instance, and stops only alpha with a generation-specific `stop_slot` operation. Beta must continue and succeed. The subsequent Docker job must build and run an image through its rootless daemon on a disposable VM. The driver correlates evidence from GitHub, Google Cloud, the controller, CLI and local MCP, checks attributed resource measurements and cost estimates, and waits for zero worker and container-host targets, instances and disks. It restores the temporary capacity setting and saves private evidence outside the source checkout. Use `DEMO_ARTIFACTS` to select a private output directory.

The standalone `scripts/demo-executors.sh` and `scripts/demo-rootless-docker.sh` exercise the local container and VM isolation mechanisms respectively. Live acceptance additionally verifies real GitHub job registration, isolation, scoped cancellation, attribution and retirement.

For a customer-private Artifact Registry runner image, set `CONTAINER_REGISTRY_HOST` to its exact `REGION-docker.pkg.dev` hostname when building the shared host. Grant Artifact Registry Reader on the selected repository to the image-builder service account. The builder obtains a short-lived metadata token and pipes it directly to Docker login for that hostname, uses a temporary Docker configuration, pulls the digest-pinned image, and removes the configuration before image capture. Runtime container hosts use the baked image with `--pull=never` and require no registry credentials.
