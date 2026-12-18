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

Supply the returned image URL as `SPOTCI_CONTAINER_HOST_IMAGE` and its numeric Compute Engine image identity as `SPOTCI_CONTAINER_HOST_IMAGE_ID` on bootstrap. The host service supervises several independent slots, each registered for a single job. Stopping and cleaning up one slot does not stop its neighbor. The job timeline, CLI and MCP expose the selected executor, reason, available resource measurements, and estimated cost. Container cost uses the configured host hourly estimate prorated by reserved CPU share and duration. Incomplete measurements are explicitly marked.
