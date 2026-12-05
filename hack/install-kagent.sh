#!/usr/bin/env bash
# Installs kagent and Substrate into the drydock cluster with the pinned CLI and install/kagent-config.yaml.
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

[ -f "$KUBECONFIG" ] || die "kubeconfig $KUBECONFIG not found; create the cluster first (make cluster)"
require_cmd kagent "run hack/tools.sh"

# The CLI demands the variable even for Ollama; this value is a placeholder, not a credential.
OLLAMA_API_KEY="${OLLAMA_API_KEY:-not-a-secret}" \
  kagent --config "$ROOT/install/kagent-config.yaml" --timeout 20m install
