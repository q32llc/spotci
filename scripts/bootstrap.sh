#!/usr/bin/env bash
# Trusted checkout, explicit target, independent of SpotCI workers.
set -Eeuo pipefail
cd "$(dirname "$0")/.."
: "${PROJECT:?set PROJECT to the intended GCP project}"
: "${REGION:?set REGION to the intended GCP region}"
GCLOUD=${GCLOUD:-gcloud}
TF=${TF:-terraform}
STATE_BUCKET="${PROJECT}-spotci-tfstate"
export TF_IN_AUTOMATION=1 TF_INPUT=0
printf 'Target project: %s\nRegion: %s\n' "$PROJECT" "$REGION"
"$GCLOUD" projects describe "$PROJECT" --format='table(projectId,name,lifecycleState)'
if [[ $("$GCLOUD" billing projects describe "$PROJECT" --format='value(billingEnabled)') != True ]]; then
  echo 'Billing must be enabled for the target project.' >&2; exit 1
fi
setup_tf() {
  local root=$1 prefix=$2
  "$TF" -chdir="$root" init -input=false -reconfigure -backend-config="bucket=$STATE_BUCKET" -backend-config="prefix=$prefix"
}
apply_tf() {
  local root=$1; shift
  local plan
  plan=$(mktemp)
  rm -f "$plan"
  "$TF" -chdir="$root" plan -input=false -out="$plan" "$@" || { rm -f "$plan"; return 1; }
  "$TF" -chdir="$root" apply -input=false "$plan" || { rm -f "$plan"; return 1; }
  rm -f "$plan"
}
if [[ ${REUSE_FOUNDATION:-0} != 1 ]]; then
  "$GCLOUD" services enable artifactregistry.googleapis.com compute.googleapis.com run.googleapis.com cloudtasks.googleapis.com cloudscheduler.googleapis.com datastore.googleapis.com firestore.googleapis.com secretmanager.googleapis.com iam.googleapis.com iamcredentials.googleapis.com iap.googleapis.com cloudbuild.googleapis.com --project="$PROJECT" --quiet
  if ! "$GCLOUD" storage buckets describe "gs://$STATE_BUCKET" --project="$PROJECT" >/dev/null 2>&1; then
    "$GCLOUD" storage buckets create "gs://$STATE_BUCKET" --project="$PROJECT" --location="$REGION" --uniform-bucket-level-access --public-access-prevention
  fi
  "$GCLOUD" storage buckets update "gs://$STATE_BUCKET" --project="$PROJECT" --versioning
  "$GCLOUD" beta services identity create --service=iap.googleapis.com --project="$PROJECT" --quiet >/dev/null
  setup_tf terraform/foundation foundation
  apply_tf terraform/foundation -var="project=$PROJECT" -var="region=$REGION"
else
  setup_tf terraform/foundation foundation
  "$TF" -chdir=terraform/foundation output -json >/dev/null
fi
if [[ ${FOUNDATION_ONLY:-0} == 1 ]]; then
  "$TF" -chdir=terraform/foundation output -json
  exit 0
fi
: "${ZONE:?set ZONE to a zone in REGION}"
[[ "$ZONE" == "$REGION"-* ]] || { echo 'ZONE must be in REGION' >&2; exit 1; }
if [[ ${BUILD_ONLY:-0} != 1 ]]; then
  : "${GITHUB_ORG:?set GITHUB_ORG}"
  : "${GITHUB_REPOSITORY:?set GITHUB_REPOSITORY to owner/name of the selected private repository}"
  : "${GITHUB_APP_ID:?set GITHUB_APP_ID}"
  : "${GITHUB_INSTALLATION_ID:?set GITHUB_INSTALLATION_ID}"
  : "${GITHUB_RUNNER_GROUP_ID:?set GITHUB_RUNNER_GROUP_ID}"
  : "${VIEWER_MEMBER:?set VIEWER_MEMBER e.g. user:operator@example.com}"
  for secret in spotci-github-app-key spotci-github-webhook-secret; do
    [[ $("$GCLOUD" secrets versions list "$secret" --project="$PROJECT" --filter='state=ENABLED' --format='value(name)' --limit=1) ]] || { echo "Add an enabled version to Secret Manager secret $secret" >&2; exit 1; }
  done
  remote_mcp=false
  if [[ ${ENABLE_REMOTE_MCP:-auto} != 0 ]]; then
    oauth_version=$("$GCLOUD" secrets versions list spotci-mcp-google-oauth-client --project="$PROJECT" --filter='state=ENABLED' --format='value(name)' --limit=1 2>/dev/null || true)
    if [[ -n "$oauth_version" ]]; then
      remote_mcp=true
    elif [[ ${ENABLE_REMOTE_MCP:-auto} == 1 ]]; then
      echo 'Configure the Google Web OAuth client for remote MCP in spotci-mcp-google-oauth-client first.' >&2; exit 1
    fi
  fi
