# Same upstream harness pin as images/claude-subscription.
FROM ghcr.io/kagent-dev/kagent/claude-harness@sha256:555f9e9b36bb7d3640bbb8b87eb4e2bc40ee3dd2b51552fdbd4cc5de03e6a435

USER root
RUN mkdir -p /usr/local/sbin
COPY --chmod=0755 claude-wrapper.sh /usr/local/sbin/claude
USER 65532:65532
