#!/bin/bash
set -euo pipefail
exec > /dev/ttyS0 2>&1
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
# Freeze account, log, and shutdown seed writers before cleaning the boot disk.
for unit in google-oslogin-cache.timer google-oslogin-cache.service google-guest-agent-manager.service google-guest-compat-manager.service google-guest-agent.service google-osconfig-agent.service ssh.socket ssh.service syslog.socket rsyslog.socket rsyslog.service systemd-random-seed.service; do
    if systemctl is-active --quiet "$unit"; then
        systemctl stop "$unit"
    fi
done
bash sanitize.sh /
cd /
rm -rf "$build_dir"
# Remove instance-specific state before capturing a distributable image.
# The volatile journal override lives in /run and does not survive the build.
mkdir -p /run/systemd/journald.conf.d
printf '[Journal]\nStorage=volatile\n' > /run/systemd/journald.conf.d/spotci-image.conf
systemctl restart systemd-journald
cloud-init clean --logs --machine-id
rm -f /etc/ssh/ssh_host_* /var/lib/systemd/random-seed
rm -rf /var/log/journal/* /var/lib/dhcp/* /var/lib/NetworkManager/*lease*
find /var/log -type f -exec truncate -s 0 {} +
sync
fstrim -a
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
