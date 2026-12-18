#!/usr/bin/env bash
# Exercise the actual private pilot workflow and verify disposable teardown.
set -Eeuo pipefail
cd "$(dirname "$0")/.."
: "${PROJECT:?set PROJECT}"
: "${REGION:?set REGION}"
: "${GITHUB_REPOSITORY:?set GITHUB_REPOSITORY to the private pilot repository}"
: "${SPOTCI_URL:?set SPOTCI_URL to the authenticated console origin}"
GCLOUD=${GCLOUD:-gcloud}
SPOTCI_GCLOUD=${SPOTCI_GCLOUD:-$GCLOUD}
export SPOTCI_GCLOUD
export SPOTCI_URL
request="demo-$(date -u +%Y%m%d%H%M%S)-$RANDOM"
run_id=''
output="${DEMO_ARTIFACTS:-artifacts/$request}"
mkdir -p "$output"
cleanup() {
  if [[ -n "$run_id" ]] && [[ $(gh run view "$run_id" -R "$GITHUB_REPOSITORY" --json status --jq .status 2>/dev/null) != completed ]]; then
    gh run cancel "$run_id" -R "$GITHUB_REPOSITORY" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT
go build -o "$output/spotci" ./cmd/spotci
start=$(date +%s)
gh workflow run smoke.yml -R "$GITHUB_REPOSITORY" --ref main -f "request_id=$request"
for (( i=0; i<60; i++ )); do
  run_id=$(gh run list -R "$GITHUB_REPOSITORY" --workflow smoke.yml --event workflow_dispatch --limit 50 --json databaseId,displayTitle --jq ".[] | select(.displayTitle == \"Smoke ($request)\") | .databaseId")
  [[ -z "$run_id" ]] || break
  sleep 5
done
[[ -n "$run_id" ]] || { echo 'Smoke workflow was not found' >&2; exit 1; }
# Wait for the actual GitHub runner and hosted report to complete.
for (( i=0; i<180; i++ )); do
  state=$(gh run view "$run_id" -R "$GITHUB_REPOSITORY" --json status,conclusion)
  [[ $(jq -r .status <<< "$state") != completed ]] || break
  sleep 5
done
[[ $(jq -r .status <<< "$state") == completed && $(jq -r .conclusion <<< "$state") == success ]] || { echo 'Smoke did not succeed' >&2; exit 1; }
job=$(gh api "repos/$GITHUB_REPOSITORY/actions/runs/$run_id/jobs?filter=latest" --jq '.jobs[] | select(.name == "Smoke on SpotCI")')
job_id=$(jq -er '.id' <<< "$job")
runner=$(jq -er '.runner_name | select(length>0)' <<< "$job")
jq -e '.conclusion == "success" and (.labels | index("spotci") != null)' <<< "$job" >/dev/null
# Independently verify pool teardown and the durable retirement timeline.
completed=0
for (( i=0; i<120; i++ )); do
  target=$("$GCLOUD" compute instance-groups managed describe spotci-workers --project="$PROJECT" --region="$REGION" --format='value(targetSize)')
  members=$("$GCLOUD" compute instance-groups managed list-instances spotci-workers --project="$PROJECT" --region="$REGION" --format=json)
  disks=$("$GCLOUD" compute disks list --project="$PROJECT" --filter='name~^spotci-worker-' --format=json)
  registrations=$(gh api --paginate "orgs/${GITHUB_REPOSITORY%%/*}/actions/runners?per_page=100" --jq ".runners[] | select(.name == \"$runner\") | .id")
  if [[ "$target" == 0 && $(jq length <<< "$members") == 0 && $(jq length <<< "$disks") == 0 && -z "$registrations" ]]; then
    if "$output/spotci" jobs get "$job_id" --json > "$output/timeline.json" && jq -e --arg runner "$runner" '
      .status == "completed" and .conclusion == "success" and .runner_name == $runner and (.instance_id | length > 0) and .runner_id > 0 and
      (["queued", "booting", "running", "finished", "retired"] - [.events[].kind] | length == 0)
    ' "$output/timeline.json" >/dev/null; then
      completed=1
      break
    fi
  fi
  sleep 5
done
[[ "$completed" == 1 ]] || { echo 'Disposable teardown or durable retirement evidence is incomplete' >&2; exit 1; }
jq -n --arg request "$request" --arg revision "$(git rev-parse HEAD)" --arg elapsed "$(( $(date +%s) - start ))" --arg job_id "$job_id" '{request:$request,revision:$revision,job_id:$job_id,elapsed_seconds:($elapsed|tonumber),target_size:0,instances:0,job_disks:0,stale_registrations:0,backend:"SpotCI"}' > "$output/result.json"
rm -f "$output/spotci"
printf 'Demo succeeded. Private evidence at %s\n' "$output"
