# Keep the builder tag in step with GO_VERSION in install/versions.env.
FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd/snapshot-store ./cmd/snapshot-store
COPY internal/snapshotstore ./internal/snapshotstore
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/snapshot-store ./cmd/snapshot-store

# The store needs git. It comes from kagent's golang-adk image, the one the golden actor clones with, so
# both ends run one git. Its tag is KAGENT_VERSION of install/versions.env: bump the digest with it.
# Nothing runs in this stage.
FROM ghcr.io/kagent-dev/kagent/golang-adk@sha256:6dbe1c41417233d03f1b69d8ce6dd386c7aeeef0b10a0ff657e9b37fe20c2c28 AS kagent

# The file tree of the image: git, its libraries and their package records, which let a scanner see them.
# It runs on the build platform, so nothing is emulated.
FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS tree
COPY --from=kagent /lib/apk/db/installed /installed
COPY --from=kagent /etc/os-release /tree/etc/os-release
COPY --from=kagent /lib/ld-musl-*.so.1 /tree/lib/
COPY --from=kagent /usr/lib/libpcre2-8.so.0 /usr/lib/libz.so.1 /tree/usr/lib/
COPY --from=kagent /usr/bin/git /tree/usr/bin/git
# The loader itself answers libc.musl-<arch>.so.1.
RUN set -e; \
    mkdir -p /tree/lib/apk/db; \
    awk 'BEGIN{RS="";ORS="\n\n"} /(^|\n)P:(git|musl|pcre2|zlib)\n/' /installed >/tree/lib/apk/db/installed; \
    for p in git musl pcre2 zlib; do \
      grep -qx "P:$p" /tree/lib/apk/db/installed || { echo "no package record for $p" >&2; exit 1; }; \
    done; \
    for f in /tree/usr/bin/git /tree/usr/lib/*; do \
      dynamic="$(readelf -d "$f")"; \
      for lib in $(printf '%s\n' "$dynamic" | sed -n 's/.*(NEEDED).*\[\(.*\)\]$/\1/p'); do \
        case "$lib" in libc.musl-*.so.1) continue ;; esac; \
        [ -e "/tree/usr/lib/$lib" ] || [ -e "/tree/lib/$lib" ] || { echo "$f needs $lib, which is not in the image" >&2; exit 1; }; \
      done; \
    done

FROM scratch
COPY --from=tree /tree /
COPY --from=build /out/snapshot-store /snapshot-store
USER 65532:65532
ENV PATH=/usr/bin
EXPOSE 8080 8443
LABEL org.opencontainers.image.source="https://github.com/HMetcalfeW/drydock" \
      org.opencontainers.image.title="snapshot-store" \
      org.opencontainers.image.description="Short-lived store of one-commit Git snapshots that sandboxed drydock agents clone read-only." \
      org.opencontainers.image.licenses="Apache-2.0"
ENTRYPOINT ["/snapshot-store"]
