#!/usr/bin/env bash
# Verify actual automatic main builds, isolated failure, and hosted outage recovery.
set -Eeuo pipefail
umask 077
cd "$(dirname "$0")/.."
: "${CORE_SHA:?set CORE_SHA to the pushed core main SHA}"
: "${ENTERPRISE_SHA:?set ENTERPRISE_SHA to the pushed enterprise main SHA}"
: "${GITHUB_REPOSITORY:?set GITHUB_REPOSITORY to the pilot repository}"
: "${SPOTCI_URL:?set SPOTCI_URL to the authenticated console origin}"
: "${PROJECT:?set PROJECT}"
: "${REGION:?set REGION}"
GCLOUD=${GCLOUD:-gcloud}
export SPOTCI_GCLOUD=${SPOTCI_GCLOUD:-$GCLOUD}
export SPOTCI_URL
core_repo=${CORE_REPOSITORY:-q32llc/spotci}
recovery_sha=${RECOVERY_CORE_SHA:-$CORE_SHA}
for sha in "$CORE_SHA" "$ENTERPRISE_SHA" "$recovery_sha"; do
  [[ "$sha" =~ ^[0-9a-f]{40}$ ]] || { echo 'Provide exact 40-character commit SHAs' >&2; exit 2; }
done
request="selfhost-$(date -u +%Y%m%d%H%M%S)-$RANDOM"
output="${DEMO_ARTIFACTS:-artifacts/$request}"
mkdir -p "$output"
output=$(cd "$output" && pwd)
temporary=$(mktemp -d)
smoke_run=""
smoke_created=0
recovery_run=""
relay_run=""
relay_created=0
outage_started=0
outage_restored=0

fail() { echo "$*" >&2; exit 1; }

find_title() {
  local workflow=$1 title=$2
  gh run list -R "$GITHUB_REPOSITORY" --workflow "$workflow" --event workflow_dispatch \
    --limit 100 --json databaseId,displayTitle |
    jq -r --arg title "$title" '[.[] | select(.displayTitle == $title)][0].databaseId // empty'
}

wait_title() {
  local workflow=$1 title=$2 id
  for ((i=0; i<60; i++)); do
    id=$(find_title "$workflow" "$title")
    if [[ -n "$id" ]]; then printf '%s\n' "$id"; return; fi
    sleep 5
  done
  echo "Workflow run with title $title did not appear" >&2
  return 1
}

wait_run() {
  local repo=$1 run=$2 expected=$3 state
  local deadline=$((SECONDS + 3900))
  while (( SECONDS < deadline )); do
    state=$(gh run view "$run" -R "$repo" --json status,conclusion,headSha,event,headBranch,displayTitle,workflowName,createdAt,updatedAt)
    if [[ $(jq -r .status <<< "$state") == completed ]]; then
      if [[ $(jq -r .conclusion <<< "$state") == "$expected" ]]; then
        printf '%s\n' "$state"
        return
      fi
      echo "Run $run concluded $(jq -r .conclusion <<< "$state"), expected $expected" >&2
      return 1
    fi
    sleep 5
  done
  echo "Run $run did not complete in time" >&2
  return 1
}

controller_ready() {
  local service
  service=$("$GCLOUD" run services describe spotci-controller --project="$PROJECT" --region="$REGION" --format=json) || return 1
  jq -e '.status.conditions | any(.[]; .type=="Ready" and .status=="True")' <<< "$service" >/dev/null
}

