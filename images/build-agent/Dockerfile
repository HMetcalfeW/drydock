# The build agent's sandbox image (images/README.md): kagent's Claude harness image with the Go toolchain,
# the tools the repository's checks start and drydock-patch. It holds no credential, C compiler or cluster
# tool. Build: make build-image.

# The toolchain. The tag is GO_VERSION of install/versions.env (make lint checks it); the digest is the
# multi-arch index, which holds linux/amd64 and linux/arm64.
FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS go

# Base: harnessImages.claude in the kagent-controller ConfigMap of kagent 1.1.1. Bump it with KAGENT_VERSION.
FROM ghcr.io/kagent-dev/kagent/claude-harness@sha256:3a0ef45ebf6bff25b39f5463f106197b6ce9fac19a9371450b7c19b02d76ec9c

LABEL org.opencontainers.image.source="https://github.com/HMetcalfeW/drydock" \
  org.opencontainers.image.licenses="Apache-2.0 AND LicenseRef-Claude-Code-Terms"

USER root
# The base has bash, git, ca-certificates and ripgrep already.
RUN apk add --no-cache make curl tar unzip openssl coreutils findutils diffutils
COPY --from=go /usr/local/go /usr/local/go
RUN ln -s /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/
COPY --chmod=0755 drydock-patch /usr/local/bin/drydock-patch
# Claude Code's policy file, which it reads before any other settings and which user 65532 cannot change. Its
# deny rules hold although kagent starts Claude Code with --dangerously-skip-permissions. The directory is made
# first: COPY would give it the file's mode, and then nobody but root could open the file.
RUN install -d -m 0755 /etc/claude-code
COPY --chmod=0644 managed-settings.json /etc/claude-code/managed-settings.json
USER 65532:65532
