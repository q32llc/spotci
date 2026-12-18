#!/usr/bin/env bash
# Stage only the selected public release artifacts. The build registry remains private.
set -Eeuo pipefail
umask 077
cd "$(dirname "$0")/.."
: "${PROJECT:?set release publisher project}"
: "${REGION:?set publisher region}"
: "${RELEASE_MANIFEST:?set manifest from a successful build of this revision}"
: "${RELEASE_OUTPUT:?set private release staging directory}"
: "${VERSION:?set the release version}"
: "${SIGNING_KEY:?set a protected local path to the release signing key}"
GCLOUD=${GCLOUD:-gcloud}
revision=$(git rev-parse HEAD)
[[ $(jq -er .revision "$RELEASE_MANIFEST") == "$revision" ]] || { echo 'Build manifest revision differs from the selected source.' >&2; exit 1; }
source_image=$(jq -er .service_image "$RELEASE_MANIFEST")
runner_image=$(jq -er .runner_image "$RELEASE_MANIFEST")
[[ "$source_image" == "$REGION-docker.pkg.dev/$PROJECT/spotci/service@sha256:"* ]]
[[ "$runner_image" == "https://www.googleapis.com/compute/v1/projects/$PROJECT/global/images/spotci-worker-"* ]]
runner_name=${runner_image##*/}
runner_id=$("$GCLOUD" compute images describe "$runner_name" --project="$PROJECT" --format='value(id)')
[[ "$runner_id" =~ ^[0-9]+$ ]]
host_image=$(jq -r '.container_host_image // empty' "$RELEASE_MANIFEST")
host_id=$(jq -r '.container_host_image_id // empty' "$RELEASE_MANIFEST")
host_args=()
if [[ -n "$host_image" || -n "$host_id" ]]; then
    [[ "$host_image" == "https://www.googleapis.com/compute/v1/projects/$PROJECT/global/images/spotci-container-host-"* ]]
    [[ "$host_id" =~ ^[0-9]+$ && "$host_id" != "$runner_id" ]]
    host_name=${host_image##*/}
    [[ $("$GCLOUD" compute images describe "$host_name" --project="$PROJECT" --format='value(id)') == "$host_id" ]]
    host_args=(--container-host-image "$host_image" --container-host-image-id "$host_id")
fi
repo=spotci-releases
published_tag="$REGION-docker.pkg.dev/$PROJECT/$repo/service:$VERSION"
published_image="${published_tag%:*}@${source_image##*@}"
python3 scripts/release.py pack --output "$RELEASE_OUTPUT" --version "$VERSION" --revision "$revision" --service-image "$published_image" --runner-image "$runner_image" --runner-image-id "$runner_id" --signing-key "$SIGNING_KEY" "${host_args[@]}"
python3 scripts/release.py verify --bundle "$RELEASE_OUTPUT" --public-key release-key.pem --fingerprint "$(cat release-key.sha256)"
if ! "$GCLOUD" artifacts repositories describe "$repo" --project="$PROJECT" --location="$REGION" >/dev/null 2>&1; then
    "$GCLOUD" artifacts repositories create "$repo" --project="$PROJECT" --location="$REGION" --repository-format=docker --immutable-tags --description='Signed SpotCI release images'
fi
# The build identity may write only to the selected artifact repositories.
build_identity="spotci-build@$PROJECT.iam.gserviceaccount.com"
"$GCLOUD" artifacts repositories add-iam-policy-binding "$repo" --project="$PROJECT" --location="$REGION" --member="serviceAccount:$build_identity" --role=roles/artifactregistry.writer >/dev/null
workspace=$(mktemp -d)
trap 'rm -rf "$workspace"' EXIT
cat > "$workspace/cloudbuild.yaml" <<'YAML'
steps:
- name: gcr.io/cloud-builders/docker
  args: [pull, '${_SOURCE}']
- name: gcr.io/cloud-builders/docker
  args: [tag, '${_SOURCE}', '${_DESTINATION}']
- name: gcr.io/cloud-builders/docker
  args: [push, '${_DESTINATION}']
options:
  logging: CLOUD_LOGGING_ONLY
YAML
"$GCLOUD" builds submit --no-source --project="$PROJECT" --region="$REGION" --config="$workspace/cloudbuild.yaml" --substitutions="_SOURCE=$source_image,_DESTINATION=$published_tag" --service-account="projects/$PROJECT/serviceAccounts/$build_identity" --quiet
published_digest=$("$GCLOUD" artifacts docker images describe "$published_tag" --project="$PROJECT" --format='value(image_summary.digest)')
[[ "$published_digest" == "${source_image##*@}" ]] || { echo 'Release image copy changed the image digest.' >&2; exit 1; }
# Expose only the dedicated release registry and this explicitly selected image.
if [[ ${PUBLISH_ARTIFACTS:-0} == 1 ]]; then
    "$GCLOUD" artifacts repositories add-iam-policy-binding "$repo" --project="$PROJECT" --location="$REGION" --member=allUsers --role=roles/artifactregistry.reader >/dev/null
    "$GCLOUD" compute images add-iam-policy-binding "$runner_name" --project="$PROJECT" --member=allUsers --role=roles/compute.imageUser >/dev/null
    if [[ -n "$host_image" ]]; then
        "$GCLOUD" compute images add-iam-policy-binding "$host_name" --project="$PROJECT" --member=allUsers --role=roles/compute.imageUser >/dev/null
    fi
fi
