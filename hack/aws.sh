#!/bin/bash -p
# Runs the AWS modules with OpenTofu, behind the guards of docs/aws-bootstrap.md: infra/aws/bedrock, or
# infra/aws/eks (docs/eks.md) after the word eks.
#
#   hack/aws.sh [eks] plan          save a plan; prints it and its sha256, applies nothing
#   hack/aws.sh [eks] up            apply the saved plan and only that (asks for that plan's sha256 on the terminal)
#   hack/aws.sh [eks] plan-destroy  save a plan that destroys what the state lists; prints it and its sha256
#   hack/aws.sh [eks] down          apply the saved destroy plan and only that (asks for that plan's sha256 on the terminal)
#   hack/aws.sh eks output trust|caller_trust   print that output of the EKS state on standard output
#   hack/aws.sh lint   tofu fmt, validate and tflint on both modules; no AWS, no credentials
#   hack/aws.sh test   the mocked tofu tests of both modules; no AWS, no credentials
#
# Each module has its own inputs, state directory, data directory and saved plans (select_module), so a plan
# of one is never at a path the other applies.
#
# plan, plan-destroy, up, down and output need AWS_PROFILE. They keep AWS_PROFILE and AWS_REGION and drop every
# other AWS_* variable, so the named profile decides the credentials. They run tofu by construction, not by
# deny-list:
# - the script re-executes itself once under env -i (clean_env) with an explicit list of variables, so
#   neither CDPATH, DEVELOPER_DIR, SDKROOT, BASH_ENV, SHELLOPTS nor anything else of the caller's
#   environment reaches it; PATH is the system directories from then on (the shebang's -p ignores
#   BASH_ENV and imported functions), so nothing in .bin or on the caller's PATH is ever looked up;
# - tofu is the binary from the OpenTofu release archive, whose sha256 is checked against the checksum
#   tracked in git at HEAD on every run, extracted fresh (provision_tofu), not .bin/tofu;
# - tofu starts under `env -i` with a fixed allow-list (tofu_env), so nothing else of the caller's
#   environment reaches it;
# - it runs in a copy of the module made from the blobs git tracks at HEAD (materialise_module), so no
#   ignored or untracked file in the repository can change the configuration.
# lint and test are the pre-commit gates, so they run the module as it is in the working tree
# (copy_working_module: tracked and untracked files git does not ignore, modified or not). They reach no
# account whatever the module holds: no credential is in their environment (init_offline).
# HOME must be the user's own home directory from the password database. Only tofu gets it: it needs
# the profile's config and its SSO cache. Every other child (git, curl, unzip, mktemp, ...) runs with
# HOME set to a fresh empty directory (clean_env); tofu gets AWS_PROFILE and AWS_REGION from its own allow-list.
# Threat model: it defends against files in the repository that git does not track, the environment, the
# user's git, AWS and OpenTofu config files and stale files in the private directory. It trusts the tracked
# files of the checked-out commit and the settings of the named AWS profile; code already running as the
# user is out of scope, since it already holds the AWS sign-in session (docs/aws-bootstrap.md).
# The inputs (aws.tfvars, eks.tfvars), the state, the saved plans, the module copy and OpenTofu's data
# directory live in the fixed directory <your home directory>/.config/drydock (XDG_CONFIG_HOME is ignored),
# never in the repository; it and the tfvars file must be yours, not links, not writable by others.
# Refusals exit 2.
# shellcheck disable=SC1091
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
. "$_here/lib.sh"
unset _here
# Re-executes once under env -i, keeping only what this script reads: AWS_PROFILE, AWS_REGION and HOME
# (check_home compares it with the password database; it is CALLER_HOME from then on). Every other AWS_*
# variable is dropped. Consent to apply or destroy is never an environment variable: up and down ask for the
# plan's sha256 on the terminal (apply_saved).
# lint and test keep nothing: they reach no account, so no AWS_* variable is passed to anything they start.
_sub="${1:-}"
[ "$_sub" != eks ] || _sub="${2:-}"
case "$_sub" in
  plan | plan-destroy | up | down | output)
    clean_env "AWS_PROFILE AWS_REGION HOME" "$@"
    ;;
  *) clean_env "" "$@" ;;
