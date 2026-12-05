#!/usr/bin/env bash
# Applies the controller-authentication companions to install/values/kagent.yaml: the
# drydock-orchestrator ServiceAccount and Role, and the NetworkPolicies for the kagent controller
# and UI, the inference gateway and the mock. Idempotent (server-side apply).
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

require_cmd kubectl "run hack/tools.sh"
[ -f "$KUBECONFIG" ] || die "kubeconfig $KUBECONFIG not found; run 'make cluster' first"

# The inference policies need their namespace; profile.sh applies the same file.
kubectl apply --server-side -f "$ROOT/profiles/inference/base/namespace.yaml"
kubectl apply --server-side -f "$ROOT/install/security"
log "security manifests applied"
