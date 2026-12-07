#!/bin/bash -p
# Usage: put-secret.sh NAMESPACE NAME KEY ENVVAR
# Stores the value of environment variable ENVVAR as key KEY of Secret NAME.
# The value travels only through the printf builtin and a pipe, so it is never
# on disk or in any process's argv. Server-side apply avoids the
# last-applied-configuration annotation, which would hold a copy of the value.
# kubectl receives the value, so it must be the binary make tools verified (trusted_tool), and PATH is
# the system directories: .bin is ignored by git and anything can sit in it.
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/../../../hack/lib.sh"
unset _here
use_system_path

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

printf '%s' "${!envvar}" |
  "$kubectl" -n "$namespace" create secret generic "$name" \
    --from-file="$key=/dev/stdin" --dry-run=client -o yaml |
  "$kubectl" apply --server-side -f -
