#!/usr/bin/env bash
# Regenerates the JSON schemas kubeconform validates the chart's custom resources against, from the
# pinned CRDs (kagent-crds KAGENT_VERSION, agentgateway-crds AGENTGATEWAY_VERSION, Gateway API
# GATEWAY_API_VERSION), and diffs them against the committed install/crd-schemas/. Needs network
# access to ghcr.io, cr.agentgateway.dev and github.com, but no cluster.
#
#   hack/crd-schemas.sh           check (fails on drift)
#   hack/crd-schemas.sh --update  replace the committed schemas with fresh ones
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

COMMITTED="$ROOT/install/crd-schemas"

# Every custom resource kind the chart or test/e2e/testdata renders, as group/Kind. Only these are
# committed: the agentgateway Backend schema is the one left out. A kind that is rendered but
# missing here fails hack/lint-chart.sh with "could not find schema"; add it and run --update.
KINDS="agentgateway.dev/AgentgatewayModel,agentgateway.dev/AgentgatewayParameters,agentgateway.dev/AgentgatewayPolicy"
KINDS="$KINDS,api.kagent.dev/Agent,api.kagent.dev/AgentTemplate,api.kagent.dev/EgressPolicy,api.kagent.dev/Harness,api.kagent.dev/ModelConfig"
KINDS="$KINDS,gateway.networking.k8s.io/Gateway,gateway.networking.k8s.io/HTTPRoute"

generate_into() {
  local out="$1" scratch="$2" crds
  crds="$ROOT/.cache/gateway-api-v$GATEWAY_API_VERSION-standard-install.yaml"
  fetch_verified \
    "https://github.com/kubernetes-sigs/gateway-api/releases/download/v$GATEWAY_API_VERSION/standard-install.yaml" \
    "$crds" "$GATEWAY_API_SHA256"
  # The charts are pulled by the digests install/oci-digests.txt records, like the ones make install pulls.
  local kagent_digest gateway_digest
  kagent_digest="$(oci_digest "ghcr.io/kagent-dev/kagent/helm/kagent-crds:$KAGENT_VERSION")"
  gateway_digest="$(oci_digest "cr.agentgateway.dev/charts/agentgateway-crds:v$AGENTGATEWAY_VERSION")"
  # From /, because helm takes a folder in the working directory with the chart's name before the registry.
  (cd / && helm template kagent-crds "oci://ghcr.io/kagent-dev/kagent/helm/kagent-crds@$kagent_digest") \
    >"$scratch/kagent.yaml" || die "helm template of kagent-crds failed"
  (cd / && helm template agentgateway-crds "oci://cr.agentgateway.dev/charts/agentgateway-crds@$gateway_digest") \
    >"$scratch/agentgateway.yaml" || die "helm template of agentgateway-crds failed"
  (cd "$ROOT" && go run ./hack/crdschemas -out "$out" -kinds "$KINDS" "$crds" "$scratch/kagent.yaml" "$scratch/agentgateway.yaml") ||
    die "schema generation failed"
}

scratch=""
main() {
  local mode="${1:-}"
  case "$mode" in
    "" | --update) ;;
    *)
      log "usage: crd-schemas.sh [--update]"
      exit 2
      ;;
  esac
  require_cmd helm "run hack/tools.sh"
  require_cmd go "install Go $GO_VERSION"
  scratch="$(mktemp -d)"
  trap 'rm -rf "$scratch"' EXIT
  generate_into "$scratch/out" "$scratch"

  if [ "$mode" = "--update" ]; then
    rm -rf "$COMMITTED"
    mkdir -p "$(dirname "$COMMITTED")"
    cp -R "$scratch/out" "$COMMITTED"
    chmod -R u+rwX,go+rX "$COMMITTED"
    log "updated install/crd-schemas"
    return 0
  fi

  [ -d "$COMMITTED" ] || die "install/crd-schemas is missing; run hack/crd-schemas.sh --update"
  if ! diff -rq "$COMMITTED" "$scratch/out"; then
    die "install/crd-schemas has drifted; run hack/crd-schemas.sh --update and review the diff"
  fi
  log "no drift"
}

main "$@"
