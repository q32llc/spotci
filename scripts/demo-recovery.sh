#!/usr/bin/env bash
# Live C3 acceptance. Interrupt only the correlated disposable pilot worker.
set -Eeuo pipefail
umask 077
cd "$(dirname "$0")/.."
: "${PROJECT:?set PROJECT}"
: "${REGION:?set REGION}"
: "${GITHUB_REPOSITORY:?set the private pilot repository}"
: "${SPOTCI_URL:?set authenticated console origin}"
: "${SPOTCI_MCP_URL:?set remote MCP endpoint}"
: "${SPOTCI_MCP_WRITE_TOKEN_FILE:?set actual OAuth operator write token file}"
export PROJECT REGION GITHUB_REPOSITORY SPOTCI_URL SPOTCI_MCP_URL SPOTCI_MCP_WRITE_TOKEN_FILE
export GCLOUD=${GCLOUD:-gcloud}
export SPOTCI_GCLOUD=${SPOTCI_GCLOUD:-$GCLOUD}
request="recovery-$(date -u +%Y%m%d%H%M%S)-$RANDOM"
output=${DEMO_ARTIFACTS:-/tmp/spotci-$request}
export DEMO_REQUEST="$request" DEMO_ARTIFACTS="$(realpath -m "$output")"
# Evidence contains private GitHub and cloud identifiers.
case "$DEMO_ARTIFACTS/" in "$(pwd)/"*|/home/erik/work/projects/spotci/core/*|/home/erik/work/projects/spotci/enterprise/*)
    echo 'DEMO_ARTIFACTS must be outside repository checkouts' >&2; exit 1 ;;
esac
mkdir -p "$DEMO_ARTIFACTS"
chmod 700 "$DEMO_ARTIFACTS"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
go test -race ./internal/platform ./internal/remoteauth ./internal/view ./internal/mcp > "$DEMO_ARTIFACTS/regressions.log"
go build -o "$work/spotci" ./cmd/spotci
export DEMO_SPOTCI="$work/spotci"
python3 -E scripts/demo-recovery.py
