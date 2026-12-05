#!/usr/bin/env bash
# Installs Gateway API standard CRDs and the agentgateway control plane.
set -euo pipefail
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

require_cmd kubectl "run hack/tools.sh"
require_cmd helm "run hack/tools.sh"
[ -f "$KUBECONFIG" ] || die "kubeconfig $KUBECONFIG not found; run 'make cluster' first"

crds="$ROOT/.cache/gateway-api-v$GATEWAY_API_VERSION-standard-install.yaml"
log "fetching Gateway API v$GATEWAY_API_VERSION standard CRDs"
fetch_verified \
  "https://github.com/kubernetes-sigs/gateway-api/releases/download/v$GATEWAY_API_VERSION/standard-install.yaml" \
  "$crds" "$GATEWAY_API_SHA256"
kubectl apply --server-side -f "$crds"

chart_repo="oci://cr.agentgateway.dev/charts"
for chart in agentgateway-crds agentgateway; do
  log "installing $chart v$AGENTGATEWAY_VERSION"
  # The controller's CPU request is lowered so the stack fits a 2 vCPU node (plan D16, V6).
  set_args=()
  [ "$chart" != agentgateway ] || set_args=(--set resources.requests.cpu=25m)
  helm upgrade --install "$chart" "$chart_repo/$chart" \
    --version "v$AGENTGATEWAY_VERSION" \
    --namespace agentgateway-system --create-namespace \
    ${set_args[@]+"${set_args[@]}"} \
    --wait --timeout 5m
done

# The controller creates the GatewayClass shortly after it starts.
log "waiting for gatewayclass/agentgateway to be Accepted"
i=0
until kubectl get gatewayclass agentgateway >/dev/null 2>&1; do
  i=$((i + 1))
  [ "$i" -le 60 ] || die "gatewayclass/agentgateway was not created within 120s"
  sleep 2
done
kubectl wait --for=condition=Accepted gatewayclass/agentgateway --timeout=120s