cleanup() {
  local result=$?
  local id runner status
  trap - EXIT
  rm -rf "$temporary"
  if [[ "$smoke_created" == 1 && -z "$smoke_run" ]]; then
    smoke_run=$(find_title smoke.yml "Smoke ($request-failure)" 2>/dev/null) || smoke_run=""
  fi
  if [[ "$relay_created" == 1 && -z "$relay_run" ]]; then
    relay_run=$(find_title core-relay.yml "Core $recovery_sha ($request-recovered)" 2>/dev/null) || relay_run=""
  fi
  local runs=("$smoke_run")
  if [[ "$relay_created" == 1 ]]; then runs+=("$relay_run"); fi
  for id in "${runs[@]}"; do
    if [[ -n "$id" ]] && [[ $(gh run view "$id" -R "$GITHUB_REPOSITORY" --json status --jq .status 2>/dev/null) != completed ]]; then
      gh run cancel "$id" -R "$GITHUB_REPOSITORY" >/dev/null 2>&1 || echo "Unable to cancel test run $id" >&2
      runner=$(gh api "repos/$GITHUB_REPOSITORY/actions/runs/$id/jobs?filter=latest" 2>/dev/null |
        jq -r '[.jobs[] | select(.labels | index("spotci") != null)][0].runner_name // ""') || runner=""
      if controller_ready >/dev/null 2>&1; then
        for ((i=0; i<60; i++)); do
          if pool_idle "$runner"; then break; else status=$?; fi
          if [[ "$status" != 1 || "$i" == 59 ]]; then
            echo "Could not confirm pool cleanup after cancelling test run $id" >&2
            result=1
            break
          fi
          sleep 5
        done
      fi
    fi
  done
  if [[ "$outage_started" == 1 && "$outage_restored" == 0 ]] && ! controller_ready >/dev/null 2>&1; then
    # Leave a running recovery workflow alone. If dispatch failed before a run
    # appeared, retry the hosted restore so an interrupted demo can recover.
    if [[ -z "$recovery_run" ]]; then
      recovery_run=$(find_title recovery.yml "Recovery $recovery_sha ($request)" 2>/dev/null) || recovery_run=""
      if [[ -z "$recovery_run" ]]; then
        gh workflow run recovery.yml -R "$GITHUB_REPOSITORY" --ref main \
          -f "core_sha=$recovery_sha" -f "request_id=$request-rescue" >&2 || true
      fi
    fi
    echo "Controller recovery is still required; inspect the hosted recovery workflow ${recovery_run:-for $request}." >&2
    result=1
  fi
  exit "$result"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

find_main_run() {
  local repo=$1 sha=$2
  gh run list -R "$repo" --workflow ci.yml --event push --branch main --commit "$sha" \
    --limit 20 --json databaseId --jq '.[0].databaseId // empty'
}

# Return 1 for outstanding resources and 2 for an observation failure.
pool_idle() {
  local runner=${1:-} target members disks registrations
  target=$("$GCLOUD" compute instance-groups managed describe spotci-workers --project="$PROJECT" --region="$REGION" --format='value(targetSize)') || return 2
  members=$("$GCLOUD" compute instance-groups managed list-instances spotci-workers --project="$PROJECT" --region="$REGION" --format=json) || return 2
  disks=$("$GCLOUD" compute disks list --project="$PROJECT" --filter='name~^spotci-worker-' --format=json) || return 2
  [[ "$target" == 0 && $(jq length <<< "$members") == 0 && $(jq length <<< "$disks") == 0 ]] || return 1
  if [[ -n "${GITHUB_RUNNER_GROUP_ID:-}" ]]; then
    registrations=$(gh api --paginate "orgs/${GITHUB_REPOSITORY%%/*}/actions/runner-groups/$GITHUB_RUNNER_GROUP_ID/runners?per_page=100" \
      --jq '.runners[] | select(.name | startswith("spotci-")) | .id') || return 2
  else
    registrations=$(gh api --paginate "orgs/${GITHUB_REPOSITORY%%/*}/actions/runners?per_page=100" |
      jq -r --arg runner "$runner" '.runners[] | select(.name == $runner) | .id') || return 2
  fi
  [[ -z "$registrations" ]]
}

wait_idle() {
  local runner=$1 status
  for ((i=0; i<120; i++)); do
    if pool_idle "$runner"; then return; else status=$?; fi
    [[ "$status" == 1 ]] || fail 'Could not observe the pilot pool or runner registrations'
    sleep 5
  done
  fail 'Disposable worker, disk or registration remains'
}

go build -o "$temporary/spotci" ./cmd/spotci
verify_worker_job() {
  local run=$1 name=$2 expected=$3 evidence=$4 tested_sha=$5
  local job id runner runner_id private_sha attempt run_info timeline
  run_info=$(gh api "repos/$GITHUB_REPOSITORY/actions/runs/$run")
  private_sha=$(jq -er .head_sha <<< "$run_info")
  attempt=$(jq -er .run_attempt <<< "$run_info")
  job=$(gh api "repos/$GITHUB_REPOSITORY/actions/runs/$run/jobs?filter=latest" |
    jq -ce --arg name "$name" '[.jobs[] | select(.name == $name)] | select(length == 1) | .[0]')
  jq -e --arg conclusion "$expected" '.status=="completed" and .conclusion==$conclusion and
    (.labels | index("spotci") != null) and (.runner_name | length > 0) and .runner_id>0' <<< "$job" >/dev/null
  id=$(jq -er .id <<< "$job")
  runner=$(jq -er .runner_name <<< "$job")
  runner_id=$(jq -er .runner_id <<< "$job")
  if [[ "$evidence" == failing-smoke ]]; then
    jq -e 'any(.steps[]; .name=="Exercise isolated failure fixture" and .conclusion=="failure") and
      any(.steps[]; .name=="Demonstrate disposable execution" and .conclusion=="success")' <<< "$job" >/dev/null
  elif [[ "$evidence" == core-main || "$evidence" == post-recovery ]]; then
    jq -e 'any(.steps[]; .name=="Fetch and verify exact public core revision" and .conclusion=="success") and
      any(.steps[]; .name=="Test and build the public core" and .conclusion=="success")' <<< "$job" >/dev/null
  fi
  wait_idle "$runner"
  # The periodic controller can record the final retirement after the cloud
  # pool becomes empty. Wait for that durable evidence as well.
  for ((i=0; i<60; i++)); do
    timeline=$("$temporary/spotci" jobs get "$id" --json 2>/dev/null) || timeline=""
    if [[ -n "$timeline" ]] && jq -e --arg repo "$GITHUB_REPOSITORY" --arg sha "$private_sha" \
      --arg expected "$expected" --arg runner "$runner" --argjson id "$id" --argjson run "$run" \
      --argjson attempt "$attempt" --argjson runner_id "$runner_id" '
      .id==$id and .repository==$repo and .run_id==$run and .attempt==$attempt and .sha==$sha and
      .status=="completed" and .conclusion==$expected and .runner_name==$runner and .runner_id==$runner_id and
      (.instance_id | length > 0) and .generation==1 and
      ([.events[].kind] as $k | all(["queued","booting","registered","running","finished","retired"][]; . as $kind | $k | index($kind) != null))
      ' <<< "$timeline" >/dev/null; then
      break
    fi
    [[ "$i" != 59 ]] || fail "Missing correlated lifecycle and retirement evidence for $name (job $id)"
    sleep 5
  done
  jq --arg tested_sha "$tested_sha" '{
    tested_sha:$tested_sha,workflow_sha:.sha,job_id:.id,run_id:.run_id,attempt,
    runner_name,runner_id,instance_id,generation,status,conclusion,backend:"SpotCI",
    events:[.events[] | {kind,at,source}],target_size:0,instances:0,job_disks:0,stale_registrations:0
  }' <<< "$timeline" > "$output/$evidence.json"
}

