#!/usr/bin/env bash
# Run only on a dedicated disposable Ubuntu 24.04 VM without customer credentials.
set -Eeuo pipefail
cd "$(dirname "$0")/.."
[[ ${SPOTCI_ROOTLESS_DOCKER_REAL:-0} == 1 && $(id -u) == 0 ]] || { echo 'Use an isolated root-controlled Ubuntu test VM.' >&2; exit 1; }
if ! id spotci-runner >/dev/null 2>&1; then
  useradd --create-home --shell /bin/bash spotci-runner
  usermod --lock spotci-runner
fi
./image/install-rootless-docker.sh
./image/spotci-worker-isolate
: "${SPOTCI_ROOTLESS_ARTIFACT_DIR:=artifacts/rootless-docker}"
mkdir -p "$SPOTCI_ROOTLESS_ARTIFACT_DIR"
go test -race ./cmd/supervisor -run '^TestRootlessDockerBuild$' -count=1 -v | tee "$SPOTCI_ROOTLESS_ARTIFACT_DIR/recording.txt"
python3 - "$SPOTCI_ROOTLESS_ARTIFACT_DIR/result.json" "$(git rev-parse HEAD)" <<'PY'
import json, sys
from pathlib import Path
Path(sys.argv[1]).write_text(json.dumps({'actual_rootless_build':True,'metadata_denied':True,'rootful_socket_absent':True,'commit':sys.argv[2],'reproduce':'SPOTCI_ROOTLESS_DOCKER_REAL=1 scripts/demo-rootless-docker.sh'},indent=2)+'\n')
PY
