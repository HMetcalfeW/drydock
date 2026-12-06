#!/bin/sh
set -eu

# Complete the prerequisites in README.md before running these commands.
script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
: "${OLLAMA_API_KEY:?Set OLLAMA_API_KEY before running this script}"
umask 077
secret_dir=$(mktemp -d)
trap 'rm -rf "$secret_dir"' EXIT
trap 'exit 1' HUP INT TERM
printf '%s' "${OLLAMA_API_KEY}" > "$secret_dir/OLLAMA_API_KEY"

helm upgrade --install kagent-crds oci://ghcr.io/kagent-dev/kagent/helm/kagent-crds --version 1.0.1 --namespace kagent --create-namespace --wait --wait-for-jobs --history-max 2 --timeout 5m -f "$script_dir/values/kagent-crds.yaml"

helm upgrade --install substrate-crds oci://ghcr.io/kagent-dev/substrate/helm/substrate-crds --version 1.0.1 --namespace ate-system --create-namespace --wait --wait-for-jobs --history-max 2 --timeout 5m -f "$script_dir/values/substrate-crds.yaml"

helm upgrade --install substrate-podcert oci://ghcr.io/kagent-dev/substrate/helm/substrate-podcert --version 1.0.1 --namespace podcertificate-controller-system --create-namespace --wait --wait-for-jobs --history-max 2 --timeout 5m -f "$script_dir/values/substrate-podcert.yaml"

helm upgrade --install substrate-atelet oci://ghcr.io/kagent-dev/substrate/helm/substrate-atelet --version 1.0.1 --namespace ate-system --create-namespace --wait --wait-for-jobs --history-max 2 --timeout 5m -f "$script_dir/values/substrate-atelet.yaml"
kubectl rollout status daemonset/atelet --namespace ate-system --timeout=5m

helm upgrade --install substrate oci://ghcr.io/kagent-dev/substrate/helm/substrate --version 1.0.1 --namespace ate-system --create-namespace --wait --wait-for-jobs --history-max 2 --timeout 5m -f "$script_dir/values/substrate.yaml"

helm upgrade --install kagent oci://ghcr.io/kagent-dev/kagent/helm/kagent --version 1.0.1 --namespace kagent --create-namespace --wait --wait-for-jobs --history-max 2 --timeout 5m -f "$script_dir/values/kagent.yaml" --set-file providers.ollama.apiKey="$secret_dir/OLLAMA_API_KEY"