esac
unset _sub

WORK_MODULE=""
TOFU_SCRATCH=""
TOFU_HOME=""
APPLY_COPY=""
CONSUME_PLAN=""

refuse() {
  log "refused: $*"
  exit 2
}

usage() {
  log "usage: aws.sh plan|plan-destroy|up|down|lint|test"
  log "       aws.sh eks plan|plan-destroy|up|down|output trust|caller_trust"
  exit 2
}

# select_module bedrock|eks sets everything that differs between the two modules; nothing else in this script
# depends on which one it is. INPUTS, STATE_NAME, PLAN_NAME and DESTROY_NAME are names in the private
# directory (the two plans are in the state directory), MAKE_PREFIX begins the module's make targets.
select_module() {
  case "$1" in
    bedrock)
      MODULE_REL=infra/aws/bedrock
      GUIDE="docs/aws-bootstrap.md"
      INPUTS=aws.tfvars
      STATE_NAME=aws
      PLAN_NAME=plan.tfplan
      DESTROY_NAME=destroy.tfplan
      MAKE_PREFIX=aws
      ;;
    eks)
      MODULE_REL=infra/aws/eks
      GUIDE="docs/eks.md"
      INPUTS=eks.tfvars
      STATE_NAME=eks
      PLAN_NAME=eks-plan.tfplan
      DESTROY_NAME=eks-destroy.tfplan
      MAKE_PREFIX=eks
      ;;
    *) die "no module $1" ;;
  esac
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

# The AWS config files are read from HOME, so a HOME that is not the user's own would read someone
# else's profiles. clean_env kept the caller's HOME as CALLER_HOME and found the user's own in the
# password database (REAL_HOME). Sets USER_HOME, the only home tofu gets.
check_home() {
  USER_HOME="$REAL_HOME"
  if [ -z "$CALLER_HOME" ] || ! [ -d "$CALLER_HOME" ] || ! [ "$CALLER_HOME" -ef "$USER_HOME" ]; then
    refuse "HOME is ${CALLER_HOME:-unset} but this user's home directory is $USER_HOME; run with HOME=$USER_HOME"
  fi
}

# Guards for plan, up, down and output, in this order, before any tofu call. Sets PRIV, TFVARS, STATE_DIR,
# PLAN, DESTROY_PLAN.
guard_private() {
  local mode="$1" resolved base other
  [ -n "${AWS_PROFILE-}" ] || refuse "AWS_PROFILE is required; name the login profile of $GUIDE"
  check_home

  # tofu runs with -chdir, so a relative path would mean one thing here and another there.
  # Every private path is absolute and physical (symlinks resolved) before it is checked or passed on.
  base="$USER_HOME/.config"
  [ -d "$base/drydock" ] || refuse "$base/drydock is missing; create it and copy $MODULE_REL/$INPUTS.example there as $INPUTS (see $GUIDE)"
  PRIV="$(physical_dir "$base/drydock")" || refuse "cannot resolve $base/drydock"
  ! inside_repo "$PRIV" || refuse "$PRIV is inside the repository; the account ID and the state must stay outside it"
  TFVARS="$PRIV/$INPUTS"
  [ -f "$TFVARS" ] || refuse "$TFVARS is missing; copy $MODULE_REL/$INPUTS.example there and fill it in (see $GUIDE)"
  resolved="$(physical_file "$TFVARS")" || refuse "cannot resolve $TFVARS"
  ! inside_repo "$resolved" || refuse "$TFVARS resolves to a path inside the repository"
  for resolved in "$base/drydock" "$TFVARS"; do
    if problem="$(private_path_problem "$resolved")"; then
      refuse "$resolved $problem; the private directory and the files read from it must be yours, not links, not writable by others"
    fi
  done

  STATE_DIR="$PRIV/$STATE_NAME"
  if [ ! -e "$STATE_DIR" ]; then
    (umask 077 && mkdir -p "$STATE_DIR")
  fi
  STATE_DIR="$(physical_dir "$STATE_DIR")" || refuse "$STATE_DIR is not a directory"
  ! inside_repo "$STATE_DIR" || refuse "$STATE_DIR resolves to a path inside the repository"
  # A link from one module's state directory or state file to the other's would plan one module against what
  # the other made, so that a destroy plan of this one would remove the other.
  for other in aws eks; do
    [ "$other" != "$STATE_NAME" ] || continue
    if [ "$STATE_DIR" -ef "$PRIV/$other" ] || [ "$STATE_DIR/terraform.tfstate" -ef "$PRIV/$other/terraform.tfstate" ]; then
      refuse "$PRIV/$STATE_NAME and $PRIV/$other are the same state; each module keeps its own"
    fi
  done
  chmod 700 "$STATE_DIR"
  PLAN="$STATE_DIR/$PLAN_NAME"
  DESTROY_PLAN="$STATE_DIR/$DESTROY_NAME"
}

