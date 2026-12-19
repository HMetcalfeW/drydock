#!/usr/bin/env bash
# Installs Gateway API standard CRDs and the agentgateway control plane.
set -euo pipefail
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

require_cmd kubectl "run hack/tools.sh"
require_cmd helm "run hack/tools.sh"
[ -f "$KUBECONFIG" ] || die "kubeconfig $KUBECONFIG not found; run 'make cluster' first"
[ -n "${AGENTGATEWAY_VERSION:-}" ] || die "AGENTGATEWAY_VERSION is not set in install/versions.env"
[[ "${AGENTGATEWAY_CONTROLLER_DIGEST:-}" =~ ^sha256:[0123456789abcdef]{64}$ ]] ||
  die "AGENTGATEWAY_CONTROLLER_DIGEST must be sha256:<64 lowercase hex> in install/versions.env"

crds="$ROOT/.cache/gateway-api-v$GATEWAY_API_VERSION-standard-install.yaml"
log "fetching Gateway API v$GATEWAY_API_VERSION standard CRDs"
fetch_verified \
  "https://github.com/kubernetes-sigs/gateway-api/releases/download/v$GATEWAY_API_VERSION/standard-install.yaml" \
  "$crds" "$GATEWAY_API_SHA256"
kubectl apply --server-side -f "$crds"

# Namespaces permitted to host Gateway resources reconciled by the agentgateway deployer.
# Setting rbac.gatewayNamespaces narrows write RBAC from cluster-wide to these namespaces (upstream's
# read ClusterRole remains cluster-wide). They must exist before helm install creates RoleBindings
# (fresh `make up` runs gateway before profile). Applying metadata.name only preserves any PSA
# labels enforced by the cluster.
gateway_namespaces=(kagent drydock-inference)
for ns in "${gateway_namespaces[@]}"; do
  kubectl apply --server-side -f - <<NAMESPACE
apiVersion: v1
kind: Namespace
metadata:
  name: $ns
NAMESPACE
done

chart_repo="oci://cr.agentgateway.dev/charts"
for chart in agentgateway-crds agentgateway; do
  log "installing $chart v$AGENTGATEWAY_VERSION"
  set_args=()
  if [ "$chart" = agentgateway ]; then
    # The controller's CPU request is lowered so the stack fits a 2 vCPU node.
    # The chart has no separate digest key; embedding @sha256:... in controller.image.tag pins the
    # controller image. podSecurityContext makes the controller pod PSA-restricted-compliant
    # alongside the chart's default container securityContext (enforcement depends on namespace PSA
    # labels; the data-plane proxies set matching security contexts via AgentgatewayParameters).
    set_args=(
      --set resources.requests.cpu=25m
      --set-string "controller.image.tag=v${AGENTGATEWAY_VERSION}@${AGENTGATEWAY_CONTROLLER_DIGEST}"
      --set-string controller.image.pullPolicy=IfNotPresent
    )
    i=0
    while [ "$i" -lt "${#gateway_namespaces[@]}" ]; do
      set_args+=(--set-string "rbac.gatewayNamespaces[$i]=${gateway_namespaces[$i]}")
      i=$((i + 1))
    done
    set_args+=(
      --set podSecurityContext.runAsNonRoot=true
      --set-string podSecurityContext.seccompProfile.type=RuntimeDefault
    )
  fi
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
