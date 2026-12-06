# Opt-in Claude subscription mode (docs/subscription.md): the pinned kagent Claude harness plus a
# wrapper that lets CLAUDE_CODE_OAUTH_TOKEN win over kagent's reserved ANTHROPIC_API_KEY placeholder.
# Base: harnessImages.claude in the kagent-controller ConfigMap of kagent 1.0.1. Bump it with KAGENT_VERSION.
FROM ghcr.io/kagent-dev/kagent/claude-harness@sha256:111d28bc8552469b028d91ecd2352c9d44811aba07be12b1e6868db7948f904e

USER root
# The harness runs exec.Command("claude"), which searches PATH in order. /usr/local/sbin precedes
# /usr/local/bin where the real binary lives, so the wrapper is found first and the binary is untouched.
RUN mkdir -p /usr/local/sbin
COPY --chmod=0755 claude-wrapper.sh /usr/local/sbin/claude
USER 65532:65532
