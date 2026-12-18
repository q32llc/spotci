#!/usr/bin/env bash
# Live GitHub C7 acceptance. Requires a dedicated opted-in installation.
set -Eeuo pipefail
umask 077
cd "$(dirname "$0")/.."
: "${PROJECT:?set the isolated verification project}"
: "${REGION:?set the primary installation region}"
: "${GITHUB_REPOSITORY:?set the private approved fixture repository}"
: "${SPOTCI_URL:?set the authenticated console origin}"
: "${SPOTCI_CONTAINER_CONFIG_FILE:?set the installed container configuration JSON file}"
export PROJECT REGION GITHUB_REPOSITORY SPOTCI_URL SPOTCI_CONTAINER_CONFIG_FILE
export GCLOUD=${GCLOUD:-gcloud} SPOTCI_GCLOUD=${SPOTCI_GCLOUD:-${GCLOUD:-gcloud}}
request="executors-$(date -u +%Y%m%d%H%M%S)-$RANDOM"
output=${DEMO_ARTIFACTS:-/tmp/spotci-$request}
export DEMO_REQUEST="$request" DEMO_ARTIFACTS="$(realpath -m "$output")"
case "$DEMO_ARTIFACTS/" in "$(pwd -P)/"*) echo 'Save private evidence outside source checkout' >&2; exit 1;; esac
if [[ -n ${DEMO_RESUME_RUN_ID:-} ]]; then
    [[ "$DEMO_RESUME_RUN_ID" =~ ^[1-9][0-9]*$ && -n ${DEMO_ARTIFACTS:-} && -f "$DEMO_ARTIFACTS/private-evidence.json" && ! -e "$DEMO_ARTIFACTS/result.json" ]] || {
        echo 'Resume requires an exact completed run ID and the original unfinished private evidence directory' >&2; exit 1;
    }
    : "${DEMO_RESUME_RUNTIME_REVISION:?set the exact deployed revision used for the original run}"
    regressions=resume-regressions.log
elif [[ -e "$DEMO_ARTIFACTS" ]]; then
    [[ -d "$DEMO_ARTIFACTS" && -z $(find "$DEMO_ARTIFACTS" -mindepth 1 -maxdepth 1 -print -quit) ]] || { echo 'Choose a new empty private evidence directory' >&2; exit 1; }
    regressions=regressions.log
else
    mkdir -p "$DEMO_ARTIFACTS"
    regressions=regressions.log
fi
chmod 700 "$DEMO_ARTIFACTS"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
go test -race ./internal/executor ./internal/platform > "$DEMO_ARTIFACTS/$regressions"
go build -o "$work/spotci" ./cmd/spotci
export DEMO_SPOTCI="$work/spotci"
python3 -E scripts/demo-executors-github.py
