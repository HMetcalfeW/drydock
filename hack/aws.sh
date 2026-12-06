#!/usr/bin/env bash
# Runs the AWS module (infra/aws/bedrock) with OpenTofu, behind the guards of docs/aws-bootstrap.md.
#
#   hack/aws.sh plan   save a plan; prints it and its sha256, applies nothing
#   hack/aws.sh up     apply the saved plan and only that (needs DRYDOCK_AWS_APPLY=<that sha256>)
#   hack/aws.sh down   destroy what the state lists (needs DRYDOCK_AWS_APPLY=destroy)
#   hack/aws.sh lint   tofu fmt, validate and tflint; no AWS, no credentials
#   hack/aws.sh test   the mocked tofu tests; no AWS, no credentials
#
# plan, up and down need AWS_PROFILE and refuse AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and
# AWS_SESSION_TOKEN. The inputs (aws.tfvars), the state, the saved plan and OpenTofu's data directory
# live in ${XDG_CONFIG_HOME:-$HOME/.config}/drydock, never in the repository. Refusals exit 2.
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

MODULE="$ROOT/infra/aws/bedrock"
GUIDE="docs/aws-bootstrap.md"

refuse() {
  log "refused: $*"
  exit 2
}

usage() {
  log "usage: aws.sh plan|up|down|lint|test"
  exit 2
}

# Prints the physical path of directory DIR (symlinks resolved), or fails.
physical_dir() {
  (cd -P "$1" 2>/dev/null && pwd -P)
}

