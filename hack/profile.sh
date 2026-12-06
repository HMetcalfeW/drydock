#!/usr/bin/env bash
# Usage: profile.sh mock|anthropic
# Installs drydock's own resources with the Helm chart at charts/drydock, using the profile's overlay
# (charts/drydock/profiles/<profile>.yaml). Re-running it reverts out-of-band edits and prunes what
# the profile no longer renders, so switching to anthropic removes mock-llm.
set -euo pipefail
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

usage() {
  echo "usage: profile.sh mock|anthropic" >&2
  exit 2
}

[ "$#" -eq 1 ] || usage
profile="$1"
case "$profile" in
  mock | anthropic) ;;
  *) usage ;;
esac

ns=drydock-inference
models="claude-opus-5-5 claude-sonnet-5-5 claude-haiku-5-5"
crds="gateways.gateway.networking.k8s.io agentgatewaymodels.agentgateway.dev modelconfigs.api.kagent.dev agents.api.kagent.dev"

if [ "$profile" = anthropic ]; then
  require_env ANTHROPIC_API_KEY
fi
require_cmd kubectl "run hack/tools.sh"
require_cmd helm "run hack/tools.sh"

# Helm already refuses a missing CRD, but with a bare "no matches for kind"; name the cause instead.
missing=""
for crd in $crds; do
  kubectl get crd "$crd" >/dev/null 2>&1 || missing="$missing $crd"
done
[ -z "$missing" ] || die "missing CRDs:$missing; run make install and make gateway first"

# The release needs its namespace before Helm can store its record, and the Secret must exist before
# the models that reference it. The chart itself renders no Namespace.
kubectl apply --server-side -f - <<NAMESPACE
apiVersion: v1
kind: Namespace
metadata:
  name: $ns
NAMESPACE

if [ "$profile" = anthropic ]; then
  "$ROOT/profiles/secrets/k8s/put-secret.sh" "$ns" anthropic-api-key Authorization ANTHROPIC_API_KEY
fi

# --force-conflicts: the chart is the source of truth. --reset-then-reuse-values: this script owns the
# profile and subscription-image.sh owns subscription mode, so neither resets the other's values.
# No --wait: Helm's readiness watcher does not read AgentgatewayModel conditions; the waits below do.
log "installing the drydock chart with profile $profile"
helm upgrade --install drydock "$ROOT/charts/drydock" --namespace "$ns" \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  -f "$ROOT/charts/drydock/profiles/$profile.yaml" || die "helm upgrade failed"

# The Gateway's data plane is created by the controller; wait for it to appear.
i=0
until kubectl -n "$ns" get deployment/inference-gateway >/dev/null 2>&1; do
  i=$((i + 1))
  [ "$i" -le 60 ] || die "deployment/inference-gateway was not created within 120s"
  sleep 2
done
kubectl -n "$ns" rollout status deployment/inference-gateway --timeout=300s
if [ "$profile" = mock ]; then
  kubectl -n "$ns" rollout status deployment/mock-llm --timeout=300s
fi

# Fail loudly if agentgateway does not expose the Service the ModelConfigs use.
ports="$(kubectl -n "$ns" get svc inference-gateway -o jsonpath='{.spec.ports[*].port}' 2>/dev/null || true)"
case " $ports " in
  *" 8080 "*) ;;
  *)
    log "services in $ns:"
    kubectl -n "$ns" get svc >&2 || true
    die "svc/inference-gateway is missing or does not expose port 8080 (ports: ${ports:-none})"
    ;;
esac

model_condition() {
  kubectl -n "$ns" get agentgatewaymodel "$1" \
    -o jsonpath="{.status.parents[*].conditions[?(@.type=='$2')].status}" 2>/dev/null || true
}

deadline=$((SECONDS + 120))
for m in $models; do
  for cond in Accepted ResolvedRefs; do
    until [ "$(model_condition "$m" "$cond")" = True ]; do
      if [ "$SECONDS" -ge "$deadline" ]; then
        kubectl -n "$ns" get agentgatewaymodel "$m" -o yaml >&2 || true
        die "agentgatewaymodel/$m did not report $cond=True within 120s"
      fi
      sleep 2
    done
  done
done

kubectl -n kagent wait --for=condition=Ready agent/sample --timeout=10m
log "profile $profile ready"
