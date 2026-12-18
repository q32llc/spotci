#!/usr/bin/env bash
# Live C2 acceptance using a trusted private workflow.
set -Eeuo pipefail
umask 077
cd "$(dirname "$0")/.."
: "${PROJECT:?set PROJECT}"
: "${REGION:?set REGION}"
: "${GITHUB_REPOSITORY:?set private pilot repository}"
: "${SPOTCI_URL:?set the console origin}"
: "${SPOTCI_MCP_URL:?set the remote MCP endpoint URL}"
: "${SPOTCI_MCP_ACCESS_TOKEN_FILE:?set the actual OAuth access token file}"
export PROJECT REGION GITHUB_REPOSITORY SPOTCI_URL SPOTCI_MCP_URL SPOTCI_MCP_ACCESS_TOKEN_FILE
export GCLOUD=${GCLOUD:-gcloud}
export SPOTCI_GCLOUD=${SPOTCI_GCLOUD:-$GCLOUD}
request="queue-$(date -u +%Y%m%d%H%M%S)-$RANDOM"
output=${DEMO_ARTIFACTS:-/tmp/spotci-$request}
mkdir -p "$output"
chmod 700 "$output"
export DEMO_REQUEST="$request" DEMO_ARTIFACTS="$(realpath "$output")"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
go test ./internal/platform ./internal/remoteauth > "$output/regressions.log"
go build -o "$work/spotci" ./cmd/spotci
export DEMO_SPOTCI="$work/spotci"
python3 scripts/demo-queue.py
