#!/usr/bin/env bash
# Uninstall an idle installation, preserving its data or archiving its foundation.
set -Eeuo pipefail
cd "$(dirname "$0")/.."
: "${PROJECT:?set the intended dedicated GCP project}"
: "${REGION:?set the installation region}"
: "${VERIFIED_RELEASE_MANIFEST:?use the verified release uninstaller}"
[[ ${1:-} == foundation || ${1:-} == archive ]] || { echo 'Choose foundation or archive retention.' >&2; exit 2; }
retention=$1
GCLOUD=${GCLOUD:-gcloud}
TF=${TF:-terraform}
export TF_IN_AUTOMATION=1 TF_INPUT=0
umask 077
source scripts/runtime-settings.sh
bucket="$PROJECT-spotci-tfstate"
"$GCLOUD" projects describe "$PROJECT" --format='table(projectId,name,lifecycleState)'
workspace=$(mktemp -d)
trap 'rm -rf "$workspace"' EXIT
"$TF" -chdir=terraform/runtime init -input=false -reconfigure -backend-config="bucket=$bucket" -backend-config=prefix=runtime
load_runtime_settings
: "${ZONE:?set the installation zone}"
: "${GITHUB_ORG:?set GitHub organization}"
: "${GITHUB_REPOSITORY:?set GitHub repository}"
: "${GITHUB_APP_ID:?set GitHub App ID}"
: "${GITHUB_INSTALLATION_ID:?set GitHub installation ID}"
: "${GITHUB_RUNNER_GROUP_ID:?set GitHub runner group ID}"
: "${VIEWER_MEMBER:?set authorized Google identity}"
[[ "$ZONE" == "$REGION"-* ]] || { echo 'ZONE must be in REGION' >&2; exit 1; }

worker_groups() {
  local inventory configured_group
  configured_group=$(jq -r '.container_config // {} | if .=="" then {} elif type=="string" then fromjson else . end | .managed_pool.name // ""' <<< "$runtime_settings") || return 2
  inventory=$("$GCLOUD" compute instance-groups managed list --project="$PROJECT" --format=json) || return 2
  jq -er --arg configured "$configured_group" 'if type=="array" then [.[] | select(.name == $configured or (.name | test("^spotci-workers($|-)")))] else error("invalid group inventory") end' <<< "$inventory"
}
idle_workers() {
  local groups descriptors name location target workers disks
  groups=$(worker_groups) || return 2
  descriptors=$(jq -r '.[] | if .region==null then error("unexpected zonal SpotCI worker group") else [.name, (.region | split("/") | last)] | @tsv end' <<< "$groups") || return 2
  while IFS=$'\t' read -r name location; do
    [[ -n "$name" ]] || continue
    target=$("$GCLOUD" compute instance-groups managed describe "$name" --region="$location" --project="$PROJECT" --format='value(targetSize)') || return 2
    workers=$("$GCLOUD" compute instance-groups managed list-instances "$name" --region="$location" --project="$PROJECT" --format=json) || return 2
    [[ "$target" == 0 ]] || return 1
    if ! jq -e 'type=="array" and length==0' <<< "$workers" >/dev/null; then return 1; fi
  done <<< "$descriptors"
  disks=$("$GCLOUD" compute disks list --project="$PROJECT" --filter='name~"^spotci-(worker|container-host)-"' --format=json) || return 2
  jq -e 'type=="array" and length==0' <<< "$disks" >/dev/null
}
# Disable opted-in speculation before the idle gate. Running workers keep
# executing; any pending or idle warm allocation can retire on reconciliation.
if jq -e '(.prewarm_budget_micros // 0 | tonumber)>0' <<< "$runtime_settings" >/dev/null; then
  services=$("$GCLOUD" run services list --project="$PROJECT" --region="$REGION" --format=json)
  if jq -e 'any(.[]; .metadata.name=="spotci-controller")' <<< "$services" >/dev/null; then
    "$GCLOUD" run services update spotci-controller --region="$REGION" --project="$PROJECT" --update-env-vars=SPOTCI_PREWARM_BUDGET_MICROS=0 --quiet >/dev/null
    # Let a previously active reconciliation lease expire and retire the old
    # warm plan before checking all sized groups.
    for ((i=0;i<36;i++)); do
      if idle_workers; then
        if (( i >= 18 )); then break; fi
      else
        status=$?
        [[ "$status" == 1 ]] || { echo 'Unable to verify worker inventory.' >&2; exit 1; }
      fi
      sleep 5
    done
  fi
fi
if ! idle_workers; then
  echo 'Drain all worker groups (including pending or warm capacity) before uninstalling.' >&2
  exit 1
