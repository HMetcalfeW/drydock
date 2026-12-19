#!/usr/bin/env bash
# Prints what is needed to debug a failed run. Never reads Secrets and never fails.
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

section() {
  printf '\n===== %s =====\n' "$*"
}

# Runs a command, folds stderr into the report, and ignores the exit status.
try() {
  "$@" 2>&1 || true
}

allocated_resources() {
  kubectl describe nodes 2>&1 | sed -n '/^Allocated resources:/,/^Events:/p'
}

section "pods (all namespaces)"
try kubectl get pods -A -o wide
section "events (all namespaces)"
try kubectl get events -A --sort-by=.lastTimestamp
section "node allocated resources"
allocated_resources || true

for resource in gateways.gateway.networking.k8s.io agentgatewaymodels.agentgateway.dev agents.api.kagent.dev modelconfigs.api.kagent.dev; do
  section "$resource"
  try kubectl get "$resource" -A -o yaml
done

section "apiservice v1beta1.metrics.k8s.io"
try kubectl get apiservice v1beta1.metrics.k8s.io -o yaml

for target in drydock-inference/inference-gateway drydock-inference/mock-llm kube-system/metrics-server kagent/kagent-controller ate-system/atenet-egress; do
  section "logs ${target#*/} (last 200 lines)"
  try kubectl logs -n "${target%%/*}" "deploy/${target#*/}" --tail=200
done
exit 0