# Fills TOFU_ENV, the whole environment tofu gets. Nothing else of the caller's environment reaches
# tofu (OTEL_*, GODEBUG, proxies, SSL_*, TF_*, TOFU_*, other AWS_*). An empty CLI config keeps a
# ~/.tofurc (dev_overrides, provider_installation) from swapping providers. TF_WORKSPACE=default, and
# removing a stale <data dir>/environment file before init, keep the state in the default workspace
# whatever an earlier run left behind. PATH is the system directories, so a credential_process in
# the profile resolves to the system's tools, not to .bin.
tofu_env() {
  local home_dir="$1" data_dir="$2"
  TOFU_ENV=("PATH=$PATH" "HOME=$home_dir" "TF_DATA_DIR=$data_dir" "TF_CLI_CONFIG_FILE=/dev/null"
    "TF_IN_AUTOMATION=1" "TF_INPUT=0" "TF_WORKSPACE=default" "LANG=C" "LC_ALL=C"
    "AWS_SHARED_CREDENTIALS_FILE=/dev/null")
  case "${TMPDIR-}" in
    /*) TOFU_ENV+=("TMPDIR=$TMPDIR") ;;
  esac
}

# Sets TOFU_BIN to a tofu extracted from the OpenTofu release archive for this platform. The version
# and the archive's sha256 are read from install/versions.env and install/checksums.txt as git tracks
# them at HEAD, the archive is cached in CACHE_DIR (downloaded from the URL hack/tools.sh uses when
# missing) and checked against that checksum on every run, and the binary is extracted into a fresh
# directory under SCRATCH_PARENT. .bin/tofu is ignored by git and can be replaced, so it is not used.
provision_tofu() {
  local cache_dir="$1" scratch_parent="$2" plat version asset want archive tmp
  plat="$(platform)"
  version="$(git_plain cat-file blob HEAD:install/versions.env | sed -n 's/^OPENTOFU_VERSION=\([0-9][0-9.]*\)$/\1/p')" ||
    refuse "git cannot read install/versions.env at HEAD"
  [ -n "$version" ] || refuse "install/versions.env at HEAD has no OPENTOFU_VERSION"
  asset="tofu_${version}_${plat%-*}_${plat#*-}.zip"
  want="$(git_plain cat-file blob HEAD:install/checksums.txt | awk -v asset="$asset" '$2 == asset { print $1 }')" ||
    refuse "git cannot read install/checksums.txt at HEAD"
  [ "${#want}" -eq 64 ] || refuse "install/checksums.txt at HEAD has no sha256 for $asset"
  (umask 077 && mkdir -p "$cache_dir")
  archive="$cache_dir/$asset"
  if [ ! -e "$archive" ]; then
    log "downloading $asset"
    tmp="$(mktemp "$cache_dir/download.XXXXXX")"
    if ! fetch_get "https://github.com/opentofu/opentofu/releases/download/v$version/$asset" -L -o "$tmp"; then
      rm -f "$tmp"
      refuse "cannot download $asset; put the release archive at $archive"
    fi
    mv "$tmp" "$archive"
  fi
  [ "$(sha256_of "$archive")" = "$want" ] ||
    refuse "$archive does not match the sha256 tracked for $asset; remove it to download the release again"
  TOFU_SCRATCH="$(mktemp -d "$scratch_parent/tofu.XXXXXX")"
  unzip -q -o "$archive" tofu -d "$TOFU_SCRATCH" || refuse "cannot extract tofu from $archive"
  chmod 700 "$TOFU_SCRATCH/tofu"
  TOFU_BIN="$TOFU_SCRATCH/tofu"
}

# Runs tofu under env -i with exactly TOFU_ENV.
run_tofu() {
  env -i "${TOFU_ENV[@]}" "$TOFU_BIN" "$@"
}

# Removes the module copy, the extracted tofu, the offline home, the plan copy, once up or down has
# begun the consumed plan, and the private scratch home.
cleanup() {
  [ -z "$WORK_MODULE" ] || rm -rf "$WORK_MODULE"
  [ -z "$TOFU_SCRATCH" ] || rm -rf "$TOFU_SCRATCH"
  [ -z "$TOFU_HOME" ] || rm -rf "$TOFU_HOME"
  [ -z "$APPLY_COPY" ] || rm -f "$APPLY_COPY"
  [ -z "$CONSUME_PLAN" ] || rm -f "$CONSUME_PLAN"
  remove_private_dirs
}

# Replaces private_home's EXIT trap once for every subcommand, and turns INT and TERM into exits so
# cleanup runs on them too.
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# Prints one line per way the module in the working tree differs from HEAD, and nothing when it is as
# committed. It runs no filter, hook or monitor from configuration (git status would run a configured
# clean filter): the index is compared with HEAD by object id, each tracked file is hashed without
# filters, and every untracked file, ignored or not, is listed. The data directory .terraform/ is
# allowed.
module_changes() {
  local head index entry path oid
  head="$(git_plain ls-tree -r -z HEAD -- "$MODULE_REL" | tr '\0' '\n' |
    awk -F'\t' '{ split($1, a, " "); print a[1], a[3], $2 }' | LC_ALL=C sort)" || return 1
  index="$(git_plain ls-files -s -z -- "$MODULE_REL" | tr '\0' '\n' |
    awk -F'\t' '{ split($1, a, " "); print a[1], (a[3] == 0 ? a[2] : "unmerged"), $2 }' | LC_ALL=C sort)" || return 1
  [ "$head" = "$index" ] || printf 'the index differs from HEAD:\n%s\n' "$(printf '%s\n%s\n' "$head" "$index" | LC_ALL=C sort | uniq -u)"
  while IFS=' ' read -r _ oid path; do
    [ -n "$path" ] || continue
    if [ ! -f "$ROOT/$path" ] || [ -L "$ROOT/$path" ]; then
      printf '%s: missing or not a regular file\n' "$path"
    elif [ "$(git_plain hash-object --no-filters "$ROOT/$path")" != "$oid" ]; then
      printf '%s: differs from HEAD\n' "$path"
    fi
  done <<<"$head"
  while IFS= read -r -d '' entry; do
    case "$entry" in
      "$MODULE_REL"/.terraform/*) ;;
      *) printf '%s: untracked or ignored file\n' "$entry" ;;
    esac
  done < <(git_plain ls-files -o -z -- "$MODULE_REL")
}

# Copies the module as git tracks it at HEAD into a fresh directory under PARENT, and tofu runs there,
# never in the repository. OpenTofu loads every *.auto.tfvars and terraform.tfvars in its directory,
# and those are gitignored here, so a file in the repository's module directory would change the inputs
# without the plan showing where from. The copy has only committed files, so the plan is of the code
# that review saw: a module that differs from HEAD, or with an untracked or ignored file other than
# .terraform/, is refused. Each file is its blob, byte for byte: git archive and checkout would run
# smudge, ident, export-subst and eol conversions from local or global git configuration, so the blobs
# are read with cat-file and each copy is hashed again without filters. Sets WORK_MODULE.
materialise_module() {
  local parent="$1" changes entry meta path oid mode count=0
  changes="$(module_changes)" || refuse "git cannot read the repository at $ROOT"
  if [ -n "$changes" ]; then
    log "the module has changes that are not committed, or files git does not track:"
    printf '%s\n' "$changes" >&2
    refuse "commit or remove them; the plan is of the committed module only"
  fi
  WORK_MODULE="$(mktemp -d "$parent/module.XXXXXX")"
  while IFS= read -r -d '' entry; do
    meta="${entry%%$'\t'*}"
    path="${entry#*$'\t'}"
    mode="${meta%% *}"
    oid="${meta##* }"
    [ "$mode" = 100644 ] || refuse "$path is a symlink, an executable or another special entry (mode $mode); the module holds plain files only"
    case "/$path/" in
      */../* | */./* | //*) refuse "unexpected path $path in the module" ;;
    esac
    case "$(basename "$path")" in
      terraform.tfvars | terraform.tfvars.json | *.auto.tfvars | *.auto.tfvars.json)
        refuse "the module tracks a variable file that tofu would load by itself ($path)"
        ;;
    esac
    mkdir -p "$WORK_MODULE/$(dirname "$path")"
    git_plain cat-file blob "$oid" >"$WORK_MODULE/$path" || refuse "cannot read $path at HEAD out of git"
    [ "$(git_plain hash-object --no-filters "$WORK_MODULE/$path")" = "$oid" ] ||
      refuse "the copy of $path differs from the blob git tracks at HEAD"
    count=$((count + 1))
  done < <(git_plain ls-tree -r -z "HEAD:$MODULE_REL")
  [ "$count" -gt 0 ] || refuse "git lists no module files at HEAD"
  [ -f "$WORK_MODULE/.terraform.lock.hcl" ] || refuse "the module has no tracked .terraform.lock.hcl"
}

# git for reading the repository: no attributes file, hooks or filesystem monitor from configuration.
git_plain() {
  git -c core.attributesFile=/dev/null -c core.hooksPath=/dev/null -c core.fsmonitor=false -C "$ROOT" --work-tree="$ROOT" "$@"
}

# Copies the module as it is in the working tree, for lint and test: every file git lists as tracked or
# as untracked and not ignored (ls-files runs no filter), byte for byte, so a modified module file or a
# new test file is checked before it is committed. Ignored files (tfvars, .terraform/) are not copied.
# The copy is a regular-file tree in a fresh directory under PARENT; nothing here reaches credentials,
# because init_offline gives tofu none. Sets WORK_MODULE.
copy_working_module() {
  local parent="$1" path path_in_module count=0
  WORK_MODULE="$(mktemp -d "$parent/module.XXXXXX")"
  while IFS= read -r -d '' path; do
    case "/$path/" in
      */../* | */./* | //*) refuse "unexpected path $path in the module" ;;
    esac
    [ -e "$ROOT/$path" ] || [ -L "$ROOT/$path" ] || continue # deleted in the working tree
    if [ ! -f "$ROOT/$path" ] || [ -L "$ROOT/$path" ]; then
      refuse "$path is a symlink or not a regular file; the module holds plain files only"
    fi
    case "$(basename "$path")" in
      terraform.tfvars | terraform.tfvars.json | *.auto.tfvars | *.auto.tfvars.json)
        refuse "the module holds a variable file that tofu would load by itself ($path)"
        ;;
    esac
    path_in_module="${path#"$MODULE_REL"/}"
    mkdir -p "$WORK_MODULE/$(dirname "$path_in_module")"
    cp "$ROOT/$path" "$WORK_MODULE/$path_in_module" || refuse "cannot copy $path"
    count=$((count + 1))
  done < <(git_plain -c core.excludesFile=/dev/null ls-files -z --cached --others --exclude-standard -- "$MODULE_REL")
  [ "$count" -gt 0 ] || refuse "git lists no module files"
  [ -f "$WORK_MODULE/.terraform.lock.hcl" ] || refuse "the module has no .terraform.lock.hcl"
}

# Sets the environment, extracts the verified tofu, copies the module and initialises OpenTofu with the
# state in the private directory.
init_private() {
  tofu_env "$USER_HOME" "$STATE_DIR/.terraform"
  TOFU_ENV+=("AWS_PROFILE=$AWS_PROFILE")
  [ -z "${AWS_REGION-}" ] || TOFU_ENV+=("AWS_REGION=$AWS_REGION")
  provision_tofu "$PRIV/cache" "$STATE_DIR"
  materialise_module "$STATE_DIR"
  rm -f "$STATE_DIR/.terraform/environment"
  run_tofu -chdir="$WORK_MODULE" init -input=false -lockfile=readonly "-backend-config=path=$STATE_DIR/terraform.tfstate"
}

cmd_plan() {
  guard_private plan
  # A refusal or a failure from here on must not leave an earlier plan to be applied.
  rm -f "$PLAN"
  init_private
  run_tofu -chdir="$WORK_MODULE" plan -input=false "-var-file=$TFVARS" "-out=$PLAN"
  [ -f "$PLAN" ] || die "tofu wrote no plan file at $PLAN"
  PLAN_SHA="$(sha256_of "$PLAN")"
  log "plan sha256: $PLAN_SHA"
  log "after you approve it: AWS_PROFILE=$AWS_PROFILE make $MAKE_PREFIX-up, and type $PLAN_SHA when it asks"
}

# Saves a plan that destroys what the state lists, to a file of its own: a destroy plan cannot be applied
# by up, nor an ordinary plan by down. down applies exactly this file, bound to its sha256 like up.
cmd_plan_destroy() {
  guard_private plan-destroy
  rm -f "$DESTROY_PLAN"
  init_private
  run_tofu -chdir="$WORK_MODULE" plan -destroy -input=false "-var-file=$TFVARS" "-out=$DESTROY_PLAN"
  [ -f "$DESTROY_PLAN" ] || die "tofu wrote no plan file at $DESTROY_PLAN"
  PLAN_SHA="$(sha256_of "$DESTROY_PLAN")"
  log "destroy plan sha256: $PLAN_SHA"
  log "after you approve it: AWS_PROFILE=$AWS_PROFILE make $MAKE_PREFIX-down, and type $PLAN_SHA when it asks"
}

refuse_digest() {
  refuse "what was typed is not the sha256 of the saved plan; review the plan $1 printed and type its digest"
}

# ask_consent PROMPT: reads one line from the terminal (TTY_DEV, /dev/tty) into CONSENT. Consent is typed
# by a person, never taken from the environment, a pipe or a file the caller controls: with no terminal
# there is no consent. It is not a command substitution, so a refusal ends the script.
CONSENT=""
ask_consent() {
  printf '%s' "$1" >&2
  CONSENT=""
  { IFS= read -r CONSENT <"$TTY_DEV"; } 2>/dev/null || {
    printf '\n' >&2
    refuse "there is no terminal to type the plan digest on; consent is not read from the environment or from a pipe (see $GUIDE)"
  }
  printf '\n' >&2
}

# apply_saved PLAN_FILE MAKE_TARGET WHAT: the consent is the digest of the plan that was approved, typed on
# the terminal, so a different plan is refused. The first check refuses before any tofu call. Init can take
# a while (it downloads the provider), so the plan is copied and checked again after init, and the copy
# is what is applied: the approved bytes are what apply reads. The saved plan is consumed from the first
# check on, whether or not init, the second check or the apply succeeds: what was approved is applied once.
apply_saved() {
  local plan_file="$1" planner="$2" what="$3" consent
  [ -f "$plan_file" ] || refuse "no saved plan at $plan_file; run make $planner first"
  ask_consent "this $what; type the sha256 that make $planner printed: "
  consent="$CONSENT"
  [ "$(sha256_of "$plan_file")" = "$consent" ] || refuse_digest "make $planner"
  CONSUME_PLAN="$plan_file"
  init_private
  APPLY_COPY="$(mktemp "$STATE_DIR/apply.XXXXXX")"
  cp "$plan_file" "$APPLY_COPY"
  [ "$(sha256_of "$APPLY_COPY")" = "$consent" ] || refuse_digest "make $planner"
  run_tofu -chdir="$WORK_MODULE" apply -input=false "$APPLY_COPY"
}

cmd_up() {
  guard_private up
  apply_saved "$PLAN" "$MAKE_PREFIX-plan" "changes the AWS account"
}

cmd_down() {
  guard_private down
  apply_saved "$DESTROY_PLAN" "$MAKE_PREFIX-plan-destroy" "removes the module's objects from the AWS account"
}

# cmd_output NAME prints one output of the module's state on standard output and writes no file of its own.
# The caller redirects it into a file, so what init prints goes to standard error.
cmd_output() {
  guard_private output
  init_private >&2
  # On a state with no outputs, before the first up and after down, -raw prints a warning on standard output
  # and exits 0, which a redirect would save as the value. -json fails there.
  run_tofu -chdir="$WORK_MODULE" output -json "$1" >/dev/null ||
    refuse "no output $1 to print: run make $MAKE_PREFIX-plan and make $MAKE_PREFIX-up first"
  run_tofu -chdir="$WORK_MODULE" output -raw "$1"
}

# lint and test touch no account, and no credential is reachable: HOME is a fresh empty directory, the
# AWS config and credentials files are /dev/null, and no AWS_* variable passes. They run each module as
# it is in the working tree (copy_working_module), with the verified tofu, so a provider block in a
# module or test file, tracked or not, finds no credentials.
init_offline() {
  local data_dir="$ROOT/.cache/tofu-data"
  mkdir -p "$ROOT/.cache/tofu-plugins" "$data_dir"
  TOFU_HOME="$(mktemp -d "$ROOT/.cache/home.XXXXXX")"
  tofu_env "$TOFU_HOME" "$data_dir"
  TOFU_ENV+=("AWS_CONFIG_FILE=/dev/null" "TF_PLUGIN_CACHE_DIR=$ROOT/.cache/tofu-plugins")
  provision_tofu "$ROOT/.cache" "$ROOT/.cache"
  rm -f "$data_dir/environment"
}

# Copies the selected module, after removing the copy of the one before it, and initialises OpenTofu there.
init_module_offline() {
  [ -z "$WORK_MODULE" ] || rm -rf "$WORK_MODULE"
  copy_working_module "$ROOT/.cache"
  log "$MODULE_REL"
  run_tofu -chdir="$WORK_MODULE" init -backend=false -input=false -lockfile=readonly
}

cmd_lint() {
  local tflint module
  tflint="$(trusted_tool tflint)"
  trusted_tool tflint-ruleset-aws >/dev/null
  init_offline
  for module in bedrock eks; do
    select_module "$module"
    init_module_offline
    run_tofu -chdir="$WORK_MODULE" fmt -check -recursive
    run_tofu -chdir="$WORK_MODULE" validate
    # The tag rule reports at notice level, which tflint does not fail on by default.
    env -i "PATH=$PATH" "HOME=$TOFU_HOME" "AWS_CONFIG_FILE=/dev/null" "AWS_SHARED_CREDENTIALS_FILE=/dev/null" \
      "TFLINT_PLUGIN_DIR=$ROOT/.bin" "$tflint" --config="$WORK_MODULE/.tflint.hcl" --chdir="$WORK_MODULE" --minimum-failure-severity=notice
  done
}

cmd_test() {
  local module
  init_offline
  for module in bedrock eks; do
    select_module "$module"
    init_module_offline
    run_tofu -chdir="$WORK_MODULE" test "-var-file=$WORK_MODULE/$INPUTS.example"
  done
}

# The arguments are [eks] plan|plan-destroy|up|down, eks output trust|caller_trust, or lint|test.
if [ "${1:-}" = eks ]; then
  shift
  case "$#:${1:-}:${2:-}" in
    1:plan: | 1:plan-destroy: | 1:up: | 1:down: | 2:output:trust | 2:output:caller_trust) ;;
    *) usage ;;
  esac
  select_module eks
else
  case "$#:${1:-}" in
    1:plan | 1:plan-destroy | 1:up | 1:down | 1:lint | 1:test) ;;
    *) usage ;;
  esac
  select_module bedrock
fi
# git must read this repository only: clean_env left no GIT_* variable from the caller, and set
# GIT_CONFIG_NOSYSTEM and GIT_CONFIG_GLOBAL, so no configuration file is read either.
for _tool in git curl unzip; do
  require_cmd "$_tool" "install $_tool"
done
case "$1" in
  plan) cmd_plan ;;
  plan-destroy) cmd_plan_destroy ;;
  up) cmd_up ;;
  down) cmd_down ;;
  output) cmd_output "$2" ;;
  lint) cmd_lint ;;
  test) cmd_test ;;
esac
