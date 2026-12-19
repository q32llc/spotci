#!/usr/bin/env bash
# Build a distinct shared host image; jobs never execute on the host itself.
set -Eeuo pipefail
cd "$(dirname "$0")"
export DEBIAN_FRONTEND=noninteractive
retry() {
    local attempt code
    for attempt in 1 2 3; do
        if "$@"; then return 0; else code=$?; fi
        if (( attempt < 3 )); then sleep "$((attempt * 5))"; fi
    done
    return "$code"
}
retry apt-get -q -o APT::Update::Error-Mode=any update
retry apt-get -q install -y ca-certificates curl iptables jq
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
retry apt-get -q -o APT::Update::Error-Mode=any update
retry apt-get -q install -y docker-ce docker-ce-cli containerd.io
systemctl enable --now docker.service
# Pull only explicitly approved public immutable runner images. The image
# builder uses anonymous pulls by default; a specifically authorized private
# Artifact Registry may use the builder identity only during provisioning.
config_dir=$(mktemp -d)
trap 'rm -rf "$config_dir"' EXIT
registry_host=$(cat container-registry.txt)
if [[ -n "$registry_host" ]]; then
  [[ "$registry_host" =~ ^[a-z0-9-]+-docker\.pkg\.dev$ ]] || { echo 'Invalid build registry hostname' >&2; exit 1; }
  # A short-lived builder SA token goes directly from metadata to the exact
  # private registry login via stdin. Neither the token nor its temporary
  # Docker config is recorded in the image or passed to runtime workers.
  curl --fail --silent --show-error --max-time 10 -H 'Metadata-Flavor: Google' \
    http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token | \
    jq -er .access_token | docker --config "$config_dir" login --username oauth2accesstoken --password-stdin "$registry_host" >/dev/null
fi
while IFS= read -r image; do
  [[ "$image" =~ ^[a-zA-Z0-9][a-zA-Z0-9._:/-]+@sha256:[a-f0-9]{64}$ ]] || { echo 'Container runner image must be pinned' >&2; exit 1; }
  if [[ -n "$registry_host" && "$image" != "$registry_host/"* ]]; then
      echo 'Using anonymous access for image outside the authorized registry hostname'
  fi
  printf 'Pulling approved runner image from registry: %s\n' "${image%%/*}"
  retry docker --config "$config_dir" pull "$image"
done < container-images.txt
if [[ -n "$registry_host" ]]; then docker --config "$config_dir" logout "$registry_host" >/dev/null; fi
rm -rf "$config_dir"
install -m 0755 spotci-supervisor /usr/local/sbin/spotci-supervisor
install -m 0644 spotci-container-host.service /etc/systemd/system/spotci-container-host.service
systemctl daemon-reload
systemctl enable spotci-container-host.service
apt-get clean
