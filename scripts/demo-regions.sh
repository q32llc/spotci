#!/usr/bin/env bash
# Provider-neutral simulated lifecycle and isolated two-region deployment acceptance.
set -Eeuo pipefail
umask 077
cd "$(dirname "$0")/.."
request="regions-$(date -u +%Y%m%d%H%M%S)-$RANDOM"
checkout=$(pwd -P)
export DEMO_REQUEST="$request" DEMO_ARTIFACTS="$(realpath -m "${DEMO_ARTIFACTS:-/tmp/spotci-$request}")"
case "$DEMO_ARTIFACTS/" in "$checkout/"*|/home/erik/work/projects/spotci/core/*|/home/erik/work/projects/spotci/enterprise/*)
    echo 'DEMO_ARTIFACTS must be outside repository checkouts' >&2; exit 1 ;;
esac
mkdir -p "$DEMO_ARTIFACTS"
chmod 700 "$DEMO_ARTIFACTS"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
go test -race -v ./internal/placement > "$DEMO_ARTIFACTS/simulated-provider.log"
go test -race ./internal/platform ./internal/view ./internal/mcp > "$DEMO_ARTIFACTS/regressions.log"
go build -buildvcs=false -o "$work/spotci" ./cmd/spotci
export DEMO_SPOTCI="$work/spotci" GCLOUD=${GCLOUD:-gcloud}
export SPOTCI_GCLOUD=${SPOTCI_GCLOUD:-$GCLOUD}
python3 -E scripts/demo-regions.py
