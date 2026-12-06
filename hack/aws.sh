#!/usr/bin/env bash
# Runs the AWS module (infra/aws/bedrock) with OpenTofu, behind the guards of docs/aws-bootstrap.md.
#
#   hack/aws.sh plan   save a plan; prints it and its sha256, applies nothing
#   hack/aws.sh up     apply the saved plan and only that (needs DRYDOCK_AWS_APPLY=<that sha256>)
#   hack/aws.sh down   destroy what the state lists (needs DRYDOCK_AWS_APPLY=destroy)
#   hack/aws.sh lint   tofu fmt, validate and tflint; no AWS, no credentials
#   hack/aws.sh test   the mocked tofu tests; no AWS, no credentials
#
# plan, up and down need AWS_PROFILE and refuse any AWS_* variable that selects credentials, a role, a
# credentials source or an endpoint (refuse_aws_overrides); only AWS_PROFILE and AWS_REGION reach
# tofu, and proxy and certificate variables are dropped. The AWS config files are read from the caller's HOME.
# The inputs (aws.tfvars), the state, the saved plan and OpenTofu's data directory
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
# An empty CLI config file keeps a ~/.tofurc (dev_overrides, provider_installation) from swapping
# providers. TF_CLI_CONFIG_FILE is the variable OpenTofu 1.13 reads; TOFU_CLI_CONFIG_FILE is set too as
# belt and braces.
scrub_tofu_env() {
  unset_prefixed TF_ TOFU_
  export TF_CLI_CONFIG_FILE=/dev/null TOFU_CLI_CONFIG_FILE=/dev/null
  export TF_IN_AUTOMATION=1
  mkdir -p "$ROOT/.cache/tofu-plugins"
  export TF_PLUGIN_CACHE_DIR="$ROOT/.cache/tofu-plugins"
}

# Refuses when an AWS_* variable that selects credentials, a role, a credentials source or an endpoint
# is set, since it would override AWS_PROFILE or send requests elsewhere. Names only, never values.
refuse_aws_overrides() {
  local name
  for name in $(compgen -v AWS_); do
    case "$name" in
      AWS_ACCESS_KEY_ID | AWS_ACCESS_KEY | AWS_SECRET_ACCESS_KEY | AWS_SECRET_KEY | AWS_SESSION_TOKEN | AWS_SECURITY_TOKEN | \
        AWS_WEB_IDENTITY_TOKEN_FILE | AWS_ROLE_ARN | AWS_ROLE_SESSION_NAME | AWS_SHARED_CREDENTIALS_FILE | AWS_CONFIG_FILE | \
        AWS_CONTAINER_CREDENTIALS_* | AWS_CONTAINER_AUTHORIZATION_TOKEN* | AWS_ENDPOINT_URL*)
        refuse "$name must not be set: it overrides AWS_PROFILE or redirects AWS (only AWS_PROFILE and AWS_REGION are passed on)"
        ;;
    esac
  done
}

# Keeps AWS_PROFILE and AWS_REGION; every other AWS_* variable is dropped before tofu runs.
keep_only_profile_and_region() {
  local name
  for name in $(compgen -v AWS_); do
    case "$name" in
      AWS_PROFILE | AWS_REGION) ;;
      *) unset "$name" ;;
    esac
  done
}

