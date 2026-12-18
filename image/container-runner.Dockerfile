# Build from the core checkout, specifying a digest-pinned Ubuntu 24.04 base.
ARG BASE
FROM ${BASE}
COPY image/runner.env /tmp/runner.env
RUN set -eux; . /tmp/runner.env; apt-get update; apt-get install -y ca-certificates curl git jq python3 nodejs make gcc libc6-dev libicu74 libssl3t64 libkrb5-3 zlib1g; mkdir -p /opt/actions-runner /opt/spotci; curl --fail --silent --show-error --location --retry 3 -o /tmp/runner.tar.gz "https://github.com/actions/runner/releases/download/v${RUNNER_VERSION}/actions-runner-linux-x64-${RUNNER_VERSION}.tar.gz"; echo "$RUNNER_SHA256  /tmp/runner.tar.gz" | sha256sum --check; tar -xzf /tmp/runner.tar.gz -C /opt/actions-runner; rm -f /tmp/runner.tar.gz /tmp/runner.env; rm -rf /var/lib/apt/lists/*; useradd -u 10001 -M -s /bin/bash spotci-slot
COPY internal/executor/slot-entrypoint.sh /opt/spotci/slot-entrypoint
RUN chmod 0555 /opt/spotci/slot-entrypoint
ENV HOME=/work
USER 10001:10001
