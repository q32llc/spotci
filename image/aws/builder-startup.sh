#!/bin/bash
# The publisher prepends shell-quoted BUNDLE_URL and BUNDLE_SHA.
set -Eeuo pipefail
# Keep full build output in volatile storage. EC2 console output is limited
# to 64 KiB, so expose only short progress and diagnostic markers on serial.
exec 3>/dev/ttyS0
log=/run/spotci-image-build.log
exec >"$log" 2>&1
step=initialize
finish() {
    local status=$?
    if (( status != 0 )); then
        printf 'SPOTCI_IMAGE_BUILD_FAILED step=%s status=%d\n' "$step" "$status" >&3
        # Report bounded diagnostics, stripping URLs (including presigned S3
        # requests) and terminal control characters. Never emit shell tracing.
        tail -n 12 "$log" |
            sed -E 's#https?://[^[:space:]]+#<url>#g; s/[^[:print:]\t]//g' |
            cut -c1-200 |
            sed 's/^/SPOTCI_IMAGE_BUILD_ERROR /' >&3 || true
        sync
        systemctl poweroff --no-block || true
    fi
}
trap finish EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
mark() {
    step=$1
    printf 'SPOTCI_IMAGE_BUILD_STEP %s\n' "$step" >&3
}
export DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=a TERM=dumb
mark apt_configuration
cat >/etc/apt/apt.conf.d/99spotci-image-build <<'APT'
Dpkg::Use-Pty "0";
APT::Color "0";
Acquire::Retries "3";
DPkg::Lock::Timeout "120";
APT
mark apt_update
apt-get -q update
mark bootstrap_packages
apt-get -q install -y ca-certificates curl jq
mark download_bundle
build_dir=$(mktemp -d)
curl --fail --silent --show-error --retry 3 --connect-timeout 20 "$BUNDLE_URL" -o "$build_dir/bundle.tar.gz"
unset BUNDLE_URL
cd "$build_dir"
mark verify_bundle
echo "$BUNDLE_SHA  bundle.tar.gz" | sha256sum --check
tar --extract --gzip --file bundle.tar.gz
mark provision_runner
bash provision.sh
mark disable_supervisor
# Launch userdata configures the controller before starting the supervisor.
systemctl disable --now spotci-supervisor.service
for unit in ssh.socket ssh.service syslog.socket rsyslog.socket rsyslog.service systemd-random-seed.service; do
    if systemctl is-active --quiet "$unit"; then
        systemctl stop "$unit"
    fi
done
mark sanitize
bash sanitize.sh /
cd /
rm -rf "$build_dir"
rm -f /etc/apt/apt.conf.d/99spotci-image-build
mkdir -p /run/systemd/journald.conf.d
printf '[Journal]\nStorage=volatile\n' > /run/systemd/journald.conf.d/spotci-image.conf
systemctl restart systemd-journald
cloud-init clean --logs --machine-id
rm -f /etc/ssh/ssh_host_* /var/lib/systemd/random-seed
rm -rf /var/log/journal/* /var/lib/dhcp/* /var/lib/NetworkManager/*lease*
find /var/log -type f -exec truncate -s 0 {} +
mark synchronize
sync
fstrim -a
printf 'SPOTCI_IMAGE_BUILD_SUCCESS %s\n' "$BUNDLE_SHA" >&3
sync
systemctl poweroff --no-block
