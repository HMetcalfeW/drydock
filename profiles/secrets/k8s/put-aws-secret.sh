#!/bin/bash -p
# Usage: put-aws-secret.sh NAMESPACE NAME
# Stores AWS session credentials as Secret NAME, keys accessKey, secretKey and sessionToken (the names
# agentgateway reads). Where they come from:
# - On a workstation, from `aws sts assume-role` into the invoke role of infra/aws/bedrock, run with the AWS
#   profile you signed in to (AWS_PROFILE, else drydock; docs/bedrock.md). The role's ARN is built from
#   aws_account_id in <your home directory>/.config/drydock/aws.tfvars, and the answer is used only when its
#   AssumedRoleUser.Arn is exactly that role with the session name drydock-bedrock (assume_invoke_role in
#   hack/lib.sh). aws is the one from a fixed system directory (use_aws), never .bin or the repository. An
#   expired sign-in stops with `aws sso login --profile drydock`. Every refusal comes before the first write.
# - In CI (GITHUB_ACTIONS=true on Linux), from AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and AWS_SESSION_TOKEN.
#   All three are required: a session token means temporary credentials, so a long-lived IAM user key is
#   refused, and there is no switch to turn that off.
# The expiry (AWS_CREDENTIAL_EXPIRATION in CI, the answer's Expiration otherwise) is optional; when there is one
# it is logged and recorded as an annotation (an expiry time is not a credential).
#
# Each value is a shell variable of this script (never exported), goes through the printf builtin and a pipe
# into base64, and the manifest is assembled by printf into `kubectl apply --server-side -f -`. No file, no
# argument, no environment variable, no log line and no here-document or here-string (bash 3.2 writes those
# to a temporary file) ever holds a value. Server-side apply avoids the last-applied-configuration annotation,
# which would hold a copy of the manifest.
# The script re-executes itself once under env -i (clean_env), so nothing of the caller's environment
# reaches it. kubectl and jq receive no credential in their environment (kubectl gets it on stdin, jq's
# program is fixed text and its input is the pipe), and both must be the binaries make tools verified
# (trusted_tool): .bin is ignored by git and anything can sit in it. It reaches the cluster through a
# kubeconfig of its own (use_cluster_kubeconfig), not .kube/config.
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/../../../hack/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM AWS_PROFILE @AWS_ACCESS_KEY_ID @AWS_SECRET_ACCESS_KEY @AWS_SESSION_TOKEN !AWS_CREDENTIAL_EXPIRATION" "$@"
# The profile name is an input of aws only: no other child needs it.
withhold_from_children AWS_PROFILE
require_kind_platform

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

if secrets_from_env; then
  require_secret AWS_ACCESS_KEY_ID
  require_secret AWS_SECRET_ACCESS_KEY
  secret_present AWS_SESSION_TOKEN ||
    log "AWS_SESSION_TOKEN is required: drydock accepts only temporary credentials and refuses a long-lived IAM key; run aws sts get-session-token or assume a role first (docs/bedrock.md)"
  require_secret AWS_SESSION_TOKEN
  cred_access_key="$(read_secret AWS_ACCESS_KEY_ID)"
  cred_secret_key="$(read_secret AWS_SECRET_ACCESS_KEY)"
  cred_session_token="$(read_secret AWS_SESSION_TOKEN)"
  expiry="${AWS_CREDENTIAL_EXPIRATION:-}"
else
  # JQ is read by assume_invoke_role, and it sets cred_access_key and the others (hack/lib.sh).
  # shellcheck disable=SC2034
  JQ="$(trusted_tool jq)"
  bedrock_workstation_preflight
  assume_invoke_role
  # shellcheck disable=SC2154
  expiry="$cred_expiry"
fi

if [ -n "$expiry" ]; then
  iso_time='^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:.]+(Z|[+-][0-9:]+)$'
  [[ "$expiry" =~ $iso_time ]] || die "the credentials' expiry is not an ISO 8601 time"
  log "credentials expire at $expiry"
fi
kubectl="$(trusted_tool kubectl)"
use_cluster_kubeconfig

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
    "$(b64 "$cred_access_key")" "$(b64 "$cred_secret_key")" "$(b64 "$cred_session_token")"
}

manifest | "$kubectl" apply --server-side -f -
