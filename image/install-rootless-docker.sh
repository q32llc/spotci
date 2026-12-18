#!/usr/bin/env bash
# Provision a disposable image only. Shared container hosts use a different image.
set -Eeuo pipefail
[[ $(id -u) == 0 ]]
export DEBIAN_FRONTEND=noninteractive
# Prevent package post-install hooks from starting a privileged daemon.
systemctl mask docker.service docker.socket containerd.service
install -m 0755 -d /etc/apt/keyrings
curl --fail --silent --show-error --location --retry 3 https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/spotci-docker.asc
chmod 0644 /etc/apt/keyrings/spotci-docker.asc
. /etc/os-release
[[ "$ID" == ubuntu && "$VERSION_CODENAME" == noble ]] || { echo 'Rootless worker packages require Ubuntu 24.04' >&2; exit 1; }
cat > /etc/apt/sources.list.d/spotci-docker.sources <<EOF
Types: deb
URIs: https://download.docker.com/linux/ubuntu
Suites: $VERSION_CODENAME
Components: stable
Architectures: $(dpkg --print-architecture)
Signed-By: /etc/apt/keyrings/spotci-docker.asc
EOF
apt-get update
apt-get install -y apparmor procps iproute2 iptables uidmap slirp4netns fuse-overlayfs dbus-user-session docker-ce docker-ce-cli containerd.io docker-ce-rootless-extras docker-buildx-plugin
[[ ! -S /var/run/docker.sock ]]
command -v dockerd-rootless.sh >/dev/null
# Verify the image's dedicated runner account has disjoint subordinate IDs.
for file in /etc/subuid /etc/subgid; do
  awk -F: '$1 == "spotci-runner" {sum += $3} END {exit !(sum >= 65536)}' "$file" || { echo 'Runner requires subordinate UID/GID range' >&2; exit 1; }
done

# Ubuntu 24.04 restricts unprivileged user namespaces. Load the package's
# specific RootlessKit profile, or add a narrowly attached profile if a newer
# package names the executable docker-rootlesskit. Never disable the system
# AppArmor user-namespace restriction.
rootlesskit=$(command -v docker-rootlesskit || command -v rootlesskit)
if [[ $(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null || echo 0) == 1 ]]; then
  profile=$(grep -lF "$rootlesskit" /etc/apparmor.d/* 2>/dev/null | head -1 || true)
  if [[ -n "$profile" ]] && grep -q 'userns,' "$profile"; then
    apparmor_parser -r "$profile"
  else
    profile=/etc/apparmor.d/spotci-rootlesskit
    cat > "$profile" <<EOF
abi <abi/4.0>,
include <tunables/global>

profile spotci-rootlesskit "$rootlesskit" flags=(unconfined) {
  userns,
}
EOF
    apparmor_parser -r "$profile"
  fi
fi
