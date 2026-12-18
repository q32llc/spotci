#!/usr/bin/env bash
set -Eeuo pipefail
cd "$(dirname "$0")/.."
: "${PROJECT:?set the dedicated project}"
: "${GITHUB_REPOSITORY:?set the private recovery repository}"
GCLOUD=${GCLOUD:-gcloud}
if [[ "$GCLOUD" == *gcloud-erik && -z "${GOOGLE_APPLICATION_CREDENTIALS:-}" ]]; then
  export GOOGLE_APPLICATION_CREDENTIALS="$HOME/.config/gcloud-erik/application_default_credentials.json"
fi
export TF_IN_AUTOMATION=1 TF_INPUT=0
"$GCLOUD" services enable sts.googleapis.com cloudresourcemanager.googleapis.com cloudbilling.googleapis.com --project="$PROJECT" --quiet
repository_id=$(gh api "repos/$GITHUB_REPOSITORY" --jq '.id | tostring')
[[ $(gh api "repos/$GITHUB_REPOSITORY" --jq .private) == true ]] || { echo 'Recovery requires a private trusted repository' >&2; exit 1; }
terraform -chdir=terraform/recovery init -input=false -reconfigure -backend-config="bucket=$PROJECT-spotci-tfstate" -backend-config=prefix=recovery
plan=$(mktemp)
trap 'rm -f "$plan"' EXIT
terraform -chdir=terraform/recovery plan -input=false -out="$plan" -var="project=$PROJECT" -var="repository=$GITHUB_REPOSITORY" -var="repository_id=$repository_id"
terraform -chdir=terraform/recovery apply -input=false "$plan"
terraform -chdir=terraform/recovery output -json