fi
revision=$(git rev-parse --verify "${REVISION:-HEAD}^{commit}")
# Build only a committed revision, with no untracked local config in the context.
workspace=$(mktemp -d)
trap 'rm -rf "$workspace"' EXIT
git archive "$revision" | tar -x -C "$workspace"
printf 'Building trusted revision %s\n' "$revision"
(cd "$workspace" && go test -race ./...)
registry="$REGION-docker.pkg.dev/$PROJECT/spotci"
if [[ -n ${RELEASE_MANIFEST:-} ]]; then
  manifest_revision=$(jq -er .revision "$RELEASE_MANIFEST")
  service_image=$(jq -er .service_image "$RELEASE_MANIFEST")
  runner_image=$(jq -er .runner_image "$RELEASE_MANIFEST")
  [[ "$manifest_revision" == "$revision" && "$service_image" == "$registry/service@sha256:"* && "$runner_image" == *"/projects/$PROJECT/global/images/"* ]] || {
    echo 'Artifact manifest does not match the selected revision and project.' >&2
    exit 1
  }
  "$GCLOUD" artifacts docker images describe "$service_image" --project="$PROJECT" --format='value(image_summary.digest)' >/dev/null
  "$GCLOUD" compute images describe "${runner_image##*/}" --project="$PROJECT" --format='value(selfLink)' >/dev/null
else
  release_id="${revision:0:12}-$(date -u +%Y%m%d%H%M%S)"
  image_tag="$registry/service:$release_id"
  build_bucket="${PROJECT}-spotci-build"
  "$GCLOUD" builds submit "$workspace" --project="$PROJECT" --region="$REGION" --config="$workspace/cloudbuild.yaml" \
    --substitutions="_IMAGE=$image_tag" --gcs-source-staging-dir="gs://$build_bucket/source" \
    --service-account="projects/$PROJECT/serviceAccounts/spotci-build@$PROJECT.iam.gserviceaccount.com" --quiet
  image_digest=$("$GCLOUD" artifacts docker images describe "$image_tag" --project="$PROJECT" --format='value(image_summary.digest)')
  [[ "$image_digest" =~ ^sha256:[a-f0-9]{64}$ ]] || { echo 'Could not resolve deployed container digest' >&2; exit 1; }
  service_image="$registry/service@$image_digest"
  runner_image=$(cd "$workspace" && GCLOUD="$GCLOUD" IMAGE_BUCKET="$build_bucket" IMAGE_BUILDER_SERVICE_ACCOUNT="spotci-image-builder@$PROJECT.iam.gserviceaccount.com" IMAGE_SUBNETWORK=spotci-workers ./image/build.sh "$PROJECT" "$ZONE" "$release_id")
  [[ "$runner_image" == *"/images/"* ]] || { echo 'Image builder did not return an image URL' >&2; exit 1; }
fi
if [[ ${BUILD_ONLY:-0} == 1 ]]; then
  python3 - "$revision" "$service_image" "$runner_image" <<'PYBUILD'
import json, sys
print(json.dumps(dict(zip(('revision','service_image','runner_image'),sys.argv[1:])),indent=2))
PYBUILD
  exit 0
