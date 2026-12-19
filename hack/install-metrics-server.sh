#!/bin/bash -p
# Installs metrics-server into kube-system from the pinned, sha256-verified upstream manifest, so
# `kubectl top` and the resource-metrics API (metrics.k8s.io/v1beta1) work on kind. kind only: the
# --kubelet-insecure-tls edit is wrong for any cluster whose kubelets serve a verifiable certificate.
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM" "$@"
require_kind_platform

if [ "$#" -ne 0 ]; then
  log "usage: install-metrics-server.sh"
  exit 2
fi

[[ "${METRICS_SERVER_VERSION:-}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
  die "METRICS_SERVER_VERSION must be X.Y.Z in install/versions.env"
[[ "${METRICS_SERVER_SHA256:-}" =~ ^[0123456789abcdef]{64}$ ]] ||
  die "METRICS_SERVER_SHA256 must be 64 lowercase hex in install/versions.env"
[[ "${METRICS_SERVER_IMAGE_DIGEST:-}" =~ ^sha256:[0123456789abcdef]{64}$ ]] ||
  die "METRICS_SERVER_IMAGE_DIGEST must be sha256:<64 lowercase hex> in install/versions.env"

KUBECTL="$(trusted_tool kubectl)"
use_cluster_kubeconfig

manifest="$ROOT/.cache/metrics-server-v$METRICS_SERVER_VERSION-components.yaml"
log "fetching metrics-server v$METRICS_SERVER_VERSION manifest"
fetch_verified \
  "https://github.com/kubernetes-sigs/metrics-server/releases/download/v$METRICS_SERVER_VERSION/components.yaml" \
  "$manifest" "$METRICS_SERVER_SHA256"

# kind's kubelets serve a self-signed certificate, which metrics-server refuses without
# --kubelet-insecure-tls (kind only; see docs/architecture.md). The edits are made once, in memory, on
# the verified text, so the applied text is a pure function of the pins and a re-run changes nothing.
# Each anchor is a whole line of the pinned manifest and must match exactly once; any other shape
# (a moved anchor, a second container, the flag already present) fails here, before kubectl runs.
# The CPU request is lowered, like every other component's, so the stack fits a 2 vCPU node.
render_manifest() {
  awk -v image="        image: registry.k8s.io/metrics-server/metrics-server:v$METRICS_SERVER_VERSION" \
    -v digest="$METRICS_SERVER_IMAGE_DIGEST" '
    index($0, "kubelet-insecure-tls") { flag_present = 1 }
    $0 == "      - args:" { print; print "        - --kubelet-insecure-tls"; args_n++; next }
    $0 == image { print $0 "@" digest; image_n++; next }
    $0 == "            cpu: 100m" { print "            cpu: 25m"; cpu_n++; next }
    { print }
    END { if (flag_present || args_n != 1 || image_n != 1 || cpu_n != 1) exit 1 }
  ' "$1"
}

if ! rendered="$(render_manifest "$manifest")"; then
  die "metrics-server v$METRICS_SERVER_VERSION manifest has an unexpected shape; update the edits in hack/install-metrics-server.sh"
fi

log "installing metrics-server v$METRICS_SERVER_VERSION"
printf '%s\n' "$rendered" | "$KUBECTL" apply --server-side -f -
"$KUBECTL" -n kube-system rollout status deployment/metrics-server --timeout=5m
"$KUBECTL" wait --for=condition=Available apiservice/v1beta1.metrics.k8s.io --timeout=2m
