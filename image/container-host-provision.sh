#!/usr/bin/env bash
# Build a distinct shared host image; jobs never execute on the host itself.
set -Eeuo pipefail
cd "$(dirname "$0")"
export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y ca-certificates curl iptables jq
install -m 0755 -d /etc/apt/keyrings
curl --fail --silent --show-error --location --retry 3 https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/spotci-docker.asc
chmod 0644 /etc/apt/keyrings/spotci-docker.asc
. /etc/os-release
[[ "$ID" == ubuntu && "$VERSION_CODENAME" == noble ]]
cat > /etc/apt/sources.list.d/spotci-docker.sources <<EOF
Types: deb
URIs: https://download.docker.com/linux/ubuntu
Suites: $VERSION_CODENAME
Components: stable
Architectures: $(dpkg --print-architecture)
Signed-By: /etc/apt/keyrings/spotci-docker.asc
EOF
apt-get update
apt-get install -y docker-ce docker-ce-cli containerd.io
systemctl enable --now docker.service
# Pull only explicitly approved public immutable runner images. The image
# builder needs no registry login, and no Docker credential config is retained.
config_dir=$(mktemp -d)
trap 'rm -rf "$config_dir"' EXIT
while IFS= read -r image; do
  [[ "$image" =~ ^[a-zA-Z0-9][a-zA-Z0-9._:/-]+@sha256:[a-f0-9]{64}$ ]] || { echo 'Container runner image must be pinned' >&2; exit 1; }
  docker --config "$config_dir" pull "$image"
done < container-images.txt
install -m 0755 spotci-supervisor /usr/local/sbin/spotci-supervisor
install -m 0644 spotci-container-host.service /etc/systemd/system/spotci-container-host.service
systemctl daemon-reload
systemctl enable spotci-container-host.service
apt-get clean
