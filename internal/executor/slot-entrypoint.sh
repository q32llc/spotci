#!/bin/sh
# Install as a root-owned executable at /opt/spotci/slot-entrypoint in the
# approved, digest-pinned runner image. Runs as uid 10001 on private tmpfs.
set -eu
umask 077
mkdir -p /work/runner
cp -R --no-preserve=ownership /opt/actions-runner/. /work/runner/
cd /work/runner
IFS= read -r jit
[ -n "$jit" ]
exec ./run.sh --jitconfig "$jit"