fi
setup_tf terraform/runtime runtime
runtime_args=(-var="project=$PROJECT" -var="region=$REGION" -var="zone=$ZONE" -var="github_org=$GITHUB_ORG" -var="github_repository=$GITHUB_REPOSITORY" -var="github_app_id=$GITHUB_APP_ID" -var="github_installation_id=$GITHUB_INSTALLATION_ID" -var="github_runner_group_id=$GITHUB_RUNNER_GROUP_ID" -var="viewer_member=$VIEWER_MEMBER")
runtime_args+=(-var="operator_member=${OPERATOR_MEMBER:-}" -var="max_capacity=${MAX_CAPACITY:-2}")
runtime_args+=(-var="secondary_region=${SECONDARY_REGION:-}" -var="secondary_zone=${SECONDARY_ZONE:-}" -var="primary_region_limit=${PRIMARY_REGION_LIMIT:-0}" -var="secondary_region_limit=${SECONDARY_REGION_LIMIT:-0}")
size_rates=${SPOTCI_SIZE_RATES:-'{}'}
runtime_args+=(-var="machine_type=${MACHINE_TYPE:-e2-standard-2}" -var="prewarm_budget_micros=${SPOTCI_PREWARM_BUDGET_MICROS:-0}" -var="prewarm_minutes=${SPOTCI_PREWARM_MINUTES:-5}" -var="size_rates=$size_rates")
if [[ ${IAP_INITIAL_SETUP:-0} == 1 ]]; then
  # The service stays IAM-private and its application denies requests without IAP.
  apply_tf terraform/runtime "${runtime_args[@]}" -var="service_image=$service_image" -var="runner_image=$runner_image" -var='enable_iap=false' -var="enable_remote_mcp=$remote_mcp"
  "$TF" -chdir=terraform/runtime output -json
  echo 'Initial private console created. Enable IAP in Cloud Console and rerun bootstrap with IAP_INITIAL_SETUP unset.' >&2
  exit 1
fi
manifest="gs://$STATE_BUCKET/releases/healthy.json"
prior="$workspace/prior.json"
"$GCLOUD" storage cp "$manifest" "$prior" --project="$PROJECT" >/dev/null 2>&1 || rm -f "$prior"
healthy() {
  local services=(spotci-controller spotci-webhook spotci-console)
  [[ "$1" != true ]] || services+=(spotci-mcp)
  for name in "${services[@]}"; do
    [[ $("$GCLOUD" run services describe "$name" --project="$PROJECT" --region="$REGION" --format=json | jq -r '.status.conditions[] | select(.type=="Ready") | .status') == True ]] || return 1
  done
}
if ! apply_tf terraform/runtime "${runtime_args[@]}" -var="service_image=$service_image" -var="runner_image=$runner_image" -var="enable_remote_mcp=$remote_mcp" || ! healthy "$remote_mcp"; then
  echo 'Release deployment failed.' >&2
  if [[ -f "$prior" ]]; then
    old_service=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["service_image"])' "$prior")
    old_runner=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["runner_image"])' "$prior")
    echo 'Restoring last healthy release.' >&2
    old_mcp=$(jq -r '.remote_mcp // false' "$prior")
    apply_tf terraform/runtime "${runtime_args[@]}" -var="service_image=$old_service" -var="runner_image=$old_runner" -var="enable_remote_mcp=$old_mcp"
    healthy "$old_mcp"
  fi
  exit 1
fi
python3 - "$revision" "$service_image" "$runner_image" "$remote_mcp" <<'PY' > "$workspace/release.json"
import json, sys
print(json.dumps(dict(zip(('revision','service_image','runner_image'),sys.argv[1:4]),remote_mcp=sys.argv[4]=='true'),indent=2))
PY
"$GCLOUD" storage cp "$workspace/release.json" "$manifest" --project="$PROJECT"
cat "$workspace/release.json"
"$TF" -chdir=terraform/runtime output -json
