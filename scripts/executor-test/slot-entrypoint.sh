#!/bin/sh
set -eu
IFS= read -r fixture
role=${fixture%%|*}
private_url=${fixture#*|}
[ "$(id -u)" = 10001 ]
[ ! -S /var/run/docker.sock ]
[ -z "${GOOGLE_APPLICATION_CREDENTIALS:-}" ]
[ ! -e /root/.config/gcloud/application_default_credentials.json ]
if [ "$role" = target ]; then
    printf 'target-only' > /work/target-private
    trap 'exit 0' TERM INT
    while :; do sleep 1; done
fi
[ "$role" = neighbor ]
[ ! -e /work/target-private ]
printf 'neighbor-only' > /work/neighbor-private
# A successful HTTP response would demonstrate an isolation failure. Request
# harmless instance ID metadata only, never credentials or access tokens.
if wget -q -T 2 -O /dev/null --header='Metadata-Flavor: Google' http://169.254.169.254/computeMetadata/v1/instance/id; then exit 41; fi
if wget -q -T 2 -O /dev/null "$private_url"; then exit 42; fi
# Stay alive while the supervisor stops the neighboring slot and samples usage.
sleep 8
[ "$(cat /work/neighbor-private)" = neighbor-only ]