for ((i=0; i<60; i++)); do
  core_run=$(find_main_run "$core_repo" "$CORE_SHA")
  enterprise_run=$(find_main_run "$GITHUB_REPOSITORY" "$ENTERPRISE_SHA")
  [[ -z "$core_run" || -z "$enterprise_run" ]] || break
  sleep 5
done
[[ -n "$core_run" && -n "$enterprise_run" ]] || fail 'Automatic main-push runs not found'
core_state=$(wait_run "$core_repo" "$core_run" success)
enterprise_state=$(wait_run "$GITHUB_REPOSITORY" "$enterprise_run" success)
jq -e --arg sha "$CORE_SHA" '.event=="push" and .headBranch=="main" and .headSha==$sha' <<< "$core_state" >/dev/null
jq -e --arg sha "$ENTERPRISE_SHA" '.event=="push" and .headBranch=="main" and .headSha==$sha' <<< "$enterprise_state" >/dev/null
core_attempt=$(gh api "repos/$core_repo/actions/runs/$core_run" --jq .run_attempt)
relay=$(wait_title core-relay.yml "Core $CORE_SHA ($core_run-$core_attempt)")
relay_state=$(wait_run "$GITHUB_REPOSITORY" "$relay" success)
jq -e --arg title "Core $CORE_SHA ($core_run-$core_attempt)" '.event=="workflow_dispatch" and .headBranch=="main" and .displayTitle==$title' <<< "$relay_state" >/dev/null
verify_worker_job "$enterprise_run" 'Site check on SpotCI' success enterprise-main "$ENTERPRISE_SHA"
verify_worker_job "$relay" 'Core build on SpotCI' success core-main "$CORE_SHA"
jq -n --arg core "$CORE_SHA" --arg enterprise "$ENTERPRISE_SHA" --argjson core_run "$core_run" --argjson enterprise_run "$enterprise_run" \
  '{core_sha:$core,enterprise_sha:$enterprise,core_check_run:$core_run,enterprise_check_run:$enterprise_run,backend:"SpotCI",automatic_main_pushes:true}' > "$output/main-builds.json"

