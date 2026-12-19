#!/usr/bin/env bash
set -euo pipefail
dependencies="$(go list -deps -f '{{.ImportPath}}' \
    ./internal/platform ./internal/fleet ./internal/placement \
    ./internal/contract ./internal/executor ./internal/sizing \
    ./internal/mcp ./internal/worker ./internal/state \
    ./internal/view ./internal/identity ./internal/cost)"
if grep -E '^(github.com/q32llc/spotci/internal/providers/|github.com/aws/aws-sdk-|cloud.google.com/go/|google.golang.org/api/|golang.org/x/oauth2/google)' <<< "$dependencies"; then
    echo 'Provider-neutral packages must not depend on cloud-specific implementations.' >&2
    exit 1
fi
