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
umask 077
source scripts/runtime-settings.sh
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
  if [[ -n ${SPOTCI_TF_PLAN_ACTIONS_FILE:-} ]]; then
    # Save action-only evidence for upgrade verification. The full plan can
    # contain private settings and must stay in its temporary local file.
    "$TF" -chdir="$root" show -json "$plan" | jq -c --arg module "$root" '{module:$module,actions:[.resource_changes[]? | {address,actions:.change.actions}]}' >> "$SPOTCI_TF_PLAN_ACTIONS_FILE" || { rm -f "$plan"; return 1; }
  fi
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
  select_reconcile_queue
  apply_tf terraform/foundation -var="project=$PROJECT" -var="region=$REGION" -var="reconcile_queue_name=$SPOTCI_RECONCILE_QUEUE_NAME"
else
  setup_tf terraform/foundation foundation
  select_reconcile_queue
  "$TF" -chdir=terraform/foundation output -json >/dev/null
fi
if [[ ${FOUNDATION_ONLY:-0} == 1 ]]; then
  "$TF" -chdir=terraform/foundation output -json
  exit 0
fi
if [[ ${BUILD_ONLY:-0} != 1 ]]; then
  setup_tf terraform/runtime runtime
  load_runtime_settings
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
workspace=$(mktemp -d)
trap 'rm -rf "$workspace"' EXIT
registry="$REGION-docker.pkg.dev/$PROJECT/spotci"
runner_id=""
if [[ -n ${VERIFIED_RELEASE_MANIFEST:-} ]]; then
  revision=$(jq -er .revision "$VERIFIED_RELEASE_MANIFEST")
  service_image=$(jq -er .service_image "$VERIFIED_RELEASE_MANIFEST")
  runner_image=$(jq -er .runner_image "$VERIFIED_RELEASE_MANIFEST")
  runner_id=$(jq -er .runner_image_id "$VERIFIED_RELEASE_MANIFEST")
  [[ "$service_image" =~ ^[a-z0-9-]+-docker\.pkg\.dev/[a-z0-9-]+/[a-z0-9-]+/[a-z0-9-]+@sha256:[a-f0-9]{64}$ ]] || exit 1
  [[ "$runner_id" =~ ^[0-9]+$ ]] || { echo 'Invalid signed runner image identity.' >&2; exit 1; }
  [[ $("$GCLOUD" artifacts docker images describe "$service_image" --project="$PROJECT" --format='value(image_summary.digest)') == "${service_image##*@}" ]] || { echo 'Signed service image digest mismatch.' >&2; exit 1; }
  printf 'Using verified release revision %s\n' "$revision"
else
  revision=$(git rev-parse --verify "${REVISION:-HEAD}^{commit}")
  git archive "$revision" | tar -x -C "$workspace"
  printf 'Building trusted revision %s\n' "$revision"
  (cd "$workspace" && go test -race ./...)
fi
if [[ -n ${VERIFIED_RELEASE_MANIFEST:-} ]]; then
  : # Verified images above belong to the signed customer release.
