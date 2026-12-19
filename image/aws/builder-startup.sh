#!/bin/bash
# The publisher prepends shell-quoted BUNDLE_URL and BUNDLE_SHA.
set -Eeuo pipefail
exec > /dev/ttyS0 2>&1
trap 'echo SPOTCI_IMAGE_BUILD_FAILED; sync; poweroff' ERR
export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y ca-certificates curl jq
build_dir=$(mktemp -d)
curl --fail --silent --show-error --retry 3 "$BUNDLE_URL" -o "$build_dir/bundle.tar.gz"
unset BUNDLE_URL
cd "$build_dir"
echo "$BUNDLE_SHA  bundle.tar.gz" | sha256sum --check
tar --extract --gzip --file bundle.tar.gz
bash provision.sh
# Launch userdata configures the controller before starting the supervisor.
systemctl disable --now spotci-supervisor.service
for unit in ssh.socket ssh.service syslog.socket rsyslog.socket rsyslog.service systemd-random-seed.service; do
    if systemctl is-active --quiet "$unit"; then
        systemctl stop "$unit"
    fi
done
bash sanitize.sh /
cd /
rm -rf "$build_dir"
mkdir -p /run/systemd/journald.conf.d
printf '[Journal]\nStorage=volatile\n' > /run/systemd/journald.conf.d/spotci-image.conf
systemctl restart systemd-journald
cloud-init clean --logs --machine-id
rm -f /etc/ssh/ssh_host_* /var/lib/systemd/random-seed
rm -rf /var/log/journal/* /var/lib/dhcp/* /var/lib/NetworkManager/*lease*
find /var/log -type f -exec truncate -s 0 {} +
sync
fstrim -a
echo "SPOTCI_IMAGE_BUILD_SUCCESS $BUNDLE_SHA"
sync
poweroff
