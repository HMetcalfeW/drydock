#!/bin/bash -p
# Usage: put-secret.sh NAMESPACE NAME KEY ENVVAR
# Stores the value of environment variable ENVVAR as key KEY of Secret NAME.
# The value travels only through the printf builtin and a pipe, so it is never
# on disk or in any process's argv. Server-side apply avoids the
# last-applied-configuration annotation, which would hold a copy of the value.
# The script re-executes itself once under env -i (clean_env), keeping only ENVVAR, so nothing else of
# the caller's environment reaches it. kubectl receives the value on stdin, never in its environment
# (withhold_from_children), and it must be the binary make tools verified (trusted_tool): .bin is
# ignored by git and anything can sit in it. It reaches the cluster through a kubeconfig of its own
# (use_cluster_kubeconfig), not .kube/config.
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/../../../hack/lib.sh"
unset _here
clean_env "${4:-}" "$@"
# No child process below receives the value in its environment, git or kind or kubectl alike.
withhold_from_children "${4:-}"

if [ "$#" -ne 4 ]; then
  echo "usage: put-secret.sh NAMESPACE NAME KEY ENVVAR" >&2
  exit 2
fi
namespace="$1"
name="$2"
key="$3"
envvar="$4"

require_env "$envvar"
kubectl="$(trusted_tool kubectl)"
use_cluster_kubeconfig
trap remove_kubeconfig EXIT

printf '%s' "${!envvar}" |
  "$kubectl" -n "$namespace" create secret generic "$name" \
    --from-file="$key=/dev/stdin" --dry-run=client -o yaml |
  "$kubectl" apply --server-side -f -
