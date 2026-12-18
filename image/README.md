# Disposable worker image

`image/build.sh PROJECT_ID ZONE BUILD_ID` builds a versioned GCE image from a
public Ubuntu 24.04 amd64 base image. The GitHub Actions runner version and
published SHA-256 checksum are in [runner.env](runner.env). The builder
creates a temporary VM, downloads and verifies the pinned runner, installs the
supervisor compiled from the selected source, and captures its stopped boot
disk as an immutable image. Bootstrap selects that image in the worker
instance template.

Required environment values:

- `IMAGE_BUCKET` is the name of the private build staging bucket.
- `IMAGE_BUILDER_SERVICE_ACCOUNT` is the builder's service account email with
  object read and create access to that bucket. It publishes a write-once
  completion marker containing the staged bundle checksum.
- `IMAGE_SUBNETWORK` is the worker subnet name or self-link. It defaults to
  the default subnet.
- `GCLOUD` selects the authenticated gcloud executable if needed.
- `IMAGE_BASE_IMAGE` optionally selects a specific public Ubuntu image
  self-link. Otherwise the public family resolves once at the start of the build.

The builder prints the resulting image self-link on stdout and writes build
progress to stderr. It validates the matching completion marker, explicitly
stops the VM if necessary, and captures the stopped disk. It removes the
temporary VM, its boot disk, uploaded bundle and marker on exit. Use a unique
build ID for each selected revision.

The worker template supplies `spotci-controller-url` in instance metadata
and attaches its worker-only Google identity. The privileged supervisor
obtains an audience-bound token directly from GCE, journals the claim, and
launches the GitHub JIT runner as a locked, unprivileged account. Its firewall
blocks the job account from reaching the GCE metadata server. The runner
account has no sudo access. The supervisor reports worker exit then waits
for pool reconciliation to remove the VM and disk. A restart after claim
intent retires that VM.