# Prints the physical path of FILE, following symlinks (bash 3.2 and macOS have no realpath -e).
physical_file() {
  local path="$1" link hops=0
  while [ -L "$path" ]; do
    hops=$((hops + 1))
    [ "$hops" -le 20 ] || return 1
    link="$(readlink "$path")"
    case "$link" in
      /*) path="$link" ;;
      *) path="$(dirname "$path")/$link" ;;
    esac
  done
  printf '%s/%s\n' "$(physical_dir "$(dirname "$path")")" "$(basename "$path")"
}

# Fails when PATH is the repository or inside it. It compares file identity (-ef) up the chain of
# parents, not spelling: on a case-insensitive filesystem a differently cased path is the same
# directory, and pwd -P keeps the case that was typed.
inside_repo() {
  local dir="$1"
  while :; do
    if [ -e "$dir" ] && [ "$dir" -ef "$ROOT" ]; then
      return 0
    fi
    [ "$dir" != "/" ] && [ "$dir" != "." ] || return 1
    dir="$(dirname "$dir")"
  done
}

# Removes every variable whose name starts with one of the given prefixes.
unset_prefixed() {
  local prefix name
  for prefix in "$@"; do
    for name in $(compgen -v "$prefix"); do
      unset "$name"
    done
  done
}

# Debug logs can carry request headers, TF_VAR_* would change the inputs behind the plan's back,
# TF_CLI_ARGS* would add flags this script did not choose, and a CLI config file, reattached provider
# or workspace would change what runs. Every TF_* and TOFU_* variable goes; the script sets its own.
scrub_tofu_env() {
  unset_prefixed TF_ TOFU_
  export TF_IN_AUTOMATION=1
  mkdir -p "$ROOT/.cache/tofu-plugins"
  export TF_PLUGIN_CACHE_DIR="$ROOT/.cache/tofu-plugins"
}

# Guards for plan, up and down, in this order, before any tofu call. Sets PRIV, TFVARS, AWS_DIR, PLAN.
guard_private() {
  local mode="$1" resolved
  case "$mode" in
    up) [ -n "${DRYDOCK_AWS_APPLY-}" ] || refuse "this changes the AWS account; set DRYDOCK_AWS_APPLY to the sha256 that make aws-plan printed (see $GUIDE)" ;;
    down) [ "${DRYDOCK_AWS_APPLY-}" = destroy ] || refuse "this removes the module's objects; set DRYDOCK_AWS_APPLY=destroy (see $GUIDE)" ;;
  esac
  [ -n "${AWS_PROFILE-}" ] || refuse "AWS_PROFILE is required; name the login profile of $GUIDE"
  if [ -n "${AWS_ACCESS_KEY_ID+x}" ] || [ -n "${AWS_SECRET_ACCESS_KEY+x}" ] || [ -n "${AWS_SESSION_TOKEN+x}" ]; then
    refuse "AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and AWS_SESSION_TOKEN must not be set: they override AWS_PROFILE silently"
  fi

  PRIV="${XDG_CONFIG_HOME:-$HOME/.config}/drydock"
  TFVARS="$PRIV/aws.tfvars"
  [ -f "$TFVARS" ] || refuse "$TFVARS is missing; copy infra/aws/bedrock/aws.tfvars.example there and fill it in (see $GUIDE)"
  resolved="$(physical_dir "$PRIV")" || refuse "cannot resolve $PRIV"
  ! inside_repo "$resolved" || refuse "$PRIV is inside the repository; the account ID and the state must stay outside it"
  resolved="$(physical_file "$TFVARS")" || refuse "cannot resolve $TFVARS"
  ! inside_repo "$resolved" || refuse "$TFVARS resolves to a path inside the repository"

  AWS_DIR="$PRIV/aws"
  if [ -e "$AWS_DIR" ]; then
    resolved="$(physical_dir "$AWS_DIR")" || refuse "$AWS_DIR is not a directory"
    ! inside_repo "$resolved" || refuse "$AWS_DIR resolves to a path inside the repository"
  else
    (umask 077 && mkdir -p "$AWS_DIR")
  fi
  chmod 700 "$AWS_DIR"
  PLAN="$AWS_DIR/plan.tfplan"
}

# Sets the environment and initialises OpenTofu with the state in the private directory.
init_private() {
  scrub_tofu_env
  export TF_DATA_DIR="$AWS_DIR/.terraform"
  require_cmd tofu "run make tools"
  tofu -chdir="$MODULE" init -input=false -lockfile=readonly "-backend-config=path=$AWS_DIR/terraform.tfstate"
}

cmd_plan() {
  guard_private plan
  init_private
  rm -f "$PLAN"
  tofu -chdir="$MODULE" plan -input=false "-var-file=$TFVARS" "-out=$PLAN"
  [ -f "$PLAN" ] || die "tofu wrote no plan file at $PLAN"
  PLAN_SHA="$(sha256_of "$PLAN")"
  log "plan sha256: $PLAN_SHA"
  log "after you approve it: AWS_PROFILE=$AWS_PROFILE DRYDOCK_AWS_APPLY=$PLAN_SHA make aws-up"
}

cmd_up() {
  guard_private up
  [ -f "$PLAN" ] || refuse "no saved plan at $PLAN; run make aws-plan first"
  # The consent is the digest of the plan that was approved, so a different plan is refused.
  [ "$(sha256_of "$PLAN")" = "$DRYDOCK_AWS_APPLY" ] ||
    refuse "DRYDOCK_AWS_APPLY is not the sha256 of the saved plan; review the plan make aws-plan printed and use its digest"
  # Consumed whether or not the apply succeeds: what was approved is applied once.
  trap 'rm -f "$PLAN"' EXIT
  init_private
  tofu -chdir="$MODULE" apply -input=false "$PLAN"
}

cmd_down() {
  guard_private down
  init_private
  tofu -chdir="$MODULE" destroy -input=false -auto-approve "-var-file=$TFVARS"
}

# lint and test touch no account: no AWS variable reaches tofu, the data directory is under .cache/.
init_offline() {
  unset_prefixed AWS_
  scrub_tofu_env
  mkdir -p "$ROOT/.cache/tofu-data"
  export TF_DATA_DIR="$ROOT/.cache/tofu-data"
  require_cmd tofu "run make tools"
  tofu -chdir="$MODULE" init -backend=false -input=false -lockfile=readonly
}

cmd_lint() {
  [ -x "$ROOT/.bin/tflint-ruleset-aws" ] || die "tflint-ruleset-aws is missing from .bin; run make tools"
  init_offline
  tofu -chdir="$MODULE" fmt -check -recursive
  tofu -chdir="$MODULE" validate
  # The tag rule reports at notice level, which tflint does not fail on by default.
  TFLINT_PLUGIN_DIR="$ROOT/.bin" tflint --config="$MODULE/.tflint.hcl" --chdir="$MODULE" --minimum-failure-severity=notice
}

cmd_test() {
  init_offline
  tofu -chdir="$MODULE" test "-var-file=$MODULE/aws.tfvars.example"
}

[ "$#" -eq 1 ] || usage
case "$1" in
  plan) cmd_plan ;;
  up) cmd_up ;;
  down) cmd_down ;;
  lint) cmd_lint ;;
  test) cmd_test ;;
  *) usage ;;
esac
