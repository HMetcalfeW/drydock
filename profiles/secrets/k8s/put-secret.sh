#!/bin/bash -p
# Usage: put-secret.sh NAMESPACE NAME KEY ENVVAR
# Stores the value of environment variable ENVVAR as key KEY of Secret NAME.
# The value travels only through the printf builtin and a pipe, so it is never
# on disk or in any process's argv. Server-side apply avoids the
# last-applied-configuration annotation, which would hold a copy of the value.
# The script re-executes itself once under env -i (clean_env), so nothing of the caller's environment
# reaches it, and then reads ENVVAR from the OS keyring (read_secret; only in CI, GITHUB_ACTIONS=true on
# Linux, from the environment). kubectl receives the value on stdin, never in its environment, and it must be the binary make tools verified (trusted_tool): .bin is
# ignored by git and anything can sit in it. It reaches the cluster through a kubeconfig of its own
# (use_cluster_kubeconfig), not .kube/config.
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/../../../hack/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM DRYDOCK_KUBECONFIG DRYDOCK_DISPOSABLE_TRUST_FILE DRYDOCK_DISPOSABLE_TRUST_SHA256 @${4:-}" "$@"

if [ "$#" -ne 4 ]; then
  echo "usage: put-secret.sh NAMESPACE NAME KEY ENVVAR" >&2
  exit 2
fi
namespace="$1"
name="$2"
key="$3"
envvar="$4"

if [ "${DRYDOCK_PLATFORM:-kind}" = disposable ]; then
  log "error: DRYDOCK_PLATFORM=disposable is mock-only; refusing to install provider Secret $namespace/$name"
  exit 2
fi

# Verify kubectl and cluster enrollment/kubeconfig BEFORE consulting the keyring.
kubectl="$(trusted_tool kubectl)"
use_cluster_kubeconfig
require_secret "$envvar"

# Read first: in a pipeline kubectl would start (and apply an empty Secret over a working one) even when
# the keychain prompt was denied. The variable is not exported, so no child receives it.
value="$(read_secret "$envvar")" || die "$envvar was not read from the keyring (prompt denied?); nothing changed"

printf '%s' "$value" |
  "$kubectl" -n "$namespace" create secret generic "$name" \
    --from-file="$key=/dev/stdin" --dry-run=client -o yaml |
  "$kubectl" apply --server-side -f -
