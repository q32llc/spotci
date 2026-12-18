#!/usr/bin/env bash
# Verify auto-triggered main checks for the specified already-pushed revisions.
set -Eeuo pipefail
cd "$(dirname "$0")/.."
: "${CORE_SHA:?set CORE_SHA to the pushed core main SHA}"
: "${ENTERPRISE_SHA:?set ENTERPRISE_SHA to the pushed enterprise main SHA}"
: "${GITHUB_REPOSITORY:?set GITHUB_REPOSITORY to the pilot repository}"
: "${SPOTCI_URL:?set SPOTCI_URL to the authenticated console origin}"
: "${PROJECT:?set PROJECT}"
: "${REGION:?set REGION}"
core_repo=${CORE_REPOSITORY:-q32llc/spotci}
request="selfhost-$(date -u +%Y%m%d%H%M%S)"
output="${DEMO_ARTIFACTS:-artifacts/$request}"
mkdir -p "$output"
find_run() {
  local repo=$1 sha=$2
  gh run list -R "$repo" --workflow ci.yml --event push --commit "$sha" --limit 20 --json databaseId,headSha,event --jq '.[0].databaseId // empty'
}
for (( i=0; i<60; i++ )); do
  core_run=$(find_run "$core_repo" "$CORE_SHA")
  enterprise_run=$(find_run "$GITHUB_REPOSITORY" "$ENTERPRISE_SHA")
  [[ -z "$core_run" || -z "$enterprise_run" ]] || break
  sleep 5
done
[[ -n "$core_run" && -n "$enterprise_run" ]]
for (( i=0; i<240; i++ )); do
  core_state=$(gh run view "$core_run" -R "$core_repo" --json status,conclusion,headSha,event)
  enterprise_state=$(gh run view "$enterprise_run" -R "$GITHUB_REPOSITORY" --json status,conclusion,headSha,event)
  [[ $(jq -r .status <<< "$core_state") != completed || $(jq -r .status <<< "$enterprise_state") != completed ]] || break
  sleep 5
done
jq -e --arg sha "$CORE_SHA" '.status=="completed" and .conclusion=="success" and .event=="push" and .headSha==$sha' <<< "$core_state" >/dev/null
jq -e --arg sha "$ENTERPRISE_SHA" '.status=="completed" and .conclusion=="success" and .event=="push" and .headSha==$sha' <<< "$enterprise_state" >/dev/null
enterprise_job=$(gh api "repos/$GITHUB_REPOSITORY/actions/runs/$enterprise_run/jobs?filter=latest" --jq '.jobs[] | select(.name == "Site check on SpotCI")')
relay=$(gh run list -R "$GITHUB_REPOSITORY" --workflow core-relay.yml --event workflow_dispatch --limit 100 --json databaseId,displayTitle --jq ".[] | select(.displayTitle | startswith(\"Core $CORE_SHA ($core_run-\")) | .databaseId" | head -1)
[[ -n "$relay" ]]
core_job=$(gh api "repos/$GITHUB_REPOSITORY/actions/runs/$relay/jobs?filter=latest" --jq '.jobs[] | select(.name == "Core build on SpotCI")')
for job in "$enterprise_job" "$core_job"; do
  jq -e '.conclusion=="success" and (.labels | index("spotci") != null) and (.runner_name | length > 0)' <<< "$job" >/dev/null
done
# Verify the end-to-end timeline and disk/registration teardown with another fixture.
DEMO_ARTIFACTS="$output/smoke" ./scripts/demo-job.sh
jq -n --arg core "$CORE_SHA" --arg enterprise "$ENTERPRISE_SHA" '{core_sha:$core,enterprise_sha:$enterprise,backend:"SpotCI",automatic_main_pushes:true}' > "$output/main-builds.json"
# Recovery requires a separate, actual hosted restoration and subsequent push.
: "${RECOVERY_RUN_ID:?provide the completed hosted recovery run ID from the outage drill}"
recovery=$(gh run view "$RECOVERY_RUN_ID" -R "$GITHUB_REPOSITORY" --json status,conclusion,event,workflowName)
jq -e '.status=="completed" and .conclusion=="success" and .event=="workflow_dispatch" and .workflowName=="SpotCI independent recovery"' <<< "$recovery" >/dev/null
printf 'Self-host checks and recovery confirmed in %s\n' "$output"
