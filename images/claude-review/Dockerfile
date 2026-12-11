# Same upstream harness pin as images/claude-subscription.
FROM ghcr.io/kagent-dev/kagent/claude-harness@sha256:111d28bc8552469b028d91ecd2352c9d44811aba07be12b1e6868db7948f904e

USER root
RUN mkdir -p /usr/local/sbin
COPY --chmod=0755 claude-wrapper.sh /usr/local/sbin/claude
USER 65532:65532
