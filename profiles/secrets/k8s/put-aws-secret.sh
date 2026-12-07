#!/bin/bash -p
# Usage: put-aws-secret.sh NAMESPACE NAME
# Stores the caller's AWS session credentials as Secret NAME, keys accessKey, secretKey and
# sessionToken (the names agentgateway reads), from AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and
# AWS_SESSION_TOKEN. All three are required: a session token means temporary credentials, so a
# long-lived IAM user key is refused, and there is no switch to turn that off. AWS_CREDENTIAL_EXPIRATION
# is optional; when set it is logged and recorded as an annotation (an expiry time is not a credential).
#
# Each value goes through the printf builtin and a pipe into base64, and the manifest is assembled by
# printf into `kubectl apply --server-side -f -`. No file, no argument, no log line and no here-document
# (bash 3.2 writes those to a temporary file) ever holds a value. Server-side apply avoids the
# last-applied-configuration annotation, which would hold a copy of the manifest.
# The script re-executes itself once under env -i (clean_env), keeping only the AWS_* variables above,
# so nothing else of the caller's environment reaches it. kubectl receives the credentials on stdin,
# never in its environment (withhold_from_children), and it must be the binary make tools verified
# (trusted_tool): .bin is ignored by git and anything can sit in it. It reaches the cluster through a
# kubeconfig of its own (use_cluster_kubeconfig), not .kube/config.
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/../../../hack/lib.sh"
unset _here
clean_env "AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN AWS_CREDENTIAL_EXPIRATION" "$@"
# No child process below receives a value in its environment, git or kind or kubectl alike.
withhold_from_children AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN AWS_CREDENTIAL_EXPIRATION

EXPIRY_ANNOTATION="drydock.hmetcalfew.github.io/credentials-expire-at"

usage() {
  echo "usage: put-aws-secret.sh NAMESPACE NAME" >&2
  exit 2
}

[ "$#" -eq 2 ] || usage
namespace="$1"
name="$2"

dns_name='^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$'
[[ "$namespace" =~ $dns_name ]] || die "invalid namespace: $namespace"
[[ "$name" =~ $dns_name ]] || die "invalid Secret name: $name"

require_env AWS_ACCESS_KEY_ID
require_env AWS_SECRET_ACCESS_KEY
[ -n "${AWS_SESSION_TOKEN:-}" ] ||
  die "AWS_SESSION_TOKEN is required: drydock accepts only temporary credentials and refuses a long-lived IAM key; run aws sts get-session-token or assume a role first (docs/bedrock.md)"

expiry="${AWS_CREDENTIAL_EXPIRATION:-}"
if [ -n "$expiry" ]; then
  iso_time='^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:.]+(Z|[+-][0-9:]+)$'
  [[ "$expiry" =~ $iso_time ]] || die "AWS_CREDENTIAL_EXPIRATION is not an ISO 8601 time"
  log "credentials expire at $expiry"
fi
kubectl="$(trusted_tool kubectl)"
use_cluster_kubeconfig
trap remove_kubeconfig EXIT

# The value is a function argument and printf is a builtin: neither puts it in any process's argv.
b64() {
  printf '%s' "$1" | base64 | tr -d '\n'
}

manifest() {
  printf 'apiVersion: v1\nkind: Secret\nmetadata:\n  name: %s\n  namespace: %s\n' "$name" "$namespace"
  if [ -n "$expiry" ]; then
    printf '  annotations:\n    %s: "%s"\n' "$EXPIRY_ANNOTATION" "$expiry"
  fi
  printf 'type: Opaque\ndata:\n  accessKey: %s\n  secretKey: %s\n  sessionToken: %s\n' \
    "$(b64 "$AWS_ACCESS_KEY_ID")" "$(b64 "$AWS_SECRET_ACCESS_KEY")" "$(b64 "$AWS_SESSION_TOKEN")"
}

manifest | "$kubectl" apply --server-side -f -
