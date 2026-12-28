# Same upstream harness pin as images/claude-subscription.
FROM ghcr.io/kagent-dev/kagent/claude-harness@sha256:3a0ef45ebf6bff25b39f5463f106197b6ce9fac19a9371450b7c19b02d76ec9c

USER root
RUN mkdir -p /usr/local/sbin
COPY --chmod=0755 claude-wrapper.sh /usr/local/sbin/claude
USER 65532:65532
