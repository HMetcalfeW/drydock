# Mock LLM image. Base images are pinned by multi-arch index digest; keep the
# builder tag in step with GO_VERSION in install/versions.env.
FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd/mock-llm ./cmd/mock-llm
COPY internal/mockllm ./internal/mockllm
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/mock-llm ./cmd/mock-llm

FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/mock-llm /mock-llm
USER 65532:65532
EXPOSE 8080
LABEL org.opencontainers.image.source="https://github.com/HMetcalfeW/drydock" \
      org.opencontainers.image.title="mock-llm" \
      org.opencontainers.image.description="Mock model server that answers drydock test requests without calling a paid model." \
      org.opencontainers.image.licenses="Apache-2.0"
ENTRYPOINT ["/mock-llm"]
