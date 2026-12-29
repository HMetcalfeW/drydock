# Keep the builder tag in step with GO_VERSION in install/versions.env.
FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd/snapshot-store ./cmd/snapshot-store
COPY internal/snapshotstore ./internal/snapshotstore
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/snapshot-store ./cmd/snapshot-store

# The store needs git. Base: kagent's golang-adk image, the one the golden actor clones with, so both ends run
# one git. Its tag is KAGENT_VERSION of install/versions.env: bump the digest with it.
FROM ghcr.io/kagent-dev/kagent/golang-adk@sha256:6dbe1c41417233d03f1b69d8ce6dd386c7aeeef0b10a0ff657e9b37fe20c2c28
COPY --from=build /out/snapshot-store /snapshot-store
USER 65532:65532
EXPOSE 8080 8443
LABEL org.opencontainers.image.source="https://github.com/HMetcalfeW/drydock" \
      org.opencontainers.image.title="snapshot-store" \
      org.opencontainers.image.description="Short-lived store of one-commit Git snapshots that sandboxed drydock agents clone read-only." \
      org.opencontainers.image.licenses="Apache-2.0"
ENTRYPOINT ["/snapshot-store"]
