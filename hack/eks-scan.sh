#!/bin/bash -p
# Usage: eks-scan.sh
# Says whether anything of the EKS cluster of eks.tfvars (docs/eks.md) is left in the AWS account, so that nothing
# goes on being billed after the cluster was destroyed. It only reads. It asks sts who is signed in and ec2 which
# regions are enabled; in each of them the tagging API (once for each tag filter), CloudWatch Logs, EKS and EC2 Auto
# Scaling, which the tagging API does not cover; and then IAM, which is global, for the five roles of infra/aws/eks.
# That is 7 calls and 8 more a region, one after the other. Everything is matched by the cluster's whole name (the
# log groups by the prefix /aws/eks/<name>/), so nothing else in a shared account is listed.
#   found <region> <kind> <identifier>
# Exit status: 0 nothing is left and every call answered; 1 something is left, or a call failed ("the scan is
# incomplete": that is never "nothing left"); 2 a refusal: no sign-in or a lapsed one, another account than
# eks.tfvars names, or a file, a tool or an argument that is not as it must be.
# The script re-executes itself once under env -i (clean_env), keeping only AWS_PROFILE, the profile you signed in
# with (default drydock). aws is the system's (use_aws), never .bin's, and runs under env -i with your own HOME.
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "AWS_PROFILE" "$@"

JQ=""
ERRFILE=""
AWS_ENV=()
ITEMS=""
FOUND=0
INCOMPLETE=0
LAST_FAILED=""

# aws_read REGION SERVICE OPERATION [ARGS...]: the one place aws runs. It prints the answer; what aws said on
# stderr is in ERRFILE.
aws_read() {
  local region="$1"
  shift
  env -i "${AWS_ENV[@]}" "$AWS" "$@" --region "$region" --profile "$AWS_PROFILE_NAME" --output json --no-cli-pager \
    --cli-connect-timeout 20 --cli-read-timeout 60 </dev/null 2>"$ERRFILE"
}

# read_list REGION SERVICE OPERATION [ARGS...]: aws_read for a call that answers with a list. It sets ITEMS to the
# identifiers, sorted, one a line. It fails when the call fails, and when the answer is not a list of named things:
# no answer may read as an empty list. The AWS CLI follows a list's pages itself.
read_list() {
  local list="" item="" resp out
  case "$3" in
    describe-regions) list=Regions item=RegionName ;;
    get-resources) list=ResourceTagMappingList item=ResourceARN ;;
    describe-log-groups) list=logGroups item=logGroupName ;;
    describe-auto-scaling-groups) list=AutoScalingGroups item=AutoScalingGroupName ;;
  esac
  ITEMS=""
  resp="$(aws_read "$@")" || return 1
  # "ok" comes first, so that a jq that reads nothing and says nothing is not taken for an empty list.
  # shellcheck disable=SC2016 # $list and $item are jq variables
  out="$(printf '%s' "$resp" | "$JQ" -r --arg list "$list" --arg item "$item" \
    'if (.[$list] | type) == "array" then "ok", ([.[$list][] | .[$item] | if type == "string" then . else error("unnamed") end] | unique[]) else error("no list") end' 2>/dev/null)" || return 1
  case "$out" in
    ok) ;;
    ok$'\n'*) ITEMS="${out#ok$'\n'}" ;;
    *) return 1 ;;
  esac
}

# failed SERVICE REGION: a call did not answer. A lapsed sign-in ends the run; anything else is reported, once for
# each service and region, and leaves the scan incomplete.
failed() {
  local err line
  err="$(<"$ERRFILE")"
  if aws_signin_lapsed "$err"; then
    log "error: your AWS sign-in is missing or has expired: sign in again (aws sso login or aws login, with --profile $AWS_PROFILE_NAME), then run this again; the scan is incomplete"
    exit 2
  fi
  INCOMPLETE=1
  [ "$LAST_FAILED" != "$1 $2" ] || return 0
  LAST_FAILED="$1 $2"
  log "could not read $1 in $2"
  while IFS= read -r line; do
    [ -z "$line" ] || {
      # AWS's message can hold the caller's ARN, and with it the account number.
      log "aws: $(printf '%s\n' "$line" | sed -E 's/[0-9]{12}/<account-id>/g')"
      break
    }
  done <<<"$err"
}

# not_found CODE OPERATION: succeeds when the last call failed because the thing it names does not exist.
not_found() {
  case "$(<"$ERRFILE")" in
    *"An error occurred ($1) when calling the $2 operation"*) return 0 ;;
  esac
  return 1
}

# found REGION KIND IDENTIFIER
found() {
  printf 'found %s %s %s\n' "$@"
  FOUND=$((FOUND + 1))
}

# found_each REGION KIND LINES: found, once for each line of LINES.
found_each() {
  local id
  while IFS= read -r id; do
    [ -z "$id" ] || found "$1" "$2" "$id"
  done <<<"$3"
}

