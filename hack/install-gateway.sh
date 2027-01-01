#!/bin/bash -p
# Installs Gateway API standard CRDs and the agentgateway control plane.
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM DRYDOCK_KUBECONFIG DRYDOCK_DISPOSABLE_TRUST_FILE DRYDOCK_DISPOSABLE_TRUST_SHA256" "$@"

if [ "$#" -ne 0 ]; then
  log "usage: install-gateway.sh"
  exit 2
fi

[ -n "${AGENTGATEWAY_VERSION:-}" ] || die "AGENTGATEWAY_VERSION is not set in install/versions.env"
[[ "${AGENTGATEWAY_CONTROLLER_DIGEST:-}" =~ ^sha256:[0123456789abcdef]{64}$ ]] ||
  die "AGENTGATEWAY_CONTROLLER_DIGEST must be sha256:<64 lowercase hex> in install/versions.env"

# Both charts are pulled by the digest the record holds, so read the record before any cluster contact.
chart_repo="oci://cr.agentgateway.dev/charts"
crds_digest="$(oci_digest "cr.agentgateway.dev/charts/agentgateway-crds:v$AGENTGATEWAY_VERSION")"
chart_digest="$(oci_digest "cr.agentgateway.dev/charts/agentgateway:v$AGENTGATEWAY_VERSION")"

KUBECTL="$(trusted_tool kubectl)"
HELM="$(trusted_tool helm)"
use_cluster_kubeconfig

crds="$ROOT/.cache/gateway-api-v$GATEWAY_API_VERSION-standard-install.yaml"
log "fetching Gateway API v$GATEWAY_API_VERSION standard CRDs"
fetch_verified \
  "https://github.com/kubernetes-sigs/gateway-api/releases/download/v$GATEWAY_API_VERSION/standard-install.yaml" \
  "$crds" "$GATEWAY_API_SHA256"
"$KUBECTL" apply --server-side -f "$crds"

# Namespaces permitted to host Gateway resources reconciled by the agentgateway deployer.
# Setting rbac.gatewayNamespaces narrows write RBAC from cluster-wide to these namespaces (upstream's
# read ClusterRole remains cluster-wide). They must exist before helm install creates RoleBindings
# (fresh `make up` runs gateway before profile). kagent is applied by name only, which leaves its Pod
# Security labels as the cluster has them: its worker pods need more than the restricted standard allows.
# drydock-inference enforces that standard. profile.sh applies the same manifest for it with the same field
# manager, so both carry the label: an apply without it would remove it.
gateway_namespaces=(kagent drydock-inference)
for ns in "${gateway_namespaces[@]}"; do
  labels=""
  if [ "$ns" = drydock-inference ]; then
    labels=$'\n  labels:\n    pod-security.kubernetes.io/enforce: restricted'
  fi
  "$KUBECTL" apply --server-side -f - <<NAMESPACE
apiVersion: v1
kind: Namespace
metadata:
  name: $ns$labels
NAMESPACE
done

for chart in agentgateway-crds agentgateway; do
  log "installing $chart v$AGENTGATEWAY_VERSION"
  digest="$crds_digest"
  set_args=()
  if [ "$chart" = agentgateway ]; then
    digest="$chart_digest"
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
  # No --version beside a digest: Helm 4.3.3 then fails (https://github.com/helm/helm/issues/33052).
  # From /, because helm takes a folder in the working directory with the chart's name before the registry.
  (cd / && "$HELM" upgrade --install "$chart" "$chart_repo/$chart@$digest" \
    --namespace agentgateway-system --create-namespace \
    ${set_args[@]+"${set_args[@]}"} \
    --wait --timeout 5m)
done

# The controller creates the GatewayClass shortly after it starts.
log "waiting for gatewayclass/agentgateway to be Accepted"
i=0
until "$KUBECTL" get gatewayclass agentgateway >/dev/null 2>&1; do
  i=$((i + 1))
  [ "$i" -le 60 ] || die "gatewayclass/agentgateway was not created within 120s"
  sleep 2
done
"$KUBECTL" wait --for=condition=Accepted gatewayclass/agentgateway --timeout=120s
