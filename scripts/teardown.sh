#!/usr/bin/env bash
# Uninstall an idle installation, preserving its data or archiving its foundation.
set -Eeuo pipefail
cd "$(dirname "$0")/.."
: "${PROJECT:?set the intended dedicated GCP project}"
: "${REGION:?set the installation region}"
: "${ZONE:?set the installation zone}"
: "${VERIFIED_RELEASE_MANIFEST:?use the verified release uninstaller}"
: "${GITHUB_ORG:?set GitHub organization}"
: "${GITHUB_REPOSITORY:?set GitHub repository}"
: "${GITHUB_APP_ID:?set GitHub App ID}"
: "${GITHUB_INSTALLATION_ID:?set GitHub installation ID}"
: "${GITHUB_RUNNER_GROUP_ID:?set GitHub runner group ID}"
: "${VIEWER_MEMBER:?set authorized Google identity}"
[[ ${1:-} == foundation || ${1:-} == archive ]] || { echo 'Choose foundation or archive retention.' >&2; exit 2; }
retention=$1
GCLOUD=${GCLOUD:-gcloud}
TF=${TF:-terraform}
export TF_IN_AUTOMATION=1 TF_INPUT=0
bucket="$PROJECT-spotci-tfstate"
[[ "$ZONE" == "$REGION"-* ]] || { echo 'ZONE must be in REGION' >&2; exit 1; }
"$GCLOUD" projects describe "$PROJECT" --format='table(projectId,name,lifecycleState)'
# Require the operator to drain the installation first; never destroy running jobs.
group=$("$GCLOUD" compute instance-groups managed list --project="$PROJECT" --filter="name=spotci-workers AND region:$REGION" --format='value(name)')
if [[ -n "$group" ]]; then
  workers=$("$GCLOUD" compute instance-groups managed list-instances spotci-workers --region="$REGION" --project="$PROJECT" --format='value(instance)')
  [[ -z "$workers" ]] || { echo 'Drain active workers before uninstalling.' >&2; exit 1; }
fi
workspace=$(mktemp -d)
trap 'rm -rf "$workspace"' EXIT
"$TF" -chdir=terraform/runtime init -input=false -reconfigure -backend-config="bucket=$bucket" -backend-config=prefix=runtime
service=$(jq -er .service_image "$VERIFIED_RELEASE_MANIFEST")
runner=$(jq -er .runner_image "$VERIFIED_RELEASE_MANIFEST")
args=(-var="project=$PROJECT" -var="region=$REGION" -var="zone=$ZONE" -var="github_org=$GITHUB_ORG" -var="github_repository=$GITHUB_REPOSITORY" -var="github_app_id=$GITHUB_APP_ID" -var="github_installation_id=$GITHUB_INSTALLATION_ID" -var="github_runner_group_id=$GITHUB_RUNNER_GROUP_ID" -var="viewer_member=$VIEWER_MEMBER" -var="service_image=$service" -var="runner_image=$runner")
"$TF" -chdir=terraform/runtime plan -destroy -input=false -out="$workspace/runtime.plan" "${args[@]}"
"$TF" -chdir=terraform/runtime apply -input=false "$workspace/runtime.plan"
if [[ -n $("$TF" -chdir=terraform/runtime state list) ]]; then
  echo 'Runtime state still contains resources after destruction.' >&2
  exit 1
fi
"$TF" -chdir=terraform/foundation init -input=false -reconfigure -backend-config="bucket=$bucket" -backend-config=prefix=foundation
if [[ "$retention" == archive ]]; then
  # Preserve state, database, history, secrets, and artifact storage while removing
  # the idle network and queue. The exact retained
  # Terraform resources stay in state so a later install can restore the rest.
  "$TF" -chdir=terraform/foundation plan -destroy -input=false -out="$workspace/foundation.plan" \
    -target=google_cloud_tasks_queue.reconcile -target=google_compute_subnetwork.worker \
    -target=google_compute_network.worker -var="project=$PROJECT" -var="region=$REGION"
  "$TF" -chdir=terraform/foundation apply -input=false "$workspace/foundation.plan"
fi
"$TF" -chdir=terraform/foundation state list > "$workspace/foundation-retained.txt"
python3 - "$PROJECT" "$REGION" "$retention" "$workspace/foundation-retained.txt" <<'PY'
import json, sys
project, region, retention, state_path = sys.argv[1:]
with open(state_path) as state:
    retained_resources = state.read().splitlines()
print(json.dumps({'project': project, 'region': region, 'runtime_removed': True,
                  'retention': retention, 'retained_terraform_resources': retained_resources, 'retained': {'databases': ['(default)', 'spotci-mcp-auth'],
                  'buckets': [project + '-spotci-' + suffix for suffix in ('history', 'build', 'tfstate')],
                  'secrets': ['spotci-github-app-key', 'spotci-github-webhook-secret', 'spotci-mcp-google-oauth-client'],
                  'registry': 'spotci', 'foundation_network_and_queue': retention == 'foundation'}}, indent=2))
PY