# check_account: the sign-in must be for the account of eks.tfvars, or an empty scan would say nothing about it.
check_account() {
  local resp account=""
  if resp="$(aws_read "$EKS_REGION" sts get-caller-identity)"; then
    account="$(printf '%s' "$resp" | "$JQ" -r '.Account | strings' 2>/dev/null)" || account=""
  fi
  if [ -z "$account" ]; then
    failed sts "$EKS_REGION"
    die "the scan is incomplete"
  fi
  [ "$account" = "$EKS_ACCOUNT" ] || refuse_bedrock "this sign-in is for another account than eks.tfvars names"
}

# scan_region REGION: everything that lives in a region. A resource that matches several tag filters is one line.
scan_region() {
  local region="$1" filter tagged=""
  for filter in "Key=drydock:cluster,Values=$EKS_CLUSTER" "Key=kubernetes.io/cluster/$EKS_CLUSTER" \
    "Key=eks:cluster-name,Values=$EKS_CLUSTER" "Key=aws:eks:cluster-name,Values=$EKS_CLUSTER" \
    "Key=cluster.k8s.amazonaws.com/name,Values=$EKS_CLUSTER"; do
    if read_list "$region" resourcegroupstaggingapi get-resources --tag-filters "$filter"; then
      tagged="$tagged$ITEMS"$'\n'
    else
      failed resourcegroupstaggingapi "$region"
    fi
  done
  tagged="$(printf '%s' "$tagged" | sort -u)"
  found_each "$region" tagged-resource "$tagged"
  if read_list "$region" logs describe-log-groups --log-group-name-prefix "/aws/eks/$EKS_CLUSTER/"; then
    found_each "$region" log-group "$ITEMS"
  else
    failed logs "$region"
  fi
  if aws_read "$region" eks describe-cluster --name "$EKS_CLUSTER" >/dev/null; then
    found "$region" cluster "$EKS_CLUSTER"
  elif ! not_found ResourceNotFoundException DescribeCluster; then
    failed eks "$region"
  fi
  if read_list "$region" autoscaling describe-auto-scaling-groups --filters "Name=tag:eks:cluster-name,Values=$EKS_CLUSTER"; then
    found_each "$region" autoscaling-group "$ITEMS"
  else
    failed autoscaling "$region"
  fi
}

# scan_roles: the roles of infra/aws/eks, by their exact names.
scan_roles() {
  local suffix
  for suffix in cluster node ebs-csi operator caller; do
    if aws_read "$EKS_REGION" iam get-role --role-name "$EKS_CLUSTER-$suffix" >/dev/null; then
      found global role "$EKS_CLUSTER-$suffix"
    elif ! not_found NoSuchEntity GetRole; then
      failed iam global
    fi
  done
}

main() {
  local service region regions count=0
  [ "$#" -eq 0 ] || refuse_bedrock "eks-scan.sh takes no argument"
  JQ="$(trusted_tool jq)"
  AWS_PURPOSE="the EKS leftover scan" AWS_GUIDE=docs/eks.md use_aws
  aws_profile_name
  for service in sts ec2 eks logs iam resourcegroupstaggingapi autoscaling; do
    refuse_aws_alias "$service"
  done
  eks_tfvars
  ERRFILE="$SCRATCH_HOME/aws-stderr"
  # The environment of assume_invoke_role (lib.sh), which says why each entry is there, and the plain form of
  # aws's errors, which a profile could otherwise change and not_found reads.
  AWS_ENV=("PATH=${AWS%/*}:$SYSTEM_PATH" "HOME=$REAL_HOME" LANG=C LC_ALL=C AWS_SHARED_CREDENTIALS_FILE=/dev/null AWS_PAGER=
    AWS_CLI_AUTO_PROMPT=off AWS_CLI_ERROR_FORMAT=legacy "AWS_CLI_HISTORY_FILE=$SCRATCH_HOME")
  [ -z "${TMPDIR-}" ] || AWS_ENV+=("TMPDIR=$TMPDIR")

  check_account
  if ! read_list "$EKS_REGION" ec2 describe-regions || [ -z "$ITEMS" ]; then
    failed ec2 "$EKS_REGION"
    die "the scan is incomplete"
  fi
  regions="$ITEMS"
  while IFS= read -r region; do
    scan_region "$region"
    count=$((count + 1))
  done <<<"$regions"
  scan_roles

  [ "$FOUND" -eq 0 ] || printf 'cluster %s has left something behind (lines above: %s; a resource can be on two); nothing was deleted\n' "$EKS_CLUSTER" "$FOUND"
  [ "$INCOMPLETE" -eq 0 ] || die "the scan is incomplete"
  [ "$FOUND" -eq 0 ] || exit 1
  printf 'no resources of cluster %s found in %s regions\n' "$EKS_CLUSTER" "$count"
}

main "$@"