fi
service=$(jq -er .service_image "$VERIFIED_RELEASE_MANIFEST")
runner=$(jq -er .runner_image "$VERIFIED_RELEASE_MANIFEST")
build_runtime_args
runtime_args+=(-var="service_image=$service" -var="runner_image=$runner")
remote_mcp=false
if [[ ${ENABLE_REMOTE_MCP:-0} == 1 || ${ENABLE_REMOTE_MCP:-0} == true ]]; then remote_mcp=true; fi
runtime_args+=(-var="enable_remote_mcp=$remote_mcp")
runtime_state=$("$TF" -chdir=terraform/runtime show -json)
jq -e 'type=="object"' <<< "$runtime_state" >/dev/null
if jq -e '[.values.root_module.resources[]? | select(.mode == "managed")] | length>0' <<< "$runtime_state" >/dev/null; then
  "$TF" -chdir=terraform/runtime plan -destroy -input=false -out="$workspace/runtime.plan" "${runtime_args[@]}"
  idle_workers || { echo 'Worker capacity changed before runtime destruction.' >&2; exit 1; }
  "$TF" -chdir=terraform/runtime apply -input=false "$workspace/runtime.plan"
fi
post_state=$("$TF" -chdir=terraform/runtime show -json)
jq -e 'type=="object"' <<< "$post_state" >/dev/null
if jq -e '[.values.root_module.resources[]? | select(.mode == "managed")] | length>0' <<< "$post_state" >/dev/null; then
  echo 'Runtime state still contains resources after destruction.' >&2
  exit 1
fi
services=$("$GCLOUD" run services list --project="$PROJECT" --region="$REGION" --format=json)
if ! jq -e 'type=="array" and all(.[]; (.metadata.name | startswith("spotci-") | not))' <<< "$services" >/dev/null; then
  echo 'SpotCI runtime services remain after destruction.' >&2
  exit 1
fi
remaining=$(worker_groups)
if ! jq -e 'length==0' <<< "$remaining" >/dev/null || ! idle_workers; then
  echo 'SpotCI worker groups or disks remain; inspect them before declaring teardown complete.' >&2
  exit 1
fi
"$TF" -chdir=terraform/foundation init -input=false -reconfigure -backend-config="bucket=$bucket" -backend-config=prefix=foundation
if [[ "$retention" == archive ]]; then
  active_queue=$(foundation_queue_name)
  active_queue=${active_queue:-${SPOTCI_RECONCILE_QUEUE_NAME:-spotci-reconcile}}
  # Preserve state, database, history, secrets, and artifact storage while removing
  # the idle network and queue. The exact retained
  # Terraform resources stay in state so a later install can restore the rest.
  "$TF" -chdir=terraform/foundation plan -destroy -input=false -out="$workspace/foundation.plan" \
    -target=google_cloud_tasks_queue.reconcile -target=google_compute_subnetwork.worker \
    -target=google_compute_network.worker -var="project=$PROJECT" -var="region=$REGION" -var="reconcile_queue_name=$active_queue"
  "$TF" -chdir=terraform/foundation apply -input=false "$workspace/foundation.plan"
fi
foundation_state=$("$TF" -chdir=terraform/foundation show -json)
jq -e 'type=="object"' <<< "$foundation_state" >/dev/null
printf '%s' "$foundation_state" > "$workspace/foundation-retained.json"
python3 - "$PROJECT" "$REGION" "$retention" "$workspace/foundation-retained.json" <<'PY'
import json, sys
project, region, retention, state_path = sys.argv[1:]
with open(state_path) as state:
    resources = json.load(state).get('values', {}).get('root_module', {}).get('resources', [])
def names(resource_type, field):
    return sorted(r['values'][field] for r in resources
                  if r['type'] == resource_type and r.get('values', {}).get(field))
registry = names('google_artifact_registry_repository', 'repository_id')
network = any(r['type'] in ('google_compute_network', 'google_compute_subnetwork',
                            'google_cloud_tasks_queue') for r in resources)
if retention == 'archive' and network:
    raise SystemExit('Network or queue remains in archive-retention state.')
print(json.dumps({'project': project, 'region': region, 'runtime_removed': True,
                  'retention': retention, 'retained_terraform_resources': sorted(r['address'] for r in resources),
                  'retained': {'databases': names('google_firestore_database', 'name'),
                  'buckets': sorted(set(names('google_storage_bucket', 'name') + [project + '-spotci-tfstate'])),
                  'secrets': names('google_secret_manager_secret', 'secret_id'),
                  'registry': registry[0] if registry else None, 'foundation_network_and_queue': network}}, indent=2))
PY
