ARG BASE
FROM ${BASE}
RUN mkdir -p /opt/spotci
COPY slot-entrypoint.sh /opt/spotci/slot-entrypoint
RUN chmod 0555 /opt/spotci/slot-entrypoint
USER 10001:10001