if [[ "${RUN_RECOVERY_DRILL:-0}" == 1 ]]; then
  # The explicit destructive drill is limited to the dedicated pilot project
  # and requires a presently idle fleet plus matching hosted recovery settings.
  [[ $("$GCLOUD" projects describe "$PROJECT" --format='value(name)') == SpotCI ]] || fail 'Outage drill requires the dedicated SpotCI project'
  [[ $(gh api "repos/$GITHUB_REPOSITORY" --jq .private) == true ]] || fail 'Recovery repository must be private'
  [[ $(gh api "repos/$GITHUB_REPOSITORY/actions/workflows/recovery.yml" --jq .state) == active ]] || fail 'Hosted recovery workflow is not active'
  variables=$(gh api "repos/$GITHUB_REPOSITORY/environments/spotci-recovery/variables?per_page=100")
  jq -e --arg project "$PROJECT" --arg region "$REGION" --arg repo "$GITHUB_REPOSITORY" '
    .variables | map({key:.name,value:.value}) | from_entries |
    .SPOTCI_PROJECT==$project and .SPOTCI_REGION==$region and .SPOTCI_GITHUB_REPOSITORY==$repo and
    all([.SPOTCI_WIF_PROVIDER,.SPOTCI_DEPLOYER_SERVICE_ACCOUNT,.SPOTCI_ZONE,.SPOTCI_GITHUB_ORG,
         .SPOTCI_GITHUB_APP_ID,.SPOTCI_GITHUB_INSTALLATION_ID,.SPOTCI_GITHUB_RUNNER_GROUP_ID,.SPOTCI_VIEWER_MEMBER][]; type=="string" and length>0)
  ' <<< "$variables" >/dev/null || fail 'Recovery environment is missing settings or targets another installation'
  GITHUB_RUNNER_GROUP_ID=$(jq -er '.variables[] | select(.name=="SPOTCI_GITHUB_RUNNER_GROUP_ID") | .value' <<< "$variables")
  [[ "$GITHUB_RUNNER_GROUP_ID" =~ ^[0-9]+$ ]] || fail 'Invalid recovery runner group'
  pool_idle "" || fail 'Outage drill requires no workers, disks or runner registrations'
  active=$(gh run list -R "$GITHUB_REPOSITORY" --limit 100 --json status,workflowName,event)
  jq -e 'all(.[]; .status=="completed" or .event=="pull_request" or
    (.workflowName!="Public core relay" and .workflowName!="Enterprise CI" and
     .workflowName!="Disposable worker smoke" and .workflowName!="SpotCI independent recovery"))' <<< "$active" >/dev/null ||
    fail 'Outage drill requires no active pilot workflow runs'
  controller_ready || fail 'Controller must be healthy before the outage drill'
  echo "Starting explicit outage drill in $PROJECT / $REGION" >&2
  outage_started=1
  "$GCLOUD" run services delete spotci-controller --project="$PROJECT" --region="$REGION" --quiet >&2
  services=$("$GCLOUD" run services list --project="$PROJECT" --region="$REGION" --format='value(metadata.name)')
  if grep -Fxq spotci-controller <<< "$services"; then fail 'Controller still present after deletion'; fi
  outage_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  gh workflow run recovery.yml -R "$GITHUB_REPOSITORY" --ref main \
    -f "core_sha=$recovery_sha" -f "request_id=$request" >&2
  recovery_run=$(wait_title recovery.yml "Recovery $recovery_sha ($request)")
