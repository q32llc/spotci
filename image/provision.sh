#!/bin/bash
set -euo pipefail
# Called only by the image builder with a checksummed bundle.
cd "$(dirname "$0")"
source runner.env
export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y ca-certificates curl git iptables jq python3 nodejs make gcc libc6-dev libicu74 libssl3t64 libkrb5-3 zlib1g
curl --fail --silent --show-error --location --retry 3 --output runner.tar.gz     "https://github.com/actions/runner/releases/download/v${RUNNER_VERSION}/actions-runner-linux-x64-${RUNNER_VERSION}.tar.gz"
echo "$RUNNER_SHA256  runner.tar.gz" | sha256sum --check
useradd --create-home --shell /bin/bash spotci-runner
usermod --lock spotci-runner
./install-rootless-docker.sh
install -d -m 0755 -o spotci-runner -g spotci-runner /opt/actions-runner
tar --extract --gzip --file runner.tar.gz --directory /opt/actions-runner
chown -R spotci-runner:spotci-runner /opt/actions-runner
install -m 0755 spotci-supervisor /usr/local/sbin/spotci-supervisor
install -m 0755 spotci-worker-isolate /usr/local/sbin/spotci-worker-isolate
install -m 0644 spotci-supervisor.service /etc/systemd/system/spotci-supervisor.service
systemctl daemon-reload
systemctl enable spotci-supervisor.service
install -d -m 0700 /var/lib/spotci-supervisor
apt-get clean
