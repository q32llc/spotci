#!/bin/bash
set -euo pipefail
# Accept a filesystem root so the scrub can also be tested against an isolated tree.
root=${1:?filesystem root required}
[[ "$root" == /* && -f "$root/etc/passwd" ]]
base=${root%/}
# A publisher account (including an alias for UID 0) must never enter an image.
if ! awk -F: '
    ($3 == 0 && $1 != "root") ||
    ($3 >= 1000 && $3 < 65534 && $1 != "ubuntu" && $1 != "spotci-runner") { exit 1 }
' "$base/etc/passwd"; then
    echo 'Unexpected local account in image; refusing capture.' >&2
    exit 1
fi
shopt -s nullglob dotglob
for home in "$base"/home/*; do
    case "${home##*/}" in
        ubuntu|spotci-runner) [[ -d "$home" && ! -L "$home" ]] ;;
        *) echo 'Unexpected home directory in image; refusing capture.' >&2; exit 1 ;;
    esac
done
for home in "$base"/root "$base"/home/*; do
    [[ -d "$home" ]] || continue
    find "$home" -xdev -name .ssh -prune -exec rm -rf -- {} +
    find "$home" -xdev -type f \( -name authorized_keys -o -name authorized_keys2 -o -name .bash_history -o -name .zsh_history \) -delete
done
# Account utilities retain previous versions which can contain deleted users.
rm -f "$base"/etc/{passwd-,shadow-,group-,gshadow-,subuid-,subgid-}
rm -f "$base"/etc/ssh/ssh_host_* "$base"/etc/oslogin_passwd.cache* "$base"/etc/oslogin_group.cache*
rm -rf "$base"/var/lib/google/google_users "$base"/var/lib/google/google_accounts_daemon "$base"/var/cache/google-oslogin
for directory in "$base"/var/google-users.d "$base"/var/google-sudoers.d; do
    [[ -d "$directory" ]] || continue
    find "$directory" -mindepth 1 -maxdepth 1 ! -name README ! -name README.md -exec rm -rf -- {} +
done
