#!/usr/bin/env bash
# Regenerates the JSON schemas kubeconform validates against, and diffs them against the committed ones:
# install/crd-schemas/ from the pinned CRDs (kagent-crds KAGENT_VERSION, agentgateway-crds
# AGENTGATEWAY_VERSION, Gateway API GATEWAY_API_VERSION), and install/core-schemas/ from
# yannh/kubernetes-json-schema at KUBERNETES_JSON_SCHEMA_REF for KUBERNETES_VERSION, descriptions
# stripped. Needs network access to ghcr.io, cr.agentgateway.dev, github.com and
# raw.githubusercontent.com, but no cluster. hack/lint-chart.sh reads both directories and needs none.
#
#   hack/crd-schemas.sh           check (fails on drift)
#   hack/crd-schemas.sh --update  replace the committed schemas with fresh ones
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

NAMES="crd-schemas core-schemas" # the directories under install/

# Every custom resource kind the chart or test/e2e/testdata renders, as group/Kind. Only these are
# committed: the agentgateway Backend schema is the one left out. A kind that is rendered but
# missing here fails hack/lint-chart.sh with "could not find schema"; add it and run --update.
KINDS="agentgateway.dev/AgentgatewayModel,agentgateway.dev/AgentgatewayParameters,agentgateway.dev/AgentgatewayPolicy"
KINDS="$KINDS,api.kagent.dev/Agent,api.kagent.dev/AgentTemplate,api.kagent.dev/EgressPolicy,api.kagent.dev/Harness,api.kagent.dev/ModelConfig"
KINDS="$KINDS,gateway.networking.k8s.io/Gateway,gateway.networking.k8s.io/HTTPRoute"

# Every core Kubernetes kind the chart, charts/testdata/golden or test/e2e/testdata renders, as the file
# name kubeconform asks for: <kind>[-<first label of the API group>]-<version>. A kind that is rendered
# but missing here fails hack/lint-chart.sh with "could not find schema"; add it here and to coreKinds in
# hack/crd_schemas_test.go, then run --update.
CORE_KINDS="configmap-v1 resourcequota-v1 service-v1 serviceaccount-v1"
CORE_KINDS="$CORE_KINDS deployment-apps-v1 networkpolicy-networking-v1"
CORE_KINDS="$CORE_KINDS clusterrole-rbac-v1 clusterrolebinding-rbac-v1 role-rbac-v1 rolebinding-rbac-v1"
CORE_KINDS="$CORE_KINDS validatingadmissionpolicy-admissionregistration-v1"
CORE_KINDS="$CORE_KINDS validatingadmissionpolicybinding-admissionregistration-v1"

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

# generate_core_into OUT SCRATCH: downloads each core schema (fetch_get bounds the tries and logs the HTTP
# status of a failure), strips it, and records what the files were made from, which hack/lint-chart.sh
# compares with install/versions.env.
generate_core_into() {
  local out="$1" scratch="$2" base name files=()
  base="https://raw.githubusercontent.com/yannh/kubernetes-json-schema/$KUBERNETES_JSON_SCHEMA_REF/v$KUBERNETES_VERSION-standalone-strict"
  mkdir "$scratch/core-download"
  for name in $CORE_KINDS; do
    fetch_get "$base/$name.json" --max-time 60 -o "$scratch/core-download/$name.json" ||
      die "download failed: $base/$name.json"
    files+=("$scratch/core-download/$name.json")
  done
  (cd "$ROOT" && go run ./hack/crdschemas -core -out "$out" "${files[@]}") || die "core schema generation failed"
  printf 'KUBERNETES_VERSION=%s\nKUBERNETES_JSON_SCHEMA_REF=%s\n' \
    "$KUBERNETES_VERSION" "$KUBERNETES_JSON_SCHEMA_REF" >"$out/SOURCE"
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
  [ -n "${KUBERNETES_VERSION:-}" ] || die "KUBERNETES_VERSION is not set in install/versions.env"
  [ -n "${KUBERNETES_JSON_SCHEMA_REF:-}" ] || die "KUBERNETES_JSON_SCHEMA_REF is not set in install/versions.env"
  scratch="$(mktemp -d)"
  trap 'rm -rf "$scratch"' EXIT
  # Both sets are generated in full before any committed file is compared or replaced.
  generate_into "$scratch/crd-schemas" "$scratch"
  generate_core_into "$scratch/core-schemas" "$scratch"

  local name committed drifted=""
  if [ "$mode" = "--update" ]; then
    for name in $NAMES; do
      committed="$ROOT/install/$name"
      rm -rf "$committed"
      mkdir -p "$(dirname "$committed")"
      cp -R "$scratch/$name" "$committed"
      chmod -R u+rwX,go+rX "$committed"
      log "updated install/$name"
    done
    return 0
  fi

  for name in $NAMES; do
    committed="$ROOT/install/$name"
    [ -d "$committed" ] || die "install/$name is missing; run hack/crd-schemas.sh --update"
    diff -rq "$committed" "$scratch/$name" || drifted="$drifted install/$name"
  done
  [ -z "$drifted" ] || die "${drifted# } has drifted; run hack/crd-schemas.sh --update and review the diff"
  log "no drift"
}

main "$@"
