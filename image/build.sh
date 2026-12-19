#!/bin/bash
# Build an immutable GCE worker image using a temporary VM and private GCS bundle.
set -euo pipefail
if [[ $# != 3 ]]; then
    echo 'usage: image/build.sh PROJECT_ID ZONE BUILD_ID' >&2
    exit 2
fi
project=$1
zone=$2
build_id=$3
[[ "$build_id" =~ ^[a-z0-9][a-z0-9-]{0,48}$ && "$build_id" != *- ]] ||
    { echo 'BUILD_ID must be 1-49 lowercase letters, digits or hyphens, ending with an alphanumeric' >&2; exit 2; }
: "${IMAGE_BUCKET:?set IMAGE_BUCKET to a private GCS bucket name (without gs://)}"
: "${IMAGE_BUILDER_SERVICE_ACCOUNT:?set IMAGE_BUILDER_SERVICE_ACCOUNT to the temporary build VM identity}"
gcloud=${GCLOUD:-gcloud}
subnet=${IMAGE_SUBNETWORK:-default}
repo=$(cd "$(dirname "$0")/.." && pwd)
executor=${IMAGE_EXECUTOR:-vm}
[[ "$executor" == vm || "$executor" == container ]] || { echo 'Unknown image executor' >&2; exit 2; }
name="spotci-worker-$build_id"
disk_size=20GB
if [[ "$executor" == container ]]; then
    : "${CONTAINER_RUNNER_IMAGES:?newline-delimited public digest-pinned container runner images required}"
    name="spotci-container-host-$build_id"
    disk_size=40GB
fi
# An existing, immutable image with the selected build ID is safe to reuse.
if image=$("$gcloud" compute images describe "$name" --project "$project" --format=value\(selfLink\) 2>/dev/null); then
    printf '%s\n' "$image"
    exit 0
fi
directory=$(mktemp -d)
instance="spotci-build-$(date +%s)-$RANDOM"
object="spotci-build/$instance/bundle.tar.gz"
uri="gs://$IMAGE_BUCKET/$object"
marker="gs://$IMAGE_BUCKET/spotci-build/$instance/success"
marker_upload="https://storage.googleapis.com/upload/storage/v1/b/$IMAGE_BUCKET/o?uploadType=media&name=spotci-build%2F$instance%2Fsuccess&ifGenerationMatch=0"
failure="gs://$IMAGE_BUCKET/spotci-build/$instance/failure"
failure_upload="https://storage.googleapis.com/upload/storage/v1/b/$IMAGE_BUCKET/o?uploadType=media&name=spotci-build%2F$instance%2Ffailure&ifGenerationMatch=0"
instance_created=0
bundle_uploaded=0
cleanup() {
    local result=$?
    local removal
    trap - EXIT
    if [[ "$instance_created" == 1 ]]; then
        "$gcloud" compute instances delete "$instance" --project "$project" --zone "$zone" --quiet >&2 || result=1
        # A failed installation may never publish its completion marker.
        local status_object
        for status_object in "$marker" "$failure"; do
            if ! removal=$("$gcloud" storage rm "$status_object" --project "$project" --quiet 2>&1); then
                if ! grep -Eiq 'not found|matched no objects|no URLs matched|404|no such object' <<< "$removal"; then
                    printf '%s\n' "$removal" >&2
                    result=1
                fi
            fi
        done
    fi
    if [[ "$bundle_uploaded" == 1 ]]; then
        "$gcloud" storage rm "$uri" --project "$project" --quiet >&2 || result=1
    fi
    rm -rf "$directory"
    exit "$result"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
cd "$repo"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -o "$directory/spotci-supervisor" ./cmd/supervisor
if [[ "$executor" == container ]]; then
    cp image/container-host-provision.sh "$directory/provision.sh"
    cp image/{spotci-container-host.service,sanitize.sh} "$directory/"
    printf '%s\n' "$CONTAINER_RUNNER_IMAGES" > "$directory/container-images.txt"
    registry_host=${CONTAINER_REGISTRY_HOST:-}
    if [[ -n "$registry_host" && ! "$registry_host" =~ ^[a-z0-9-]+-docker\.pkg\.dev$ ]]; then echo 'Invalid container build registry hostname' >&2; exit 1; fi
    printf '%s\n' "$registry_host" > "$directory/container-registry.txt"
    tar -C "$directory" -czf "$directory/bundle.tar.gz" provision.sh sanitize.sh spotci-container-host.service container-images.txt container-registry.txt spotci-supervisor
else
    cp image/{provision.sh,sanitize.sh,runner.env,spotci-supervisor.service,spotci-worker-isolate,install-rootless-docker.sh} "$directory"
    tar -C "$directory" -czf "$directory/bundle.tar.gz" provision.sh sanitize.sh runner.env spotci-supervisor.service spotci-worker-isolate install-rootless-docker.sh spotci-supervisor
fi
sha=$(sha256sum "$directory/bundle.tar.gz" | cut -d' ' -f1)
"$gcloud" storage cp "$directory/bundle.tar.gz" "$uri" --project "$project" >&2
bundle_uploaded=1
# If no exact OS image is supplied, resolve the public Ubuntu family once.
base=${IMAGE_BASE_IMAGE:-}
if [[ -z "$base" ]]; then
    base=$("$gcloud" compute images describe-from-family ubuntu-2404-lts-amd64 --project ubuntu-os-cloud --format=value\(selfLink\))
fi
instance_created=1
{
    cat <<'STARTUP'
#!/bin/bash
set -euo pipefail
umask 077
cat >/run/spotci-image-builder.sh <<'SPOTCI_BUILD_EOF'
STARTUP
    cat image/builder-startup.sh
    cat <<'STARTUP'
SPOTCI_BUILD_EOF
chmod 0700 /run/spotci-image-builder.sh
cat >/run/systemd/system/spotci-image-builder-failure.service <<'UNIT'
[Unit]
Description=Report failed SpotCI image build
[Service]
Type=oneshot
ExecStart=/bin/bash /run/spotci-image-builder.sh --failure-only
StandardOutput=journal+console
StandardError=journal+console
UNIT
systemctl daemon-reload
systemd-run --unit=spotci-image-builder --property=Type=oneshot \
    --property=TimeoutStartSec=1800 --property=OnFailure=spotci-image-builder-failure.service \
    --property=StandardOutput=journal+console --property=StandardError=journal+console \
    --no-block /bin/bash /run/spotci-image-builder.sh
STARTUP
} >"$directory/startup.sh"
"$gcloud" compute instances create "$instance" --project "$project" --zone "$zone" \
    --machine-type e2-standard-2 --image "$base" --subnet "$subnet" --boot-disk-size "$disk_size" \
    --service-account "$IMAGE_BUILDER_SERVICE_ACCOUNT" --scopes cloud-platform \
    --shielded-secure-boot --shielded-vtpm --shielded-integrity-monitoring \
    --metadata "spotci-build-url=https://storage.googleapis.com/$IMAGE_BUCKET/$object,spotci-build-sha=$sha,spotci-build-marker-url=$marker_upload,spotci-build-failure-url=$failure_upload,block-project-ssh-keys=true,enable-oslogin=TRUE" \
    --metadata-from-file "startup-script=$directory/startup.sh" >&2
# Provisioning publishes its marker after synchronizing the disk. Guest
# poweroff is advisory, since the instance can remain RUNNING after it returns.
deadline=$((SECONDS + 1200))
completion=""
failed=""
status=""
while :; do
    status=$("$gcloud" compute instances describe "$instance" --project "$project" --zone "$zone" --format=value\(status\)) || status=""
    completion=$("$gcloud" storage cat "$marker" --project "$project" 2>/dev/null) || completion=""
    failed=$("$gcloud" storage cat "$failure" --project "$project" 2>/dev/null) || failed=""
    if [[ "$completion" == "$sha" || "${failed%%$'\n'*}" == "$sha" || "$status" == TERMINATED ]]; then break; fi
    if (( SECONDS >= deadline )); then
        break
    fi
    sleep 5
done
if [[ "$completion" != "$sha" && "$status" == TERMINATED ]]; then
    for attempt in 1 2 3; do
        completion=$("$gcloud" storage cat "$marker" --project "$project" 2>/dev/null) || completion=""
        failed=$("$gcloud" storage cat "$failure" --project "$project" 2>/dev/null) || failed=""
        [[ "$completion" == "$sha" || "${failed%%$'\n'*}" == "$sha" ]] && break
        [[ "$attempt" == 3 ]] || sleep 2
    done
fi
if [[ "$completion" != "$sha" ]]; then
    echo 'Image build failed: matching completion marker was not published before shutdown or timeout.' >&2
    if [[ "${failed%%$'\n'*}" == "$sha" ]]; then
        printf '%s\n' "${failed#*$'\n'}" | sed -E 's#https?://[^[:space:]]+#<url>#g; s#Bearer [^[:space:]]+#Bearer <redacted>#g' | tail -13 >&2
        exit 1
    fi
    # Serial data can be unavailable after a VM has stopped. It is diagnostic
    # only; the completion marker establishes that installation succeeded.
    serial=$("$gcloud" compute instances get-serial-port-output "$instance" --project "$project" --zone "$zone" --port 1 2>&1) || true
    printf '%s\n' "$serial" | sed -E 's#https?://[^[:space:]]+#<url>#g; s#Bearer [^[:space:]]+#Bearer <redacted>#g' | tail -40 >&2
    exit 1
fi
if [[ "$status" != TERMINATED && "$status" != STOPPING ]]; then
    if ! "$gcloud" compute instances stop "$instance" --project "$project" --zone "$zone" --async --quiet >&2; then
        status=$("$gcloud" compute instances describe "$instance" --project "$project" --zone "$zone" --format=value\(status\))
        [[ "$status" == TERMINATED || "$status" == STOPPING ]] || exit 1
    fi
fi
deadline=$((SECONDS + 180))
until [[ "$status" == TERMINATED ]]; do
    if (( SECONDS >= deadline )); then
        echo 'Image builder failed to terminate after explicit stop.' >&2
        exit 1
    fi
    sleep 5
    status=$("$gcloud" compute instances describe "$instance" --project "$project" --zone "$zone" --format=value\(status\)) || status=""
done
"$gcloud" compute images create "$name" --project "$project" \
    --source-disk "$instance" --source-disk-zone "$zone" \
    --labels "spotci-build=$build_id" >&2
"$gcloud" compute images describe "$name" --project "$project" --format=value\(selfLink\)
