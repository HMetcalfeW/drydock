# Keep the builder tag in step with GO_VERSION in install/versions.env.
FROM --platform=$BUILDPLATFORM golang:1.27.4@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd/orchestration-filter ./cmd/orchestration-filter
COPY internal/orchestration ./internal/orchestration
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/orchestration-filter ./cmd/orchestration-filter

FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/orchestration-filter /orchestration-filter
USER 65532:65532
EXPOSE 8080
LABEL org.opencontainers.image.source="https://github.com/HMetcalfeW/drydock" \
      org.opencontainers.image.title="orchestration-filter" \
      org.opencontainers.image.description="Token-reviewing filter that guards the kagent controller for drydock orchestration clients." \
      org.opencontainers.image.licenses="Apache-2.0"
ENTRYPOINT ["/orchestration-filter"]
