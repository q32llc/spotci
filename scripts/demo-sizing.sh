#!/usr/bin/env bash
# C4 deterministic replay and deployed, isolated sizing acceptance.
set -Eeuo pipefail
umask 077
cd "$(dirname "$0")/.."
request="sizing-$(date -u +%Y%m%d%H%M%S)-$RANDOM"
checkout=$(pwd -P)
output=${DEMO_ARTIFACTS:-/tmp/spotci-$request}
export DEMO_REQUEST="$request" DEMO_ARTIFACTS="$(realpath -m "$output")"
case "$DEMO_ARTIFACTS/" in "$checkout/"*|/home/erik/work/projects/spotci/core/*|/home/erik/work/projects/spotci/enterprise/*)
    echo 'DEMO_ARTIFACTS must be outside repository checkouts' >&2; exit 1 ;;
esac
mkdir -p "$DEMO_ARTIFACTS"
chmod 700 "$DEMO_ARTIFACTS"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
go test -race -v ./internal/sizing > "$DEMO_ARTIFACTS/replay.log"
go test -race ./internal/platform ./internal/view ./internal/mcp ./cmd/spotci > "$DEMO_ARTIFACTS/regressions.log"
go build -buildvcs=false -o "$work/spotci" ./cmd/spotci
export DEMO_SPOTCI="$work/spotci" GCLOUD=${GCLOUD:-gcloud}
export SPOTCI_GCLOUD=${SPOTCI_GCLOUD:-$GCLOUD}
python3 -E scripts/demo-sizing.py
