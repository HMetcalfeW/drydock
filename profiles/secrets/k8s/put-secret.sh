#!/usr/bin/env bash
# Usage: put-secret.sh NAMESPACE NAME KEY ENVVAR
# Stores the value of environment variable ENVVAR as key KEY of Secret NAME.
# The value travels only through the printf builtin and a pipe, so it is never
# on disk or in any process's argv. Server-side apply avoids the
# last-applied-configuration annotation, which would hold a copy of the value.
set -euo pipefail
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/../../../hack/lib.sh"

if [ "$#" -ne 4 ]; then
  echo "usage: put-secret.sh NAMESPACE NAME KEY ENVVAR" >&2
  exit 2
fi
namespace="$1"
name="$2"
key="$3"
envvar="$4"

require_env "$envvar"
require_cmd kubectl "run hack/tools.sh"

printf '%s' "${!envvar}" |
  kubectl -n "$namespace" create secret generic "$name" \
    --from-file="$key=/dev/stdin" --dry-run=client -o yaml |
  kubectl apply --server-side -f -
