#!/bin/bash
# Executed by the temporary image-builder systemd unit, independently of the
# guest startup script runner or serial getty.
set -Eeuo pipefail
exec 3>&1
log=/run/spotci-image-build.log
step_file=/run/spotci-image-build-step
metadata() {
    curl --fail --silent --show-error --connect-timeout 5 --max-time 20 --retry 3 \
        -H 'Metadata-Flavor: Google' "http://metadata.google.internal/computeMetadata/v1/$1"
}
# The builder can read the private staged bundle and create write-once
# completion/failure markers. Pass its temporary access token on stdin.
storage_request() {
    local token
    token=$(metadata instance/service-accounts/default/token | python3 -c 'import json,sys; print(json.load(sys.stdin)["access_token"])')
    printf 'Authorization: Bearer %s\n' "$token" |
        curl --fail --silent --show-error --retry 3 --connect-timeout 10 -H @- "$@"
}
diagnostics() {
    if [[ -f "$log" ]]; then
        tail -n 12 "$log" |
            sed -E 's#https?://[^[:space:]]+#<url>#g; s#Bearer [^[:space:]]+#Bearer <redacted>#g; s#ya29\.[a-zA-Z0-9._-]+#<redacted>#g; s/[^[:print:]\t]//g' |
            cut -c1-200
    fi
}
report_failure() {
    local code=$1 failure_url bundle_sha step
    step=$(cat "$step_file" 2>/dev/null || echo initialize)
    printf 'SPOTCI_IMAGE_BUILD_FAILED step=%s status=%s\n' "$step" "$code" >&3 || true
    diagnostics | sed 's/^/SPOTCI_IMAGE_BUILD_ERROR /' >&3 || true
    failure_url=$(metadata instance/attributes/spotci-build-failure-url) || return 1
    bundle_sha=$(metadata instance/attributes/spotci-build-sha) || return 1
    {
        printf '%s\nSPOTCI_IMAGE_BUILD_FAILED step=%s status=%s\n' "$bundle_sha" "$step" "$code"
        diagnostics
    } > /run/spotci-image-build-failure
    storage_request -H 'Content-Type: text/plain' --data-binary @/run/spotci-image-build-failure \
        "$failure_url" -o /dev/null
}
if [[ ${1:-} == --failure-only ]]; then
    # A systemd OnFailure unit reports a builder killed before its EXIT trap.
    report_failure service_failed || true
    sync
    systemctl poweroff --no-block || true
    exit
fi
exec >"$log" 2>&1
finish() {
    local code=$?
    if (( code != 0 )); then
        report_failure "$code" || true
        sync
        systemctl poweroff --no-block || true
    fi
}
trap finish EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
trap '' PIPE
mark() {
    printf '%s\n' "$1" >"$step_file"
    printf 'SPOTCI_IMAGE_BUILD_STEP %s\n' "$1" >&3 || true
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
apt-get -q -o APT::Update::Error-Mode=any update
mark bootstrap_packages
apt-get -q install -y ca-certificates curl jq
mark download_bundle
bundle_url=$(metadata instance/attributes/spotci-build-url)
bundle_sha=$(metadata instance/attributes/spotci-build-sha)
marker_url=$(metadata instance/attributes/spotci-build-marker-url)
build_dir=$(mktemp -d)
storage_request "$bundle_url" -o "$build_dir/bundle.tar.gz"
cd "$build_dir"
mark verify_bundle
echo "$bundle_sha  bundle.tar.gz" | sha256sum --check
tar --extract --gzip --file bundle.tar.gz
mark provision
bash provision.sh
# Freeze account, log, and shutdown seed writers before cleaning the boot disk.
mark sanitize
for unit in google-oslogin-cache.timer google-oslogin-cache.service google-guest-agent-manager.service google-guest-compat-manager.service google-guest-agent.service google-osconfig-agent.service ssh.socket ssh.service syslog.socket rsyslog.socket rsyslog.service systemd-random-seed.service; do
    if systemctl is-active --quiet "$unit"; then
        systemctl stop "$unit"
    fi
done
bash sanitize.sh /
cd /
rm -rf "$build_dir"
rm -f /etc/apt/apt.conf.d/99spotci-image-build
# Remove instance-specific state before capturing a distributable image.
# The volatile journal override lives in /run and does not survive the build.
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
# Publish the unique, write-once success marker only after synchronizing.
sync
storage_request -H 'Content-Type: text/plain' --data-binary "$bundle_sha" "$marker_url" -o /dev/null
printf 'SPOTCI_IMAGE_BUILD_SUCCESS\n' >&3 || true
sync
systemctl poweroff --no-block