# Guards for plan, up and down, in this order, before any tofu call. Sets PRIV, TFVARS, STATE_DIR, PLAN.
guard_private() {
  local mode="$1" resolved base
  case "$mode" in
    up) [ -n "${DRYDOCK_AWS_APPLY-}" ] || refuse "this changes the AWS account; set DRYDOCK_AWS_APPLY to the sha256 that make aws-plan printed (see $GUIDE)" ;;
    down) [ "${DRYDOCK_AWS_APPLY-}" = destroy ] || refuse "this removes the module's objects; set DRYDOCK_AWS_APPLY=destroy (see $GUIDE)" ;;
  esac
  [ -n "${AWS_PROFILE-}" ] || refuse "AWS_PROFILE is required; name the login profile of $GUIDE"
  refuse_aws_overrides

  # tofu runs with -chdir=$MODULE, so a relative path would mean one thing here and another there.
  # Every private path is absolute and physical (symlinks resolved) before it is checked or passed on.
  base="${XDG_CONFIG_HOME:-}"
  if [ -z "$base" ]; then
    [ -n "${HOME-}" ] || refuse "HOME is empty, so the private directory cannot be found"
    base="$HOME/.config"
  fi
  case "$base" in
    /*) ;;
    *) refuse "the private directory's parent is not an absolute path (XDG_CONFIG_HOME or HOME): it would be read relative to different directories by this script and by tofu" ;;
  esac
  [ -d "$base/drydock" ] || refuse "$base/drydock is missing; create it and copy infra/aws/bedrock/aws.tfvars.example there as aws.tfvars (see $GUIDE)"
  PRIV="$(physical_dir "$base/drydock")" || refuse "cannot resolve $base/drydock"
  ! inside_repo "$PRIV" || refuse "$PRIV is inside the repository; the account ID and the state must stay outside it"
  TFVARS="$PRIV/aws.tfvars"
  [ -f "$TFVARS" ] || refuse "$TFVARS is missing; copy infra/aws/bedrock/aws.tfvars.example there and fill it in (see $GUIDE)"
  resolved="$(physical_file "$TFVARS")" || refuse "cannot resolve $TFVARS"
  ! inside_repo "$resolved" || refuse "$TFVARS resolves to a path inside the repository"

  STATE_DIR="$PRIV/aws"
  if [ ! -e "$STATE_DIR" ]; then
    (umask 077 && mkdir -p "$STATE_DIR")
  fi
  STATE_DIR="$(physical_dir "$STATE_DIR")" || refuse "$STATE_DIR is not a directory"
  ! inside_repo "$STATE_DIR" || refuse "$STATE_DIR resolves to a path inside the repository"
  chmod 700 "$STATE_DIR"
  PLAN="$STATE_DIR/plan.tfplan"
}

# A proxy or a certificate override would send provider downloads and AWS calls somewhere this script
# did not choose.
unset_network_overrides() {
  unset HTTPS_PROXY HTTP_PROXY ALL_PROXY NO_PROXY https_proxy http_proxy all_proxy no_proxy SSL_CERT_FILE SSL_CERT_DIR
}

# Sets the environment and initialises OpenTofu with the state in the private directory.
init_private() {
  keep_only_profile_and_region
  unset_network_overrides
  scrub_tofu_env
  export TF_DATA_DIR="$STATE_DIR/.terraform"
  require_cmd tofu "run make tools"
  tofu -chdir="$MODULE" init -input=false -lockfile=readonly "-backend-config=path=$STATE_DIR/terraform.tfstate"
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

refuse_digest() {
  refuse "DRYDOCK_AWS_APPLY is not the sha256 of the saved plan; review the plan make aws-plan printed and use its digest"
}

cmd_up() {
  guard_private up
  [ -f "$PLAN" ] || refuse "no saved plan at $PLAN; run make aws-plan first"
  # The consent is the digest of the plan that was approved, so a different plan is refused. The first
  # check refuses before any tofu call. Init can take a while (it downloads the provider), so the plan
  # is copied and checked again after init, and the copy is what is applied: the approved bytes are
  # what apply reads.
  [ "$(sha256_of "$PLAN")" = "$DRYDOCK_AWS_APPLY" ] || refuse_digest
  # Consumed from here on, whether or not init, the check or the apply succeeds: what was approved is
  # applied once.
  APPLY_COPY=""
  trap 'rm -f "$PLAN" "$APPLY_COPY"' EXIT
  init_private
  APPLY_COPY="$(mktemp "$STATE_DIR/apply.XXXXXX")"
  cp "$PLAN" "$APPLY_COPY"
  [ "$(sha256_of "$APPLY_COPY")" = "$DRYDOCK_AWS_APPLY" ] || refuse_digest
  tofu -chdir="$MODULE" apply -input=false "$APPLY_COPY"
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
