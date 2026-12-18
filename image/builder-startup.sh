#!/bin/bash
set -euo pipefail
exec > >(tee -a /var/log/spotci-image-build.log /dev/ttyS0) 2>&1
trap 'echo SPOTCI_IMAGE_BUILD_FAILED; sync; poweroff' ERR
metadata() {
    curl --fail --silent --show-error -H 'Metadata-Flavor: Google'         "http://metadata.google.internal/computeMetadata/v1/$1"
}
export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y ca-certificates curl jq
bundle_url=$(metadata instance/attributes/spotci-build-url)
bundle_sha=$(metadata instance/attributes/spotci-build-sha)
marker_url=$(metadata instance/attributes/spotci-build-marker-url)
token=$(metadata instance/service-accounts/default/token | jq -er .access_token)
build_dir=$(mktemp -d)
curl --fail --silent --show-error --retry 3 -H "Authorization: Bearer $token"     "$bundle_url" -o "$build_dir/bundle.tar.gz"
unset token
cd "$build_dir"
echo "$bundle_sha  bundle.tar.gz" | sha256sum --check
tar --extract --gzip --file bundle.tar.gz
bash provision.sh
cd /
rm -rf "$build_dir"
# Publish a unique, write-once marker only once provisioning has succeeded.
# Request a fresh metadata token because dependency installation can take time.
sync
token=$(metadata instance/service-accounts/default/token | jq -er .access_token)
curl --fail --silent --show-error --retry 3 -H "Authorization: Bearer $token" \
    -H 'Content-Type: text/plain' --data-binary "$bundle_sha" "$marker_url" -o /dev/null
unset token
echo SPOTCI_IMAGE_BUILD_SUCCESS
sync
poweroff
