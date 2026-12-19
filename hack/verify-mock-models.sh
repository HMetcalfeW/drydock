#!/bin/bash -p
# Standalone read-only verification that the target cluster routes exclusively to mock-llm,
# carries zero paid provider Secrets, has subscription disabled, and reports current-generation
# Accepted=True and ResolvedRefs=True on active models and present gateways/routes.
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM DRYDOCK_KUBECONFIG DRYDOCK_DISPOSABLE_TRUST_FILE DRYDOCK_DISPOSABLE_TRUST_SHA256" "$@"

if [ "$#" -ne 0 ]; then
  log "usage: verify-mock-models.sh"
  exit 2
fi

# shellcheck disable=SC1091
. "$ROOT/hack/lib-mock-guard.sh"

# shellcheck disable=SC2034 # used by require_mock_models in lib-mock-guard.sh
KUBECTL="$(trusted_tool kubectl)"
# shellcheck disable=SC2034 # used by require_mock_models in lib-mock-guard.sh
HELM="$(trusted_tool helm)"
# shellcheck disable=SC2034 # used by require_mock_models in lib-mock-guard.sh
JQ="$(trusted_tool jq)"

use_cluster_kubeconfig
require_mock_models
log "verified mock-only models and absence of paid credential Secrets"
