#!/bin/bash
# The publisher prepends BUNDLE_URL, BUNDLE_SHA and STATUS_PUT_URL into a
# root-only script executed by a dedicated systemd unit.
set -Eeuo pipefail
# Preserve systemd's stdout. Opening ttyS0 directly races getty startup,
# and a terminal hangup can abort the build mid-provisioning.
exec 3>&1
log=/run/spotci-image-build.log
exec >"$log" 2>&1
step=initialize

status() {
    # The scoped PUT URL writes only the current build's private status object.
    # The Ubuntu cloud image has Python 3 before package installation. Never
    # let urllib print an exception containing the signed request URL.
    STATUS_PUT_URL="$STATUS_PUT_URL" python3 - "$BUNDLE_SHA" "$step" "$1" "${2:-0}" "$log" <<'PY'
import json
import os
import re
import sys
from urllib.request import Request, HTTPRedirectHandler, build_opener

class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None

sha, step, state, code, path = sys.argv[1:]
diagnostics = []
if state in ('failed', 'retrying'):
    with open(path, 'rb') as log:
        log.seek(max(0, os.fstat(log.fileno()).st_size - 8192))
        for line in log.read().decode(errors='replace').splitlines()[-12:]:
            line = re.sub(r'https?://\S+', '<url>', line)
            line = ''.join(c for c in line if c.isprintable())
            diagnostics.append(line[:200])
body = json.dumps({'sha': sha, 'step': step, 'state': state, 'exit_code': int(code),
                   'diagnostics': diagnostics}).encode()
try:
    request = Request(os.environ['STATUS_PUT_URL'], data=body, method='PUT')
    with build_opener(NoRedirect).open(request, timeout=15) as response:
        if response.status != 200:
            sys.exit(1)
except Exception:
    sys.exit(1)
PY
}

finish() {
    local code=$?
    if (( code != 0 )); then
        status failed "$code" || true
        printf 'SPOTCI_IMAGE_BUILD_FAILED step=%s status=%d\n' "$step" "$code" >&3 || true
        tail -n 12 "$log" |
            sed -E 's#https?://[^[:space:]]+#<url>#g; s/[^[:print:]\t]//g' |
            cut -c1-200 |
            sed 's/^/SPOTCI_IMAGE_BUILD_ERROR /' >&3 || true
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
    step=$1
    status progress || { printf 'SPOTCI_IMAGE_BUILD_STATUS_UNAVAILABLE\n' >&3 || true; }
    printf 'SPOTCI_IMAGE_BUILD_STEP %s\n' "$step" >&3 || true
}
retry_package_command() {
    local attempt code
    for attempt in 1 2 3; do
        if "$@"; then
            return 0
        else
            code=$?
        fi
        if (( attempt < 3 )); then
            status retrying "$code" || true
            sleep "$((attempt * 5))"
        fi
    done
    return "$code"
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
retry_package_command apt-get -q -o APT::Update::Error-Mode=any update
mark bootstrap_packages
retry_package_command apt-get -q install -y ca-certificates curl jq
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
status success
printf 'SPOTCI_IMAGE_BUILD_SUCCESS %s\n' "$BUNDLE_SHA" >&3 || true
sync
systemctl poweroff --no-block
