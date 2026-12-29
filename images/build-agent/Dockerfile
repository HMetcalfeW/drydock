# The build agent's sandbox image (images/README.md): kagent's Claude harness image with the Go toolchain,
# the tools the repository's checks start and drydock-patch. It holds no credential, C compiler or cluster
# tool. Build: make build-image.

# The toolchain. The tag is GO_VERSION of install/versions.env (make lint checks it); the digest is the
# multi-arch index, which holds linux/amd64 and linux/arm64.
FROM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS go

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
USER 65532:65532