elif [[ -n ${RELEASE_MANIFEST:-} ]]; then
  manifest_revision=$(jq -er .revision "$RELEASE_MANIFEST")
  service_image=$(jq -er .service_image "$RELEASE_MANIFEST")
  runner_image=$(jq -er .runner_image "$RELEASE_MANIFEST")
  [[ "$manifest_revision" == "$revision" && "$service_image" == "$registry/service@sha256:"* && "$runner_image" == "https://www.googleapis.com/compute/v1/projects/$PROJECT/global/images/"* ]] || {
    echo 'Artifact manifest does not match the selected revision and project.' >&2
    exit 1
  }
  runner_id=$(jq -r 'if .runner_image_id == null then "" elif (.runner_image_id | tostring | test("^[0-9]+$")) then (.runner_image_id | tostring) else error("invalid runner image ID") end' "$RELEASE_MANIFEST")
  [[ "${service_image##*@}" =~ ^sha256:[a-f0-9]{64}$ && $("$GCLOUD" artifacts docker images describe "$service_image" --project="$PROJECT" --format='value(image_summary.digest)') == "${service_image##*@}" ]] || { echo 'Service image digest mismatch.' >&2; exit 1; }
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
resolve_image_id() {
  local image=$1 expected=$2 actual image_project image_name
  [[ "$image" =~ ^https://www\.googleapis\.com/compute/v1/projects/([a-z0-9-]+)/global/images/([a-z0-9-]+)$ ]] || { echo 'Invalid immutable image URL.' >&2; return 1; }
  image_project=${BASH_REMATCH[1]}
  image_name=${BASH_REMATCH[2]}
  actual=$("$GCLOUD" compute images describe "$image_name" --project="$image_project" --format='value(id)') || return 1
  [[ "$actual" =~ ^[0-9]+$ && ( -z "$expected" || "$actual" == "$expected" ) ]] || { echo 'Image numeric identity mismatch.' >&2; return 1; }
  printf '%s\n' "$actual"
}
runner_id=$(resolve_image_id "$runner_image" "${runner_id:-}")
verify_container_host_image() {
  : "${SPOTCI_CONTAINER_HOST_IMAGE:?set immutable container host image URL}"
  : "${SPOTCI_CONTAINER_HOST_IMAGE_ID:?set pinned container host image numeric ID}"
  [[ "$SPOTCI_CONTAINER_HOST_IMAGE_ID" =~ ^[0-9]+$ ]] || { echo 'Invalid container host image identity.' >&2; return 1; }
  resolve_image_id "$SPOTCI_CONTAINER_HOST_IMAGE" "$SPOTCI_CONTAINER_HOST_IMAGE_ID" >/dev/null
}
managed_container=false
if [[ -n ${SPOTCI_CONTAINER_CONFIG:-} ]] && jq -e '.enabled == true and .managed_pool != null' <<< "$SPOTCI_CONTAINER_CONFIG" >/dev/null; then managed_container=true; fi
if [[ -n ${VERIFIED_RELEASE_MANIFEST:-} ]]; then
  if [[ "$managed_container" == true ]] || jq -e 'has("container_host_image") or has("container_host_image_id")' "$VERIFIED_RELEASE_MANIFEST" >/dev/null; then
    SPOTCI_CONTAINER_HOST_IMAGE=$(jq -er .container_host_image "$VERIFIED_RELEASE_MANIFEST")
    SPOTCI_CONTAINER_HOST_IMAGE_ID=$(jq -er .container_host_image_id "$VERIFIED_RELEASE_MANIFEST")
  else
    SPOTCI_CONTAINER_HOST_IMAGE=""
    SPOTCI_CONTAINER_HOST_IMAGE_ID=""
  fi
elif [[ -n ${RELEASE_MANIFEST:-} ]] && jq -e 'has("container_host_image") or has("container_host_image_id")' "$RELEASE_MANIFEST" >/dev/null; then
  SPOTCI_CONTAINER_HOST_IMAGE=$(jq -er .container_host_image "$RELEASE_MANIFEST")
  SPOTCI_CONTAINER_HOST_IMAGE_ID=$(jq -er .container_host_image_id "$RELEASE_MANIFEST")
elif [[ -z ${VERIFIED_RELEASE_MANIFEST:-} && -z ${SPOTCI_CONTAINER_HOST_IMAGE:-} ]] && [[ -n ${CONTAINER_RUNNER_IMAGES:-} || "$managed_container" == true ]]; then
  : "${ZONE:?set image build zone}"
  container_images=${CONTAINER_RUNNER_IMAGES:-}
  if [[ -z "$container_images" ]]; then container_images=$(jq -er '.routes[].approval.image' <<< "$SPOTCI_CONTAINER_CONFIG" | sort -u); fi
  host_build_id=${release_id:-"${revision:0:12}-$(date -u +%Y%m%d%H%M%S)"}
  SPOTCI_CONTAINER_HOST_IMAGE=$(cd "$workspace" && GCLOUD="$GCLOUD" IMAGE_BUCKET="${PROJECT}-spotci-build" IMAGE_BUILDER_SERVICE_ACCOUNT="spotci-image-builder@$PROJECT.iam.gserviceaccount.com" IMAGE_SUBNETWORK=spotci-workers IMAGE_EXECUTOR=container CONTAINER_RUNNER_IMAGES="$container_images" ./image/build.sh "$PROJECT" "$ZONE" "$host_build_id")
  SPOTCI_CONTAINER_HOST_IMAGE_ID=$("$GCLOUD" compute images describe "${SPOTCI_CONTAINER_HOST_IMAGE##*/}" --project="$PROJECT" --format='value(id)')
fi
if [[ "$managed_container" == true || -n ${SPOTCI_CONTAINER_HOST_IMAGE:-} || -n ${SPOTCI_CONTAINER_HOST_IMAGE_ID:-} ]]; then verify_container_host_image; fi
# Build-only and healthy deployment records share the same verified image identities.
python3 - "$revision" "$service_image" "$runner_image" "$runner_id" "${SPOTCI_CONTAINER_HOST_IMAGE:-}" "${SPOTCI_CONTAINER_HOST_IMAGE_ID:-}" <<'PYBUILD' > "$workspace/release.json"
import json, sys
result = dict(zip(('revision','service_image','runner_image','runner_image_id'),sys.argv[1:5]))
if sys.argv[5]:
    result.update(container_host_image=sys.argv[5], container_host_image_id=sys.argv[6])
print(json.dumps(result,indent=2))
PYBUILD
if [[ ${BUILD_ONLY:-0} == 1 ]]; then
  cat "$workspace/release.json"
  exit 0
fi
build_runtime_args
if [[ ${IAP_INITIAL_SETUP:-0} == 1 ]]; then
  # The service stays IAM-private and its application denies requests without IAP.
  apply_tf terraform/runtime "${runtime_args[@]}" -var="service_image=$service_image" -var="runner_image=$runner_image" -var='enable_iap=false' -var="enable_remote_mcp=$remote_mcp"
  "$TF" -chdir=terraform/runtime output -json | jq 'del(.installation_settings)'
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
apply_runtime() {
  local log="$workspace/runtime-apply.log"
  if apply_tf terraform/runtime "$@" 2>&1 | tee "$log"; then return 0; fi
  if grep -Eq 'Error retrieving IAM policy for iap webcloudrunservice.*Error 404|oauth2: cannot fetch token: (502|503|504)' "$log"; then
    echo 'Retrying transient IAP or Google authentication failure.' >&2
    sleep 15
    apply_tf terraform/runtime "$@"
  else
    return 1
  fi
}
if ! apply_runtime "${runtime_args[@]}" -var="service_image=$service_image" -var="runner_image=$runner_image" -var="enable_remote_mcp=$remote_mcp" || ! healthy "$remote_mcp"; then
  echo 'Release deployment failed.' >&2
  if [[ -f "$prior" ]]; then
    old_service=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["service_image"])' "$prior")
    old_runner=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["runner_image"])' "$prior")
    echo 'Restoring last healthy release.' >&2
    old_mcp=$(jq -r '.remote_mcp // false' "$prior")
    (
      previous_settings=$(jq -c '.installation_settings // {}' "$prior")
      if [[ "$previous_settings" == '{}' ]]; then previous_settings=$runtime_settings; fi
      if jq -e '[.zone,.github_org,.github_repository,.github_app_id,.github_installation_id,.github_runner_group_id,.viewer_member] | all(. != null and . != "")' <<< "$previous_settings" >/dev/null; then
        runtime_settings=$previous_settings
        jq -e --arg project "$PROJECT" --arg region "$REGION" '.project==$project and .region==$region' <<< "$runtime_settings" >/dev/null
        restore_runtime_settings
        if [[ -n ${SPOTCI_CONTAINER_CONFIG:-} ]] && jq -e '.enabled == true and .managed_pool != null' <<< "$SPOTCI_CONTAINER_CONFIG" >/dev/null; then verify_container_host_image; fi
        build_runtime_args
      fi
      apply_tf terraform/runtime "${runtime_args[@]}" -var="service_image=$old_service" -var="runner_image=$old_runner" -var="enable_remote_mcp=$old_mcp"
      healthy "$old_mcp"
    )
  fi
  exit 1
fi
jq --argjson remote_mcp "$remote_mcp" '.remote_mcp=$remote_mcp' "$workspace/release.json" > "$workspace/deployed.json"
"$TF" -chdir=terraform/runtime output -json installation_settings > "$workspace/settings.json"
jq --slurpfile settings "$workspace/settings.json" '.installation_settings=$settings[0]' "$workspace/deployed.json" > "$workspace/healthy.json"
"$GCLOUD" storage cp "$workspace/healthy.json" "$manifest" --project="$PROJECT"
cat "$workspace/deployed.json"
"$TF" -chdir=terraform/runtime output -json | jq 'del(.installation_settings)'
