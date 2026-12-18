#!/usr/bin/env bash
# Run only in a freshly provisioned, dedicated Linux test VM without customer credentials.
set -Eeuo pipefail
cd "$(dirname "$0")/.."
: "${SPOTCI_EXECUTOR_ARTIFACT_DIR:=artifacts/executors}"
mkdir -p "$SPOTCI_EXECUTOR_ARTIFACT_DIR"
SPOTCI_EXECUTORS_REAL=0 go test -race ./internal/executor -v | tee "$SPOTCI_EXECUTOR_ARTIFACT_DIR/fixtures.txt"
if [[ ${SPOTCI_EXECUTORS_REAL:-0} != 1 ]]; then
  echo 'Actual executor test requires SPOTCI_EXECUTORS_REAL=1 on an isolated root-controlled Linux VM.' >&2
  exit 1
fi
[[ $(id -u) == 0 ]] || { echo 'Run on the isolated test VM as root.' >&2; exit 1; }
docker info --format '{{.ServerVersion}}' >/dev/null
# Resolve public test images once, then use their immutable digest references.
resolve_image() {
  docker pull "$1" >&2
  docker image inspect --format '{{index .RepoDigests 0}}' "$1"
}
base=$(resolve_image "${SPOTCI_EXECUTOR_TEST_BASE:-alpine:3.22}")
registry_image=$(resolve_image "${SPOTCI_EXECUTOR_TEST_REGISTRY:-registry:2}")
[[ "$base" =~ @sha256:[a-f0-9]{64}$ && "$registry_image" =~ @sha256:[a-f0-9]{64}$ ]]
registry="spotci-executor-registry-$(date +%s)-$RANDOM"
repository= tag= image=
cleanup() {
  [[ -z "$tag" ]] || docker image rm "$tag" >/dev/null 2>&1 || true
  [[ -z "$image" ]] || docker image rm "$image" >/dev/null 2>&1 || true
  docker rm -f "$registry" >/dev/null 2>&1 || true
}
trap cleanup EXIT
docker run --detach --rm --name "$registry" --publish 127.0.0.1::5000 "$registry_image" >/dev/null
host=$(docker port "$registry" 5000/tcp | head -1)
repository="$host/spotci-executor-fixture"
tag="$repository:test"
docker build --build-arg "BASE=$base" -t "$tag" scripts/executor-test >&2
docker push "$tag" >&2
image=$(docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' "$tag" | grep -F "$repository@sha256:" | head -1)
[[ "$image" =~ @sha256:[a-f0-9]{64}$ ]]
docker pull "$image" >&2
SPOTCI_EXECUTOR_TEST_IMAGE="$image" go test -race ./internal/executor -run '^TestDockerIntegration$' -count=1 -v | tee "$SPOTCI_EXECUTOR_ARTIFACT_DIR/recording.txt"
python3 - "$SPOTCI_EXECUTOR_ARTIFACT_DIR/result.json" "$base" "$registry_image" "$image" "$(git rev-parse HEAD)" <<'PY'
import json, sys
from pathlib import Path
path, base, registry, image, commit = sys.argv[1:]
Path(path).write_text(json.dumps({'actual_docker': True,'neighbor_completed': True,'metadata_and_private_network_denied': True,'cleanup': True,'base':base,'registry':registry,'image':image,'commit':commit,'reproduce':'SPOTCI_EXECUTORS_REAL=1 make demo-executors'}, indent=2)+'\n')
PY