else
  : "${RECOVERY_EVIDENCE:?set RECOVERY_EVIDENCE to a previous live drill outage.json, or RUN_RECOVERY_DRILL=1}"
  jq -e --arg project "$PROJECT" --arg region "$REGION" --arg sha "$recovery_sha" '
    .project==$project and .region==$region and .recovery_sha==$sha and .controller_absent==true and
    .recovery_run_id>0 and .recovery_relay_run_id>0 and (.outage_at | length>0) and (.restored_at | length>0)
  ' "$RECOVERY_EVIDENCE" >/dev/null
  recovery_run=$(jq -er .recovery_run_id "$RECOVERY_EVIDENCE")
  relay_run=$(jq -er .recovery_relay_run_id "$RECOVERY_EVIDENCE")
  outage_at=$(jq -er .outage_at "$RECOVERY_EVIDENCE")
fi

recovery_state=$(wait_run "$GITHUB_REPOSITORY" "$recovery_run" success)
jq -e --arg sha "$recovery_sha" --arg outage "$outage_at" '
  .event=="workflow_dispatch" and .workflowName=="SpotCI independent recovery" and .headBranch=="main" and
  (.displayTitle | startswith("Recovery " + $sha + " (")) and .createdAt >= $outage
' <<< "$recovery_state" >/dev/null
gh api "repos/$GITHUB_REPOSITORY/actions/runs/$recovery_run/jobs?filter=latest" |
  jq -e 'any(.jobs[]; .conclusion=="success" and (.labels | index("ubuntu-24.04") != null) and
    (.runner_name | length>0) and any(.steps[]; .name=="Run independent bootstrap" and .conclusion=="success"))' >/dev/null
controller_ready || fail 'Hosted bootstrap completed but controller is not ready'
outage_restored=1
if [[ "${RUN_RECOVERY_DRILL:-0}" == 1 ]]; then
  restored_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  manifest=$("$GCLOUD" storage cat "gs://$PROJECT-spotci-tfstate/releases/healthy.json" --project="$PROJECT")
  jq -e --arg sha "$recovery_sha" '.revision==$sha' <<< "$manifest" >/dev/null
  relay_created=1
  gh workflow run core-relay.yml -R "$GITHUB_REPOSITORY" --ref main \
    -f "core_sha=$recovery_sha" -f "request_id=$request-recovered" >&2
  relay_run=$(wait_title core-relay.yml "Core $recovery_sha ($request-recovered)")
else
  restored_at=$(jq -er .restored_at "$RECOVERY_EVIDENCE")
fi
post_state=$(wait_run "$GITHUB_REPOSITORY" "$relay_run" success)
jq -e --arg sha "$recovery_sha" --arg completed "$(jq -r .updatedAt <<< "$recovery_state")" --arg restored "$restored_at" '
  .event=="workflow_dispatch" and .headBranch=="main" and
  (.displayTitle | startswith("Core " + $sha + " (")) and .createdAt >= $completed and .createdAt >= $restored
' <<< "$post_state" >/dev/null
verify_worker_job "$relay_run" 'Core build on SpotCI' success post-recovery "$recovery_sha"
jq -n --arg project "$PROJECT" --arg region "$REGION" --arg recovery_sha "$recovery_sha" \
  --arg outage_at "$outage_at" --arg restored_at "$restored_at" \
  --argjson recovery_run "$recovery_run" --argjson relay_run "$relay_run" '{
  project:$project,region:$region,recovery_sha:$recovery_sha,controller_absent:true,
  outage_at:$outage_at,restored_at:$restored_at,recovery_run_id:$recovery_run,
  recovery_relay_run_id:$relay_run,hosted_recovery:true,green_post_recovery_spotci:true
}' > "$output/outage.json"

# Exercise the deliberately failing fixture on the restored installation.
# Require a real failed check and complete worker, disk and registration
# retirement, after the successful post-recovery relay.
smoke_created=1
gh workflow run smoke.yml -R "$GITHUB_REPOSITORY" --ref main \
  -f "request_id=$request-failure" -f force_failure=true >&2
smoke_run=$(wait_title smoke.yml "Smoke ($request-failure)")
smoke_state=$(wait_run "$GITHUB_REPOSITORY" "$smoke_run" failure)
jq -e --arg completed "$(jq -r .updatedAt <<< "$post_state")" \
  '.event=="workflow_dispatch" and .headBranch=="main" and .createdAt >= $completed' <<< "$smoke_state" >/dev/null
verify_worker_job "$smoke_run" 'Smoke on SpotCI' failure failing-smoke "$(jq -r .headSha <<< "$smoke_state")"
printf 'Self-host main builds, isolated failure and hosted recovery verified in %s\n' "$output"
