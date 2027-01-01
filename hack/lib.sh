#!/usr/bin/env bash
# Shared shell library, sourced by every script in hack/. Works on bash 3.2.
set -euo pipefail

# The names exported when the script started, kept for clean_env to check. compgen is a builtin, and
# no external command runs before clean_env can re-execute a script that handles a secret: it must not
# look anything up on the caller's PATH, which may start with .bin.
_drydock_initial_env="$(compgen -e)"

# CDPATH="" keeps an inherited CDPATH from making cd resolve the directory somewhere else (and print it).
case "${BASH_SOURCE[0]}" in
  */*) _lib_dir="$(CDPATH="" cd -P -- "${BASH_SOURCE[0]%/*}" && pwd -P)" ;;
  *) _lib_dir="$(CDPATH="" cd -P -- . && pwd -P)" ;;
esac
ROOT="${_lib_dir%/*}"
unset _lib_dir
export ROOT

export PATH="$ROOT/.bin:$PATH"

# Validate platform/trust variable pairings with builtins only (no external commands before clean_env).
# Under existing/disposable, point KUBECONFIG at an ENOTDIR sentinel until use_cluster_kubeconfig runs
# so client-go fails closed instead of reading ~/.kube/config or falling back to http://localhost:8080.
case "${DRYDOCK_PLATFORM-}" in
  "" | kind)
    if [ -n "${DRYDOCK_KUBECONFIG-}" ]; then
      printf '%s: error: DRYDOCK_KUBECONFIG is allowed only when DRYDOCK_PLATFORM=existing\n' "${0##*/}" >&2
      exit 2
    fi
    if [ -n "${DRYDOCK_DISPOSABLE_TRUST_FILE-}" ] || [ -n "${DRYDOCK_DISPOSABLE_TRUST_SHA256-}" ]; then
      printf '%s: error: DRYDOCK_DISPOSABLE_TRUST_FILE and DRYDOCK_DISPOSABLE_TRUST_SHA256 are allowed only when DRYDOCK_PLATFORM=disposable\n' "${0##*/}" >&2
      exit 2
    fi
    export KUBECONFIG="$ROOT/.kube/config"
    ;;
  existing)
    if [ -n "${DRYDOCK_DISPOSABLE_TRUST_FILE-}" ] || [ -n "${DRYDOCK_DISPOSABLE_TRUST_SHA256-}" ]; then
      printf '%s: error: DRYDOCK_DISPOSABLE_TRUST_FILE and DRYDOCK_DISPOSABLE_TRUST_SHA256 are allowed only when DRYDOCK_PLATFORM=disposable\n' "${0##*/}" >&2
      exit 2
    fi
    export KUBECONFIG="/dev/null/drydock-disabled"
    ;;
  disposable)
    if [ -n "${DRYDOCK_KUBECONFIG-}" ]; then
      printf '%s: error: DRYDOCK_KUBECONFIG is allowed only when DRYDOCK_PLATFORM=existing\n' "${0##*/}" >&2
      exit 2
    fi
    export KUBECONFIG="/dev/null/drydock-disabled"
    ;;
  *)
    printf '%s: error: invalid DRYDOCK_PLATFORM (expected kind, existing, or disposable)\n' "${0##*/}" >&2
    exit 2
    ;;
esac

# install/versions.env is data: every line is blank, a # comment or KEY=VALUE with a plain value, exported
# here. It is never sourced, so a line of it that is a command ($(...), `...`, ;, &) runs nothing and
# stops the script instead.
_versions_line=0
set -a
while IFS= read -r _versions_text || [ -n "$_versions_text" ]; do
  _versions_line=$((_versions_line + 1))
  case "$_versions_text" in "" | "#"*) continue ;; esac
  if [[ "$_versions_text" =~ ^([A-Z][A-Z0-9_]*)=([A-Za-z0-9._:@/+-]*)$ ]]; then
    printf -v "${BASH_REMATCH[1]}" '%s' "${BASH_REMATCH[2]}"
  else
    echo "error: install/versions.env line $_versions_line is not KEY=VALUE with a plain value; refusing to read it" >&2
    exit 1
  fi
done <"$ROOT/install/versions.env"
set +a
unset _versions_line _versions_text

_script_name="${0##*/}"

# The directories system tools are looked up in by a script that handles a secret or a credential.
SYSTEM_PATH="/usr/bin:/bin:/usr/sbin:/sbin"

# The directories go is taken from by a script that builds a program it then hands a credential to, in
# order: the official installer's, Homebrew's (Apple silicon, then Intel) and the system's. Never .bin and,
# on a workstation, never the caller's PATH; in CI the directory setup-go put on the job's PATH comes first
# (CI_GO_DIRS, see use_go).
GO_DIRS="/usr/local/go/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin"

# In CI only: the directories of the go on the job's PATH and of GOROOT/bin, as clean_env found them before
# it replaced PATH (ci_go_dirs). Empty everywhere else.
CI_GO_DIRS=""

# The directories where a docker CLI lives when it is not a system one (Docker Desktop, Homebrew). Only
# commands that need docker and hold no secret of the script's own (kind, docker) get them, after
# SYSTEM_PATH.
DOCKER_DIRS="/usr/local/bin:/opt/homebrew/bin"

# Replaces PATH with SYSTEM_PATH: not .bin, not the caller's directories. A script that passes a
# secret to a tool calls this first, runs project tools only through trusted_tool, and everything else
# by name from the system directories.
use_system_path() {
  PATH="$SYSTEM_PATH"
  export PATH
}

# clean_env NAMES "$@": a script that handles a secret or a credential calls it first, right after
# sourcing this file, and it re-executes the script once under `env -i` with an explicit list, so
# nothing else of the caller's environment (CDPATH, BASH_ENV, SHELLOPTS, DEVELOPER_DIR, SDKROOT, GIT_*,
# proxies, ...) reaches the script or anything it starts. The list is PATH=SYSTEM_PATH, LANG=C,
# LC_ALL=C, TERM and TMPDIR (absolute only) when set, and NAMES: a space-separated list of the variables
# this script documents it needs. HOME means the caller's
# HOME is kept (as CALLER_HOME, below), and a ! in front of a name marks a secret: it is kept like the
# others, and the re-executed script makes it a shell variable that no child process receives
# (withhold_from_children) before it starts any process at all. The re-executed script is marked with
# its own pid (exec keeps it); it checks that nothing outside the list is exported, so a marker set by
# the caller cannot skip the cleaning. The steps before the exec are shell builtins and /usr/bin/env:
# nothing is looked up on the caller's PATH, in .bin or in the working directory.
#
# After the re-execution, and after the secrets are withheld, every child of the script runs with
# HOME set to a fresh empty 0700 directory (private_home), so a configuration file under the user's
# own home (~/.gitconfig, ~/.curlrc, ~/.kube/kuberc, ~/.docker/config.json, ~/.jq, ~/.config/...) steers
# nothing. The user's own home directory is REAL_HOME, a shell variable only.
clean_env() {
  # The names are words, never patterns: a name with a * is refused, and a file called AWS_zz in the
  # working directory must not turn AWS_* into a list of file names before that.
  set -f
  local names="${1-}" name var allowed secrets="" plain="" keyring="" ignored="" ci=0
  shift
  for name in $names; do
    case "$name" in
      '@'*)
        [ -n "${name#@}" ] || continue
        keyring="$keyring ${name#@}"
        ;;
      '!'*)
        [ -n "${name#!}" ] || continue
        secrets="$secrets ${name#!}"
        plain="$plain ${name#!}"
        ;;
      *) plain="$plain $name" ;;
    esac
  done
  names="$plain"
  # Fail closed when a non-kind DRYDOCK_PLATFORM is passed to a script that did not opt into it.
  if [ -n "${DRYDOCK_PLATFORM-}" ] && [ "$DRYDOCK_PLATFORM" != kind ]; then
    case " $names " in
      *" DRYDOCK_PLATFORM "*) ;;
      *)
        log "error: DRYDOCK_PLATFORM=$DRYDOCK_PLATFORM is not supported by this script"
        exit 2
        ;;
    esac
  fi
  if [ "${_DRYDOCK_CLEAN-}" = "$$" ]; then
    ! secrets_from_env || ci=1 # decided by the first run, before the exec
  elif [ "$(keyring_platform)" = linux ] && [ "${GITHUB_ACTIONS-}" = true ]; then
    ci=1
  fi
  if [ "$ci" = 1 ]; then
    # CI (GitHub Actions on Linux) is the one place a secret comes from the environment: it is kept
    # like a ! name, and read_secret reads it from there.
    names="$names $keyring"
    secrets="$secrets $keyring"
  else
    # Anywhere else a secret in the environment is not read (it was already visible to make, to every
    # pre-start hook of the caller's shell and to the entry process): only its name goes on, for the warning.
    for name in $keyring; do
      [ -z "${!name+x}" ] || ignored="$ignored $name"
    done
  fi
  if [ "${_DRYDOCK_CLEAN-}" = "$$" ]; then
    PATH="$SYSTEM_PATH"
    # TMPDIR was checked before the exec; a re-executed script that a caller started by hand with the
    # marker did not pass that check, so it is made again.
    if [ -n "${TMPDIR+x}" ]; then
      case "$TMPDIR" in
        /*) tmpdir_ok "$TMPDIR" || die "TMPDIR $TMPDIR is not a directory you own outside the repository; a private directory is made in it" ;;
        *) die "TMPDIR is not an absolute path; a private directory is made in it" ;;
      esac
    fi
    # A crashing child must not leave a core file with the environment of this process, and every file
    # made from here on is private to the user.
    ulimit -c 0 2>/dev/null || true
    umask 077
    allowed=" PATH HOME TERM LANG LC_ALL TMPDIR GITHUB_ACTIONS _DRYDOCK_CLEAN _DRYDOCK_CI _DRYDOCK_IGNORED _DRYDOCK_CI_GO_DIRS PWD OLDPWD SHLVL _ $names "
    for var in $_drydock_initial_env; do
      case "$allowed" in *" $var "*) continue ;; esac
      die "the environment is not the clean one: $var is exported (internal error)"
    done
    # The go directories of the CI job's PATH are believed only in CI, and no child gets the variable.
    [ "$ci" != 1 ] || CI_GO_DIRS="${_DRYDOCK_CI_GO_DIRS-}"
    unset _DRYDOCK_CI_GO_DIRS
    # shellcheck disable=SC2086 # a list of names
    withhold_from_children $secrets
    private_home
    warn_ignored_secrets
    # Once per run, in the re-executed script: a Linux workstation with GITHUB_ACTIONS=true set reads from
    # the environment too, and the user should see it.
    [ "$ci" != 1 ] || [ -z "$keyring" ] || log "secrets come from the environment (CI)"
    set +f
    return 0
  fi
  local keep=("PATH=$SYSTEM_PATH" "LANG=C" "LC_ALL=C" "_DRYDOCK_CLEAN=$$")
  [ "$ci" != 1 ] || keep+=("_DRYDOCK_CI=$$" "GITHUB_ACTIONS=true" "_DRYDOCK_CI_GO_DIRS=$(ci_go_dirs)")
  [ -z "$ignored" ] || keep+=("_DRYDOCK_IGNORED=${ignored# }")
  [ -z "${TERM+x}" ] || keep+=("TERM=$TERM")
  case "${TMPDIR-}" in
    /*)
      tmpdir_ok "$TMPDIR" || die "TMPDIR $TMPDIR is not a directory you own outside the repository; a private directory is made in it"
      keep+=("TMPDIR=$TMPDIR")
      ;;
  esac
  for name in $names; do
    case "$name" in
      *[!A-Za-z0-9_]* | [0-9]* | "") die "clean_env: unexpected variable name '$name'" ;;
      *) [ -z "${!name+x}" ] || keep+=("$name=${!name}") ;;
    esac
  done
  exec /usr/bin/env -i "${keep[@]}" "$BASH" -p "$0" "$@"
}

# Where the secrets live. In CI (GITHUB_ACTIONS=true on Linux) clean_env kept the variable and
# read_secret reads it; everywhere else the OS keyring is the only source, and a secret exported in the
# environment is ignored, with a warning. read_secret is the one function that reads a secret, and it
# runs only here in the re-executed script, after the environment was cleaned: no hook of the
# caller's shell, no MAKEFLAGS or MAKEFILES, no LD_PRELOAD or BASH_ENV ever has a secret to read.
KEYRING_SERVICE=drydock
SECURITY_BIN="/usr/bin/security"
SECRET_TOOL_BIN="/usr/bin/secret-tool"
RUN_USER_DIR="/run/user"
# The terminal a person types a value or a confirmation on: read from it, never from standard input, so a
# pipe or a redirect of the caller cannot answer for them.
TTY_DEV="/dev/tty"

keyring_platform() {
  case "$OSTYPE" in
    darwin*) printf macos ;;
    linux*) printf linux ;;
    *) printf unsupported ;;
  esac
}

# secrets_from_env: succeeds when this run is the CI one. clean_env decided in its first run and left the
# marker (the pid); the marker alone is not believed: the platform must be Linux and the cleaned
# environment must say GITHUB_ACTIONS=true (clean_env keeps that one variable for CI), so a marker a
# caller forged on a Mac, or on Linux outside Actions, reads no secret from the environment.
secrets_from_env() {
  [ "${_DRYDOCK_CI-}" = "$$" ] && [ "$(keyring_platform)" = linux ] && [ "${GITHUB_ACTIONS-}" = true ]
}

# --- the bedrock profile on a workstation: credentials derived from the AWS sign-in -------------------------
#
# Off CI the AWS session credentials are not read from the environment or the keyring: `aws sts assume-role` into
# the invoke role of infra/aws/bedrock (docs/bedrock.md) makes them, from the AWS profile's own sign-in (SSO). They
# go from aws's stdout into a shell variable of put-aws-secret.sh and from there through the printf builtin and a
# pipe to kubectl: never an environment variable, an argument, a file or a log line.

# The directories aws is taken from, in order: Homebrew's (Apple silicon, then Intel and the pkg installer's link)
# and the system's. Never .bin and never the caller's PATH, so a planted aws never runs, as for go (GO_DIRS).
AWS_DIRS="/opt/homebrew/bin:/usr/local/bin:/usr/bin"

# The oldest aws CLI that reads an sso-session profile (aws configure sso); version 1 does not.
AWS_MIN_VERSION="2.9.0"

# The AWS profile used when AWS_PROFILE is not set: the one docs/aws-bootstrap.md creates.
AWS_DEFAULT_PROFILE="drydock"

# What needs the aws CLI, and the document that says how to set it up, for the messages of use_aws. A script
# with another purpose than the bedrock profile sets both before it calls use_aws.
AWS_PURPOSE="the bedrock profile"
AWS_GUIDE=""

# The invoke role's name is fixed by infra/aws/bedrock; the session name is ours. Both are part of the ARN the
# assume-role answer must carry (assume_invoke_role).
BEDROCK_INVOKE_ROLE="drydock-bedrock-invoke"
BEDROCK_SESSION_NAME="drydock-bedrock"
BEDROCK_SESSION_SECONDS=3600

# refuse_bedrock MESSAGE: a refusal that changes nothing: exit 2.
refuse_bedrock() {
  log "error: $*"
  exit 2
}

# aws_version_number TEXT: prints MAJOR MINOR PATCH of "aws-cli/2.15.30 Python/..." (or just "aws-cli/2.15.30").
aws_version_number() {
  [[ "$1" =~ ^aws-cli/([0-9]+)\.([0-9]+)\.([0-9]+) ]] || return 1
  printf '%s %s %s\n' "${BASH_REMATCH[1]}" "${BASH_REMATCH[2]}" "${BASH_REMATCH[3]}"
}

# use_aws: sets AWS to the first aws in AWS_DIRS whose `aws --version` is at least AWS_MIN_VERSION, or exits 2
# naming what is wrong. A candidate directory must be absolute and, once resolved with cd -P (so neither .. nor a
# link reaches into it), outside the repository; the file must be an executable of this user or root. Version
# check and assume-role both run with a clean environment (assume_invoke_role). Run after clean_env. The messages
# name AWS_PURPOSE and, when it is set, AWS_GUIDE.
AWS=""
use_aws() {
  local dir out version found rejected="" need
  local -a req got
  need="$(aws_version_number "aws-cli/$AWS_MIN_VERSION")"
  read -r -a req <<<"$need"
  AWS=""
  while IFS= read -r -d : dir; do
    case "$dir" in
      /*) dir="$(CDPATH="" cd -P -- "$dir" 2>/dev/null && pwd -P)" || continue ;;
      *) continue ;;
    esac
    case "$dir" in
      "$ROOT" | "$ROOT"/*) continue ;;
    esac
    { [ -f "$dir/aws" ] && [ -x "$dir/aws" ] && owned_by_user_or_root "$dir/aws"; } || continue
    out="$(env -i "PATH=$SYSTEM_PATH" "HOME=$SCRATCH_HOME" LANG=C LC_ALL=C AWS_CONFIG_FILE=/dev/null \
      AWS_SHARED_CREDENTIALS_FILE=/dev/null AWS_PAGER= "$dir/aws" --version 2>&1 </dev/null)" || out=""
    version="${out%% *}"
    if found="$(aws_version_number "$version")"; then
      read -r -a got <<<"$found"
      if [ "${got[0]}" -gt "${req[0]}" ] ||
        { [ "${got[0]}" -eq "${req[0]}" ] && { [ "${got[1]}" -gt "${req[1]}" ] ||
          { [ "${got[1]}" -eq "${req[1]}" ] && [ "${got[2]}" -ge "${req[2]}" ]; }; }; }; then
        AWS="$dir/aws"
        return 0
      fi
    fi
    rejected="$rejected $dir/aws (${version:-no version})"
  done <<<"$AWS_DIRS:"
  [ -z "$rejected" ] || refuse_bedrock "$AWS_PURPOSE needs the AWS CLI version $AWS_MIN_VERSION or newer, and no aws in $AWS_DIRS is that new:$rejected; upgrade it (brew upgrade awscli)${AWS_GUIDE:+; see $AWS_GUIDE}"
  refuse_bedrock "$AWS_PURPOSE needs the AWS CLI (version $AWS_MIN_VERSION or newer) in $AWS_DIRS, and none is there; install it (brew install awscli), then sign in: aws sso login --profile ${AWS_PROFILE:-$AWS_DEFAULT_PROFILE}${AWS_GUIDE:+; see $AWS_GUIDE}"
}

# aws_profile_name: sets AWS_PROFILE_NAME to AWS_PROFILE, else the default profile; refuses a name that is
# not plain, since it is an argument of aws.
AWS_PROFILE_NAME=""
aws_profile_name() {
  AWS_PROFILE_NAME="${AWS_PROFILE:-$AWS_DEFAULT_PROFILE}"
  [[ "$AWS_PROFILE_NAME" =~ ^[A-Za-z0-9_.-]{1,64}$ ]] ||
    refuse_bedrock "AWS_PROFILE is not a plain profile name (letters, digits, . _ - only, at most 64); it names the AWS profile you signed in with (docs/aws-bootstrap.md)"
}

# bedrock_account: sets INVOKE_ROLE_ARN and INVOKE_SESSION_ARN, the role to assume and the assumed-role ARN its
# answer must carry, from aws_account_id in the private tfvars of docs/aws-bootstrap.md
# (<your home directory>/.config/drydock/aws.tfvars, the home of the password database). The account never
# enters the repository: it is read from there at run time. The directory and the file must be yours, not links,
# not writable by others, and outside the repository, as aws.sh requires; the file is read as data, one
# anchored `aws_account_id = "123456789012"` line, exactly once.
INVOKE_ROLE_ARN=""
INVOKE_SESSION_ARN=""
bedrock_account() {
  local dir="$REAL_HOME/.config/drydock" file problem physical line account="" count=0
  local re='^[[:space:]]*aws_account_id[[:space:]]*=[[:space:]]*"([0-9]{12})"[[:space:]]*(#.*|//.*)?$'
  file="$dir/aws.tfvars"
  [ -f "$file" ] || refuse_bedrock "$file is missing: it holds aws_account_id, which names the invoke role to assume; create it as described in docs/aws-bootstrap.md"
  for physical in "$dir" "$file"; do
    if problem="$(private_path_problem "$physical")"; then
      refuse_bedrock "$physical $problem; the private directory and the files read from it must be yours, not links, not writable by others"
    fi
  done
  physical="$(CDPATH="" cd -P -- "$dir" 2>/dev/null && pwd -P)" || refuse_bedrock "cannot resolve $dir"
  tmpdir_ok "$physical" || refuse_bedrock "$dir is not a directory you own outside the repository; the account ID must stay outside it"
  while IFS= read -r line || [ -n "$line" ]; do
    if [[ "$line" =~ $re ]]; then
      account="${BASH_REMATCH[1]}"
      count=$((count + 1))
    fi
  done <"$file"
  [ "$count" -eq 1 ] || refuse_bedrock "$file must hold exactly one line aws_account_id = \"<12 digits>\" (found $count); see docs/aws-bootstrap.md"
  INVOKE_ROLE_ARN="arn:aws:iam::$account:role/$BEDROCK_INVOKE_ROLE"
  INVOKE_SESSION_ARN="arn:aws:sts::$account:assumed-role/$BEDROCK_INVOKE_ROLE/$BEDROCK_SESSION_NAME"
}

# eks_tfvars: sets EKS_ACCOUNT, EKS_REGION and EKS_CLUSTER from aws_account_id, region and cluster_name in the
# private tfvars of the EKS module (<your home directory>/.config/drydock/eks.tfvars, docs/eks.md), with the checks
# of bedrock_account on the directory and the file. The file is read as data: the account and the region exactly
# once, the cluster name at most once (default eks-drydock), each a quoted value of the form infra/aws/eks accepts.
# Every line that assigns one of the three counts, so a cluster name that is not of that form is refused and never
# replaced by the default. A block comment, a heredoc, an object or a byte order mark can hide such a line from this
# reader or show it one that tofu does not read as that variable, so a file with any of them is refused; no value the
# module accepts holds their opening marks. No message prints a value.
EKS_ACCOUNT=""
EKS_REGION=""
EKS_CLUSTER=""
eks_tfvars() {
  local dir="$REAL_HOME/.config/drydock" file problem physical line key value
  local account="" region="" cluster="" accounts=0 regions=0 clusters=0
  local assigns='^[[:space:]]*(aws_account_id|region|cluster_name)[[:space:]]*=(.*)$'
  local quoted='^[[:space:]]*"([^"]*)"[[:space:]]*(#.*|//.*)?$'
  local account_re='^[0-9]{12}$' region_re='^[a-z]{2}(-[a-z]+)+-[0-9]$' cluster_re='^[a-z][a-z0-9-]{2,24}$'
  file="$dir/eks.tfvars"
  [ -f "$file" ] || refuse_bedrock "$file is missing: it holds aws_account_id, region and cluster_name of the cluster; see docs/eks.md"
  for physical in "$dir" "$file"; do
    if problem="$(private_path_problem "$physical")"; then
      refuse_bedrock "$physical $problem; the private directory and the files read from it must be yours, not links, not writable by others (docs/eks.md)"
    fi
  done
  physical="$(CDPATH="" cd -P -- "$dir" 2>/dev/null && pwd -P)" || refuse_bedrock "cannot resolve $dir; see docs/eks.md"
  tmpdir_ok "$physical" || refuse_bedrock "$dir is not a directory you own outside the repository; the account ID must stay outside it (docs/eks.md)"
  while IFS= read -r line || [ -n "$line" ]; do
    case "$line" in
      *'/*'* | *'<<'* | *'{'* | $'\357\273\277'*)
        refuse_bedrock "$file holds a /* comment, a << string, a { or a byte order mark, which this script does not read; write comments with # and values in quotes (docs/eks.md)"
        ;;
    esac
    [[ "$line" =~ $assigns ]] || continue
    key="${BASH_REMATCH[1]}"
    value=""
    if [[ "${BASH_REMATCH[2]}" =~ $quoted ]]; then value="${BASH_REMATCH[1]}"; fi
    case "$key" in
      aws_account_id) account="$value" accounts=$((accounts + 1)) ;;
      region) region="$value" regions=$((regions + 1)) ;;
      cluster_name) cluster="$value" clusters=$((clusters + 1)) ;;
    esac
  done <"$file"
  [ "$clusters" -ne 0 ] || cluster=eks-drydock
  { [ "$accounts" -eq 1 ] && [[ "$account" =~ $account_re ]]; } ||
    refuse_bedrock "$file must hold exactly one line aws_account_id = \"<12 digits>\"; see docs/eks.md"
  { [ "$regions" -eq 1 ] && [[ "$region" =~ $region_re ]]; } ||
    refuse_bedrock "$file must hold exactly one line region = \"<a region>\"; see docs/eks.md"
  { [ "$clusters" -le 1 ] && [[ "$cluster" =~ $cluster_re ]]; } ||
    refuse_bedrock "$file must hold at most one line cluster_name = \"<3 to 25 lowercase letters, digits and hyphens, a letter first>\"; see docs/eks.md"
  case "$cluster" in
    drydock | drydock-*)
      refuse_bedrock "$file: cluster_name must not be drydock or start with drydock-, because the Bedrock provisioner policy covers every role named drydock-*; see docs/eks.md"
      ;;
  esac
  EKS_ACCOUNT="$account"
  EKS_REGION="$region"
  EKS_CLUSTER="$cluster"
}

# refuse_aws_alias COMMAND: refuses when the AWS CLI's alias file redefines COMMAND. An alias replaces the built-in
# command, so whatever it runs would answer in its place: for sts it could print the ARN we compare, for eks it would
# make the token. The CLI has no switch that turns aliases off. A line that sets the key COMMAND, or the section
# header [command COMMAND], is refused. The CLI reads the file with Python's configparser, which also ends a line at
# a lone carriage return and skips blanks that are not ASCII; [^!-~] is every byte that is not a printable character
# (LC_ALL=C). Only the line number is printed.
refuse_aws_alias() {
  local cmd="$1" file="$REAL_HOME/.aws/cli/alias" cr=$'\r' line="" rc=0
  [ -e "$file" ] || return 0
  line="$(grep -Ein -e "(^|$cr)[^!-~]*(${cmd}[^!-~]*[=:]|\\[command[^!-~]+${cmd}[^!-~]*\\])" "$file" 2>/dev/null)" || rc=$?
  case "$rc" in
    1) return 0 ;;
    0) refuse_bedrock "$file, line ${line%%:*}, may replace the AWS CLI's $cmd command, which drydock needs as it is; remove or rename that alias" ;;
    *) refuse_bedrock "cannot read $file, which may redefine the AWS CLI's $cmd command" ;;
  esac
}

# refuse_sts_alias: the refusal for sts, which assume_invoke_role runs.
refuse_sts_alias() {
  refuse_aws_alias sts
}

# bedrock_workstation_preflight: everything the workstation path can refuse without a network call: aws, its
# aliases, the profile name and the account. profile.sh runs it before it reads the cluster, so a missing aws
# changes nothing.
bedrock_workstation_preflight() {
  use_aws
  refuse_sts_alias
  aws_profile_name
  bedrock_account
}

# aws_signin_lapsed TEXT: succeeds when TEXT, an error of aws or of a tool that ran it, says that the AWS sign-in
# is missing or no longer usable. aws's messages for a profile that was never signed in to, or whose session ran
# out or was ended by a password change, name the SSO token, the SSO session, the missing credentials or, for a
# session of `aws login`, the command that renews it; they hold no credential. Not just "sso": an access-denied
# message names the AWSReservedSSO role that was refused.
aws_signin_lapsed() {
  case "$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')" in
    *"sso token"* | *"sso session"* | *"token from sso"* | *"aws sso login"* | *"please reauthenticate"*"'aws login'"* | *"token has expired"* | *"unable to locate credentials"* | *expiredtoken* | *"token included in the request is expired"*) return 0 ;;
  esac
  return 1
}

# jq_cred ARGS...: the verified jq of the caller (JQ), on stdin only, with its own errors silenced: a parse error
# of jq can quote the text it could not parse.
jq_cred() {
  "$JQ" "$@" 2>/dev/null
}

# assume_invoke_role: runs `aws sts assume-role` into INVOKE_ROLE_ARN and sets the shell variables cred_access_key,
# cred_secret_key, cred_session_token and cred_expiry (never exported). Needs use_aws, aws_profile_name,
# bedrock_account and JQ (the verified jq). aws runs under env -i with the user's own HOME (the profile's config
# and its SSO cache are under it, as for tofu in aws.sh), the system PATH, no credentials file and no pager;
# nothing else of the caller's environment reaches it. The answer is held in a shell variable and handed to jq by
# the printf builtin and a pipe. Every refusal comes before the caller's first write: not signed in, aws failing,
# an answer that is not JSON, one whose AssumedRoleUser.Arn is not exactly the expected ARN (another role,
# session name or account), and one with an empty or missing credential.
cred_access_key=""
cred_secret_key=""
cred_session_token=""
cred_expiry=""
assume_invoke_role() {
  local resp="" rc=0 err="" out got line errfile="$SCRATCH_HOME/aws-stderr"
  # PATH is aws's own directory, then the system's: a profile whose credential_process runs `aws configure
  # export-credentials` (the MFA path of docs/aws-bootstrap.md) finds the same aws, and nothing else is added.
  # A profile with cli_history = enabled would have the CLI write this answer, credentials included, to
  # ~/.aws/cli/history/history.db. The history file named here is a directory, which SQLite refuses to open, so
  # no history is written: a new CLI warns and goes on, an older one stops before it calls AWS. Not /dev/null: the CLI
  # sets the mode of the file it opens to 0600, which as root would change the device.
  local -a aenv=("PATH=${AWS%/*}:$SYSTEM_PATH" "HOME=$REAL_HOME" LANG=C LC_ALL=C AWS_SHARED_CREDENTIALS_FILE=/dev/null AWS_PAGER=
    AWS_CLI_AUTO_PROMPT=off "AWS_CLI_HISTORY_FILE=$SCRATCH_HOME")
  [ -z "${TMPDIR-}" ] || aenv+=("TMPDIR=$TMPDIR")
  resp="$(env -i "${aenv[@]}" "$AWS" sts assume-role --role-arn "$INVOKE_ROLE_ARN" --role-session-name "$BEDROCK_SESSION_NAME" \
    --duration-seconds "$BEDROCK_SESSION_SECONDS" --profile "$AWS_PROFILE_NAME" --output json --no-cli-pager \
    --cli-connect-timeout 20 --cli-read-timeout 60 </dev/null 2>"$errfile")" || rc=$?
  if [ "$rc" -ne 0 ]; then
    resp=""
    err="$(<"$errfile")"
    if aws_signin_lapsed "$err"; then
      log "error: your AWS sign-in is missing or has expired: sign in again (aws sso login or aws login, with --profile $AWS_PROFILE_NAME), or for a profile that signs in with MFA use the command in step 5 of docs/aws-bootstrap.md, then run this again; nothing changed"
    else
      log "error: aws sts assume-role into the invoke role failed (exit $rc); nothing changed"
    fi
    printf '%s\n' "$err" | head -n 4 | while IFS= read -r line; do log "aws: $line"; done
    exit 2
  fi
  # What jq prints is compared, not its exit status: jq 1.6 exits 0 for -e on an empty input.
  out="$(printf '%s' "$resp" | jq_cred -r 'if type == "object" and (.AssumedRoleUser | type) == "object" and (.Credentials | type) == "object" then "ok" else "no" end')" || out=""
  [ "$out" = ok ] ||
    refuse_bedrock "the answer of aws sts assume-role is not the JSON object the AWS CLI prints (no AssumedRoleUser or no Credentials); nothing changed"
  # shellcheck disable=SC2016 # $arn is a jq variable
  out="$(printf '%s' "$resp" | jq_cred -r --arg arn "$INVOKE_SESSION_ARN" '(.AssumedRoleUser.Arn == $arn) | tostring')" || out=""
  [ "$out" = true ] || {
    got="$(printf '%s' "$resp" | jq_cred -r '.AssumedRoleUser.Arn | tostring' | tr -d '\n' | head -c 200 | tr -c 'A-Za-z0-9:/_=,.@+-' '?')" || got=""
    refuse_bedrock "aws assumed ${got:-an unknown role}, not $INVOKE_SESSION_ARN: profile $AWS_PROFILE_NAME may be signed in to another account, or the invoke role is not the one aws.tfvars names; nothing changed"
  }
  cred_access_key="$(printf '%s' "$resp" | jq_cred -r '.Credentials.AccessKeyId | select(type == "string" and length > 0)')" || cred_access_key=""
  cred_secret_key="$(printf '%s' "$resp" | jq_cred -r '.Credentials.SecretAccessKey | select(type == "string" and length > 0)')" || cred_secret_key=""
  cred_session_token="$(printf '%s' "$resp" | jq_cred -r '.Credentials.SessionToken | select(type == "string" and length > 0)')" || cred_session_token=""
  cred_expiry="$(printf '%s' "$resp" | jq_cred -r '.Credentials.Expiration // "" | tostring')" || cred_expiry=""
  resp=""
  if [ -z "$cred_access_key" ] || [ -z "$cred_secret_key" ] || [ -z "$cred_session_token" ]; then
    cred_access_key="" cred_secret_key="" cred_session_token="" cred_expiry=""
    refuse_bedrock "aws sts assume-role answered with an empty or missing AccessKeyId, SecretAccessKey or SessionToken; nothing changed"
  fi
}

# keyring_name NAME: succeeds for the two secrets the keyring holds, ANTHROPIC_API_KEY and OPENROUTER_API_KEY.
keyring_name() {
  [ "${1-}" = ANTHROPIC_API_KEY ] || [ "${1-}" = OPENROUTER_API_KEY ]
}

# store_command NAME: the commands that store a secret in this platform's keyring.
store_command() {
  case "$(keyring_platform)" in
    macos) printf 'hack/secret.sh set %s   (that stores it in your login keychain with security add-generic-password -s %s -a %s -T "", so that every read asks you: click Allow, never Always Allow)' "$1" "$KEYRING_SERVICE" "$1" ;;
    linux) printf 'hack/secret.sh set %s   (that runs: secret-tool store --label=%s-%s service %s account %s)' "$1" "$KEYRING_SERVICE" "$1" "$KEYRING_SERVICE" "$1" ;;
    *) printf 'no supported keyring on this platform (macOS Keychain and Linux Secret Service only)' ;;
  esac
}

# warn_ignored_secrets: names (never values) of the secrets the caller exported and this run ignores.
warn_ignored_secrets() {
  local name
  for name in ${_DRYDOCK_IGNORED-}; do
    case "$name" in *[!A-Za-z0-9_]*) continue ;; esac
    if keyring_name "$name"; then
      log "warning: $name is set in your environment and is ignored: unset it and store it in the keyring: $(store_command "$name")"
    else
      log "warning: $name is set in your environment and is ignored: it is read from the environment only in CI"
    fi
  done
  unset _DRYDOCK_IGNORED
}

# keychain_problem: prints what is wrong with the login keychain file and succeeds, or fails when it is
# fine. The file is named on every security call (never the search list or the default keychain, both
# preferences anything running as the user can change), so it must be a regular file of this user that
# no one else can write, not a link.
keychain_problem() {
  local kc="$REAL_HOME/Library/Keychains/login.keychain-db" problem
  if [ ! -e "$kc" ] && [ ! -L "$kc" ]; then
    printf 'does not exist'
    return 0
  fi
  if problem="$(private_path_problem "$kc")"; then
    printf '%s' "$problem"
    return 0
  fi
  if [ ! -f "$kc" ]; then
    printf 'is not a regular file'
    return 0
  fi
  case "$kc" in *[\"]*)
    printf 'has a quote or a backslash in its path'
    return 0
    ;;
  esac
  return 1
}

# use_login_keychain: sets KEYCHAIN to the login keychain file, or dies saying what is wrong with it.
KEYCHAIN=""
use_login_keychain() {
  local problem
  if problem="$(keychain_problem)"; then
    die "the login keychain $REAL_HOME/Library/Keychains/login.keychain-db $problem; refusing to use it for the drydock keyring"
  fi
  KEYCHAIN="$REAL_HOME/Library/Keychains/login.keychain-db"
}

# secret_present NAME: succeeds when the keyring holds NAME, without reading its value (the macOS
# keychain item asks the user on every read, so a check must not be one).
secret_present() {
  local name="${1:?secret_present NAME}" bus
  if secrets_from_env; then
    [ -n "${!name-}" ]
    return
  fi
  case "$(keyring_platform)" in
    macos)
      ! keychain_problem >/dev/null || return 1
      /usr/bin/env -i HOME="$REAL_HOME" "$SECURITY_BIN" find-generic-password -s "$KEYRING_SERVICE" -a "$name" "$REAL_HOME/Library/Keychains/login.keychain-db" >/dev/null 2>&1
      ;;
    linux)
      bus="$RUN_USER_DIR/$UID/bus"
      { [ -S "$bus" ] && [ -O "$bus" ]; } || return 1
      /usr/bin/env -i HOME="$REAL_HOME" DBUS_SESSION_BUS_ADDRESS="unix:path=$bus" "$SECRET_TOOL_BIN" lookup service "$KEYRING_SERVICE" account "$name" >/dev/null 2>&1
      ;;
    *) return 1 ;;
  esac
}

# read_secret NAME: prints the secret NAME; fails (printing nothing) when there is none.
# macOS: /usr/bin/security find-generic-password -s drydock -a NAME -w <login keychain file>, run with the
# user's real HOME and nothing else in its environment, and naming the keychain file itself: the search
# list and the default keychain are preferences, which anything running as the user can change. The item
# has no trusted application (hack/secret.sh set stores it with -T ""), so each read shows a keychain
# prompt that the user must answer with Allow. Linux: /usr/bin/secret-tool lookup, with the session bus at
# the fixed path /run/user/<uid>/bus (a socket this user owns), never taken from the environment.
read_secret() {
  local name="${1:?read_secret NAME}" value bus
  if secrets_from_env; then
    value="${!name-}"
  else
    case "$(keyring_platform)" in
      macos)
        ! keychain_problem >/dev/null || return 1
        value="$(/usr/bin/env -i HOME="$REAL_HOME" "$SECURITY_BIN" find-generic-password -s "$KEYRING_SERVICE" -a "$name" -w "$REAL_HOME/Library/Keychains/login.keychain-db" 2>/dev/null)" || return 1
        ;;
      linux)
        bus="$RUN_USER_DIR/$UID/bus"
        { [ -S "$bus" ] && [ -O "$bus" ]; } || return 1
        value="$(/usr/bin/env -i HOME="$REAL_HOME" DBUS_SESSION_BUS_ADDRESS="unix:path=$bus" "$SECRET_TOOL_BIN" lookup service "$KEYRING_SERVICE" account "$name" 2>/dev/null)" || return 1
        ;;
      *) return 1 ;;
    esac
  fi
  [ -n "$value" ] || return 1
  printf '%s' "$value"
}

# with_secrets "NAME ..." CMD ARGS...: runs CMD, a script of ours that reads its secrets itself with
# read_secret. From the keyring there is nothing to hand over. In CI the one consumer gets the variables
# the caller's environment held (and GITHUB_ACTIONS=true, which makes it read them), set by the export
# builtin in a subshell so no argv holds a value.
with_secrets() {
  local names="${1-}" name
  shift
  (
    if secrets_from_env; then
      export GITHUB_ACTIONS=true
      for name in $names; do
        export "$name=${!name-}"
      done
    fi
    exec "$@"
  )
}

# require_secret NAME: exits 2 with the store command unless the keyring holds NAME (a presence check:
# it never reads the value, so it never makes the keychain ask).
require_secret() {
  local name="${1:?require_secret NAME}"
  if ! secrets_from_env && [ "$(keyring_platform)" = macos ]; then
    use_login_keychain
  fi
  if secret_present "$name"; then
    return 0
  fi
  if secrets_from_env; then
    log "error: $name is required (unset or empty)"
  else
    log "error: $name is not in the keyring (service $KEYRING_SERVICE): store it with: $(store_command "$name")"
  fi
  exit 2
}

# tmpdir_ok DIR: DIR is a directory the user owns and neither the repository nor inside it (a private
# directory made there would sit where git, helm or a docker build pick files up). Builtins only.
tmpdir_ok() {
  local dir="$1" up
  [ -d "$dir" ] && [ -O "$dir" ] || return 1
  up="$dir"
  while :; do
    [ ! "$up" -ef "$ROOT" ] || return 1
    case "$up" in "" | / | .) break ;; esac
    up="${up%/*}"
  done
  return 0
}

# Prints the home directory of the current user from the password database (not from $HOME), or fails.
# It runs no program: with HOME unset, bash's own ~ expansion asks the password database (getpwuid), so
# it is safe to call before the secrets are withheld.
passwd_home() {
  local home
  home="$(unset HOME && printf '%s' ~)" || return 1
  case "$home" in
    /*) printf '%s\n' "$home" ;;
    *) return 1 ;;
  esac
}

# The private directory this library made for the script (the scratch home, which holds the generated
# kubeconfig and the docker configuration) and removes on exit (remove_private_dirs).
SCRATCH_HOME=""
PRIVATE_PARENT=""
REAL_HOME=""
CALLER_HOME=""

# private_home: run by clean_env once the script holds no exported secret. Keeps the user's own home
# directory in REAL_HOME and the caller's HOME (only when the script listed HOME) in CALLER_HOME, both
# shell variables that no child receives, and gives every child a fresh empty 0700 home directory
# instead. XDG_* and CURL_HOME are unset: the private directory (values file, tfvars) is fixed at
# REAL_HOME/.config/drydock and no variable moves it. git reads no
# global or system configuration, kubectl no kuberc and the macOS git shim no cache file of the user's
# (xcrun_nocache). The exit trap is set before the directory is made, so an interrupt that arrives
# later removes it (the instant between mktemp returning and the assignment is the one that is not
# covered).
private_home() {
  trap remove_private_dirs EXIT
  [ -z "${HOME+x}" ] || CALLER_HOME="$HOME"
  unset HOME
  REAL_HOME="$(passwd_home)" || die "cannot find this user's home directory in the password database"
  make_private_parent
  sweep_stale_dirs
  unset XDG_CONFIG_HOME XDG_DATA_HOME XDG_CACHE_HOME CURL_HOME
  SCRATCH_HOME="$(umask 077 && mktemp -d "$PRIVATE_PARENT/drydock-home.XXXXXX")" ||
    die "cannot create a private home directory"
  HOME="$SCRATCH_HOME"
  export HOME
  GIT_CONFIG_NOSYSTEM=1
  GIT_CONFIG_GLOBAL=/dev/null
  KUBERC=off
  xcrun_nocache=1
  export GIT_CONFIG_NOSYSTEM GIT_CONFIG_GLOBAL KUBERC xcrun_nocache
  private_dir_ok "$SCRATCH_HOME" || die "$SCRATCH_HOME is not a directory of mode 700 that you own"
  private_dir_ok "$PRIVATE_PARENT" || die "$PRIVATE_PARENT is not a directory of mode 700 that you own"
}

# sweep_stale_dirs: removes the scratch homes an earlier run of a script left in TMPDIR (a SIGKILL runs no
# trap): directories of this user whose name starts with drydock-home., older than an hour, not links.
# Directories of other users, other names and younger ones are left alone.
sweep_stale_dirs() {
  find -P "$PRIVATE_PARENT" -maxdepth 1 -type d -name 'drydock-home.*' -user "$UID" -mmin +60 -exec rm -rf -- {} + 2>/dev/null || true
}

# make_private_parent: the one directory <TMPDIR>/dd.<uid> every private directory of this library is made
# in, so the sweep reads that and not TMPDIR (which can hold a million entries). It must be a real directory
# of this user, never a link.
make_private_parent() {
  PRIVATE_PARENT="${TMPDIR:-/tmp}/dd.$UID"
  [ -d "$PRIVATE_PARENT" ] || (umask 077 && mkdir "$PRIVATE_PARENT") 2>/dev/null || true
  { [ -d "$PRIVATE_PARENT" ] && [ ! -L "$PRIVATE_PARENT" ] && [ -O "$PRIVATE_PARENT" ]; } ||
    die "$PRIVATE_PARENT is not a directory of yours (it must not be a link)"
}

# private_path_problem PATH: succeeds and prints why when PATH may not be read as the user's own private
# input: it is a symbolic link, is not owned by the user, or is writable by its group or by others.
# Fails, printing nothing, when it is fine.
private_path_problem() {
  local mode links uid rest
  if [ -L "$1" ]; then
    printf 'is a symbolic link'
    return 0
  fi
  read -r mode links uid rest < <(ls -ldn -- "$1") || {
    printf 'cannot be listed'
    return 0
  }
  if [ "$uid" != "$UID" ]; then
    printf 'is not owned by you'
    return 0
  fi
  if [ "${mode:5:1}" = w ] || [ "${mode:8:1}" = w ]; then
    printf 'is writable by its group or by others'
    return 0
  fi
  return 1
}

# private_dir_ok DIR: owned by the user and mode 700 (drwx------, whatever follows it).
private_dir_ok() {
  local mode rest
  [ -O "$1" ] || return 1
  read -r mode rest < <(ls -ldn -- "$1") || return 1
  case "$mode" in drwx------*) return 0 ;; esac
  return 1
}

# owned_by_user_or_root PATH: the file, following links, belongs to this user or to root.
owned_by_user_or_root() {
  local mode links uid rest
  read -r mode links uid rest < <(ls -ldnL -- "$1") || return 1
  [ "$uid" = 0 ] || [ "$uid" = "$UID" ]
}

# Removes the private directory this library made. A script with its own EXIT trap calls it there.
remove_private_dirs() {
  [ -z "$SCRATCH_HOME" ] || rm -rf "$SCRATCH_HOME"
  SCRATCH_HOME=""
}

# Makes the variables NAMES shell variables that no child process receives: a secret goes to a tool
# on its stdin, never in its environment.
withhold_from_children() {
  local name
  for name in "$@"; do
    [ -n "$name" ] || continue
    # shellcheck disable=SC2163 # NAME holds the variable to change, as export -n wants
    [ -z "${!name+x}" ] || export -n "$name"
  done
}

# Like use_system_path, plus the directories docker lives in.
use_docker_path() {
  PATH="$SYSTEM_PATH:$DOCKER_DIRS"
  export PATH
}

DOCKER_HOST_READY=""

# The Docker sockets use_docker_host accepts, in order, one per line: Docker Desktop's (built from the
# password database home, not the scratch one), then the system's (Linux, and the root-owned link
# Docker Desktop makes on macOS). No other runtime is supported and no variable passes a socket in.
docker_socket_candidates() {
  printf '%s\n' "$REAL_HOME/.docker/run/docker.sock" "/var/run/docker.sock"
}

# The directories docker_buildx looks for the buildx plugin in, in order: Docker Desktop's, then the
# system's.
docker_plugin_dirs() {
  printf '%s\n' /Applications/Docker.app/Contents/Resources/cli-plugins /usr/local/lib/docker/cli-plugins \
    /usr/libexec/docker/cli-plugins /usr/lib/docker/cli-plugins /opt/homebrew/lib/docker/cli-plugins
}

# use_docker_host: points the docker CLI (and kind, which runs it) at the daemon, from the fixed list in
# docker_socket_candidates, and refuses when none is a socket owned by this user or by root. docker's
# configuration directory is a scratch one inside the scratch home: the user's ~/.docker (contexts,
# config.json, credential helpers, plugins) is not read, so neither a DOCKER_HOST, a context nor a
# config.json can send docker somewhere else. The one thing taken from the installation is the buildx
# plugin (docker build --provenance needs it), linked by its fixed path from the first of
# docker_plugin_dirs that holds one owned by the user or root.
# _try_docker_host: configures DOCKER_HOST and DOCKER_CONFIG from the fixed socket list; returns 1
# without dying when no supported Docker socket is available.
_try_docker_host() {
  local sock dir plugin
  [ -z "$DOCKER_HOST_READY" ] || return 0
  while IFS= read -r sock; do
    { [ -S "$sock" ] && owned_by_user_or_root "$sock"; } || continue
    DOCKER_HOST="unix://$sock"
    DOCKER_CONFIG="$SCRATCH_HOME/docker"
    mkdir -p "$DOCKER_CONFIG/cli-plugins"
    while IFS= read -r dir; do
      plugin="$dir/docker-buildx"
      { [ -f "$plugin" ] && [ -x "$plugin" ] && owned_by_user_or_root "$plugin"; } || continue
      ln -sf "$plugin" "$DOCKER_CONFIG/cli-plugins/docker-buildx"
      break
    done < <(docker_plugin_dirs)
    export DOCKER_HOST DOCKER_CONFIG
    DOCKER_HOST_READY=1
    return 0
  done < <(docker_socket_candidates)
  return 1
}

use_docker_host() {
  _try_docker_host ||
    die "no supported Docker socket: only Docker Desktop's $REAL_HOME/.docker/run/docker.sock and /var/run/docker.sock, owned by you or root, are used (colima, OrbStack, Rancher Desktop, rootless Docker and podman are not supported); start Docker Desktop"
}

# use_docker_buildx: dies unless use_docker_host linked a buildx plugin (docker build needs it).
use_docker_buildx() {
  [ -x "$DOCKER_CONFIG/cli-plugins/docker-buildx" ] ||
    die "the docker buildx plugin was not found in $(docker_plugin_dirs | tr '\n' ' ')(owned by you or root); install Docker Desktop or the docker-buildx package"
}

# trusted_tool NAME: prints the absolute path of .bin/NAME when its sha256 is the one install/binaries.sha256
# tracks for this platform, and dies otherwise. .bin is ignored by git, so anything can be put there;
# a tool that receives a secret on stdin or in its environment must be the binary make tools verified.
trusted_tool() {
  local name="${1:?trusted_tool NAME}" bin want got plat
  # The lookups below (uname, awk, the hash tool) must not find anything in .bin either.
  local PATH="$SYSTEM_PATH"
  bin="$ROOT/.bin/$name"
  plat="$(platform)"
  want="$(awk -v key="$plat/$name" '$2 == key { print $1 }' "$ROOT/install/binaries.sha256")"
  [ -n "$want" ] || die "install/binaries.sha256 has no hash for $plat/$name; run make tools"
  [ -f "$bin" ] && [ ! -L "$bin" ] && [ -x "$bin" ] || die "$name is missing from .bin or is not a plain executable file; run make tools"
  got="$(sha256_of "$bin")"
  [ "$got" = "$want" ] || die "$name in .bin is not the verified binary (sha256 differs from install/binaries.sha256); run make tools"
  printf '%s\n' "$bin"
}

# git for reading the repository: no attributes file, hooks or filesystem monitor from configuration.
git_plain() {
  git -c core.attributesFile=/dev/null -c core.hooksPath=/dev/null -c core.fsmonitor=false -C "$ROOT" --work-tree="$ROOT" "$@"
}

# check_chart_files: exits when charts/drydock holds a file git does not track, ignored or not (a
# templates/x.private.yaml that .gitignore hides would be rendered and applied all the same). Tracked
# files that were modified are allowed: git status shows them. git runs with no attributes file, hook
# or filesystem monitor from configuration, ls-files runs no filter, and --work-tree outranks a
# core.worktree in .git/config that would point the check at an empty directory. charts and charts/drydock
# must not be links: helm follows one, and git lists nothing below it.
check_chart_files() {
  local extra dir
  for dir in charts charts/drydock; do
    [ ! -L "$ROOT/$dir" ] || die "$dir is a link; helm would follow it and render files git does not track. Replace it with a directory."
  done
  command -v git >/dev/null 2>&1 || die "git not found; it is needed to check that charts/drydock holds only tracked files"
  extra="$(git -c core.attributesFile=/dev/null -c core.excludesFile=/dev/null -c core.hooksPath=/dev/null -c core.fsmonitor=false \
    -C "$ROOT" --work-tree="$ROOT" ls-files -o -z -- charts/drydock | tr '\0' '\n')" ||
    die "git cannot list the files of charts/drydock; is $ROOT a git work tree?"
  [ -z "$extra" ] || die "charts/drydock holds files git does not track (untracked or ignored); helm would render them. Remove them or commit them:
$(printf '%s\n' "$extra" | head -n 20)"
}

# check_image_sources WHAT PATH...: exits when a PATH, the build context of the image of WHAT, holds a file git
# does not track, ignored or not: such a file could get into the image. git runs as in check_chart_files.
check_image_sources() {
  local extra what="$1"
  shift
  command -v git >/dev/null 2>&1 || die "git not found; it is needed to check that the $what builds from tracked files only"
  extra="$(git -c core.attributesFile=/dev/null -c core.excludesFile=/dev/null -c core.hooksPath=/dev/null -c core.fsmonitor=false \
    -C "$ROOT" --work-tree="$ROOT" ls-files -o -z -- "$@" | tr '\0' '\n')" ||
    die "git cannot list the files the $what builds from; is $ROOT a git work tree?"
  [ -z "$extra" ] || die "the $what's sources hold files git does not track (untracked or ignored); docker would build them into it. Remove them or commit them:
$(printf '%s\n' "$extra" | head -n 20)"
}

# check_filter_files: the orchestration filter image's build context
# (images/orchestration-filter/Dockerfile.dockerignore). The filter checks every bearer token.
check_filter_files() {
  check_image_sources "orchestration filter" go.mod go.sum cmd/orchestration-filter internal/orchestration
}

# check_snapshot_files: the snapshot store image's build context (images/snapshot-store/Dockerfile.dockerignore).
# The store holds the users' source.
check_snapshot_files() {
  check_image_sources "snapshot store" go.mod go.sum cmd/snapshot-store internal/snapshotstore
}

# The sandbox's DNS relay forwards only the names in the egress policy, which lists the store by its short
# name, and cluster DNS answers only the full one. CoreDNS needs this line to join them.
SNAPSHOT_DNS_NAME=drydock-snapshots.kagent.svc
SNAPSHOT_DNS_LINE="rewrite name exact $SNAPSHOT_DNS_NAME $SNAPSHOT_DNS_NAME.cluster.local"
# The most that is read of the ConfigMap, which is data from the cluster.
COREDNS_MAX_BYTES=65536

# read_snapshot_dns OUT: reads ConfigMap kube-system/coredns with KUBECTL and judges its Corefile with JQ.
# Writes {"state": S, "object": O} to OUT. S is present; insert (O is the ConfigMap, its resourceVersion kept,
# with SNAPSHOT_DNS_LINE after the ready line of the .:53 block); or why the line cannot be added: other (some
# other line has the name), blocks, ready, reload, braces or corefile. Returns 1 when the ConfigMap cannot be
# read, 2 when it is larger than COREDNS_MAX_BYTES.
read_snapshot_dns() {
  local out="$1" raw="$SCRATCH_HOME/coredns.json" rc=0
  # shellcheck disable=SC2153 # KUBECTL and JQ are the caller's verified tools
  "$KUBECTL" -n kube-system get configmap coredns -o json 2>/dev/null | head -c "$((COREDNS_MAX_BYTES + 1))" >"$raw" || rc=$?
  [ "$(wc -c <"$raw")" -le "$COREDNS_MAX_BYTES" ] || return 2
  [ "$rc" -eq 0 ] && [ -s "$raw" ] || return 1
  # shellcheck disable=SC2016 # a jq program, not shell expansions
  "$JQ" -c --arg line "$SNAPSHOT_DNS_LINE" --arg name "$SNAPSHOT_DNS_NAME" '
    def words: sub("(^|[ \t])#.*$"; "") | [splits("[ \t]+") | select(. != "")];
    . as $cm | ($line | words) as $want | .data.Corefile as $corefile |
    if ($corefile | type) != "string" then {state: "corefile"} else
      ($corefile | split("\n")) as $lines |
      reduce range($lines | length) as $i (
        {depth: 0, main: false, blocks: 0, ready: [], reload: false, present: false, other: false, broken: false};
        ($lines[$i] | words) as $w |
        if .depth == 0 and $w == [".:53", "{"] then .main = true | .blocks += 1
        elif .main and .depth == 1 and $w == $want then .present = true
        else
          (if .main and .depth == 1 and $w == ["ready"] then .ready += [$i] else . end) |
          (if .main and .depth == 1 and $w[0] == "reload" then .reload = true else . end) |
          (if any($w[]; ascii_downcase | rtrimstr(".") == $name) then .other = true else . end)
        end |
        .depth += ([$w[] | select(. == "{")] | length) - ([$w[] | select(. == "}")] | length) |
        .broken = (.broken or .depth < 0) |
        if .depth == 0 then .main = false else . end
      ) |
      if .broken or .depth != 0 then {state: "braces"}
      elif .other then {state: "other"}
      elif .blocks != 1 then {state: "blocks"}
      elif .present then {state: "present"}
      elif (.ready | length) != 1 then {state: "ready"}
      elif .reload | not then {state: "reload"}
      else
        .ready[0] as $at | ($lines[$at] | capture("^(?<w>[ \t]*)").w) as $indent |
        {state: "insert",
         object: ($cm | .data.Corefile = ($lines[:$at + 1] + [$indent + $line] + $lines[$at + 1:] | join("\n")))}
      end
    end' "$raw" >"$out" 2>/dev/null || return 1
}

CLUSTER_NAME=drydock

# require_kind_platform: exits 2 unless DRYDOCK_PLATFORM is unset, empty, or kind.
require_kind_platform() {
  case "${DRYDOCK_PLATFORM:-kind}" in
    kind) return 0 ;;
    *)
      log "error: this command supports only DRYDOCK_PLATFORM=kind (got ${DRYDOCK_PLATFORM})"
      exit 2
      ;;
  esac
}

# _cluster_kubeconfig_kind MODE: writes a 4-field projected kubeconfig from the verified
# `kind get kubeconfig` into $SCRATCH_HOME/kube/config and exports KUBECONFIG.
# MODE=strict dies on any failure; MODE=soft returns 1 with a warning when .bin/kind is absent,
# Docker is unavailable, or the kind cluster does not exist (while still dying on a tampered
# .bin/kind or malformed kubeconfig).
_cluster_kubeconfig_kind() {
  local mode="${1:-strict}" kind dir raw line server="" ca="" cert="" key="" ns=0 nc=0 nr=0 nk=0
  local re_server='^[[:space:]]*server:[[:space:]]+(https://127\.0\.0\.1:[0-9]{1,5})[[:space:]]*$'
  local re_ca='^[[:space:]]*certificate-authority-data:[[:space:]]+([A-Za-z0-9+/=]+)[[:space:]]*$'
  local re_cert='^[[:space:]]*client-certificate-data:[[:space:]]+([A-Za-z0-9+/=]+)[[:space:]]*$'
  local re_key='^[[:space:]]*client-key-data:[[:space:]]+([A-Za-z0-9+/=]+)[[:space:]]*$'
  if [ "$mode" = soft ] && [ ! -e "$ROOT/.bin/kind" ] && [ ! -L "$ROOT/.bin/kind" ]; then
    log "warning: kind is absent from .bin; cluster kubeconfig unavailable"
    return 1
  fi
  if [ "$mode" = soft ]; then
    kind="$(trusted_tool kind)" || return 2
  else
    kind="$(trusted_tool kind)"
  fi
  if [ "$mode" = soft ]; then
    if ! _try_docker_host; then
      log "warning: no supported Docker socket; cluster kubeconfig unavailable"
      return 1
    fi
  else
    use_docker_host
  fi
  dir="$SCRATCH_HOME/kube"
  (umask 077 && mkdir -p "$dir") || die "cannot create a private directory for the kubeconfig"
  raw="$dir/kind-output"
  if ! (umask 077 && env "PATH=$SYSTEM_PATH:$DOCKER_DIRS" "$kind" get kubeconfig --name "$CLUSTER_NAME" >"$raw" 2>/dev/null); then
    rm -rf "$dir"
    if [ "$mode" = soft ]; then
      log "warning: kind cannot print the kubeconfig of cluster $CLUSTER_NAME"
      return 1
    fi
    die "kind cannot print the kubeconfig of cluster $CLUSTER_NAME; run make cluster"
  fi
  while IFS= read -r line || [ -n "$line" ]; do
    if [[ $line =~ $re_server ]]; then
      server="${BASH_REMATCH[1]}"
      ns=$((ns + 1))
    elif [[ $line =~ $re_ca ]]; then
      ca="${BASH_REMATCH[1]}"
      nc=$((nc + 1))
    elif [[ $line =~ $re_cert ]]; then
      cert="${BASH_REMATCH[1]}"
      nr=$((nr + 1))
    elif [[ $line =~ $re_key ]]; then
      key="${BASH_REMATCH[1]}"
      nk=$((nk + 1))
    fi
  done <"$raw"
  rm -f "$raw"
  if [ "$ns" -ne 1 ]; then
    rm -rf "$dir"
    if [ "$mode" = soft ]; then
      log "error: the kubeconfig of cluster $CLUSTER_NAME must hold exactly one server https://127.0.0.1:PORT (found $ns); refusing to use it"
      return 2
    fi
    die "the kubeconfig of cluster $CLUSTER_NAME must hold exactly one server https://127.0.0.1:PORT (found $ns); refusing to send a secret through it"
  fi
  if [ "$nc" -ne 1 ] || [ "$nr" -ne 1 ] || [ "$nk" -ne 1 ]; then
    rm -rf "$dir"
    if [ "$mode" = soft ]; then
      log "error: the kubeconfig of cluster $CLUSTER_NAME must hold exactly one certificate-authority-data, client-certificate-data and client-key-data (found $nc, $nr, $nk); refusing to use it"
      return 2
    fi
    die "the kubeconfig of cluster $CLUSTER_NAME must hold exactly one certificate-authority-data, client-certificate-data and client-key-data (found $nc, $nr, $nk); refusing to send a secret through it"
  fi
  (
    umask 077
    printf 'apiVersion: v1\nkind: Config\nclusters:\n- name: %s\n  cluster:\n    server: %s\n    certificate-authority-data: %s\n' "$CLUSTER_NAME" "$server" "$ca"
    printf 'users:\n- name: %s\n  user:\n    client-certificate-data: %s\n    client-key-data: %s\n' "$CLUSTER_NAME" "$cert" "$key"
    printf 'contexts:\n- name: %s\n  context:\n    cluster: %s\n    user: %s\ncurrent-context: %s\n' "$CLUSTER_NAME" "$CLUSTER_NAME" "$CLUSTER_NAME" "$CLUSTER_NAME"
  ) >"$dir/config"
  KUBECONFIG="$dir/config"
  export KUBECONFIG
}

# use_cluster_kubeconfig: configures KUBECONFIG from a freshly projected 0600 file inside
# $SCRATCH_HOME/kube/config. Under kind (default) it extracts four scalars from verified
# `kind get kubeconfig`; under existing/disposable it delegates to hack/existing-admin.sh.
use_cluster_kubeconfig() {
  case "${DRYDOCK_PLATFORM:-kind}" in
    kind)
      _cluster_kubeconfig_kind strict
      ;;
    existing | disposable)
      # shellcheck disable=SC1091
      . "$ROOT/hack/existing-admin.sh"
      use_existing_cluster_kubeconfig
      ;;
    *)
      die "invalid DRYDOCK_PLATFORM '${DRYDOCK_PLATFORM:-}'"
      ;;
  esac
}

# try_cluster_kubeconfig: non-exiting variant for hack/diag.sh. Under kind it warns and returns 1
# when .bin/kind or the cluster is absent (still dying on a tampered .bin/kind or malformed config);
# under existing/disposable it fails closed non-zero on any trust, digest, kubeconfig, or marker error.
try_cluster_kubeconfig() {
  case "${DRYDOCK_PLATFORM:-kind}" in
    kind)
      _cluster_kubeconfig_kind soft
      ;;
    existing | disposable)
      # shellcheck disable=SC1091
      . "$ROOT/hack/existing-admin.sh"
      use_existing_cluster_kubeconfig
      ;;
    *)
      die "invalid DRYDOCK_PLATFORM '${DRYDOCK_PLATFORM:-}'"
      ;;
  esac
}

# ci_go_dirs: run by clean_env in CI before it replaces PATH. Prints the directory of the go the job's PATH
# finds (where actions/setup-go puts the release go.mod names) and GOROOT/bin, colon-separated; use_go
# checks each one.
ci_go_dirs() {
  local found dirs=""
  found="$(type -P go 2>/dev/null)" && dirs="${found%/*}"
  [ -z "${GOROOT-}" ] || dirs="$dirs:$GOROOT/bin"
  printf '%s' "${dirs#:}"
}

# go_version_number TEXT: prints MAJOR MINOR PATCH of a Go version ("1.27.4", "go1.27.4", "1.27"); a
# prerelease (go1.27rc1) has PATCH -1, so it satisfies no requirement of its own minor release.
go_version_number() {
  [[ "$1" =~ ^(go)?([0-9]+)\.([0-9]+)(\.([0-9]+)|([a-z][a-z0-9]*))?$ ]] || return 1
  if [ -n "${BASH_REMATCH[6]}" ]; then
    printf '%s %s -1\n' "${BASH_REMATCH[2]}" "${BASH_REMATCH[3]}"
  else
    printf '%s %s %s\n' "${BASH_REMATCH[2]}" "${BASH_REMATCH[3]}" "${BASH_REMATCH[5]:-0}"
  fi
}

# use_go: sets GO to the first go whose `go version` is at least the go line of go.mod, and GO_ENV to the
# whole environment a build of this repository runs with (env -i "${GO_ENV[@]}" "$GO" ...), so nothing of
# the caller's steers the compiler: GOFLAGS empty, no go.work, no go env file, no toolchain switch, no cgo,
# the system PATH and the scratch HOME. The candidates are GO_DIRS; in CI (secrets_from_env's rule), the
# directories ci_go_dirs found on the job's PATH come first. A candidate must be an absolute directory
# outside the repository once resolved (cd -P, so neither .. nor a link reaches into it), so .bin never
# supplies go. The build and module caches stay where go keeps them
# for this user (from REAL_HOME), so a build is as fast as an ordinary one. Run after clean_env.
GO=""
GO_ENV=()
use_go() {
  local dir cache line version want="" need found rejected="" candidates="$GO_DIRS"
  local -a req got
  while IFS= read -r line || [ -n "$line" ]; do
    [[ "$line" =~ ^go[[:space:]]+([^[:space:]]+)[[:space:]]*$ ]] && want="${BASH_REMATCH[1]}" && break
  done <"$ROOT/go.mod"
  need="$(go_version_number "$want")" || die "go.mod has no go line use_go can read"
  read -r -a req <<<"$need"
  ! secrets_from_env || [ -z "$CI_GO_DIRS" ] || candidates="$CI_GO_DIRS:$GO_DIRS"
  GO=""
  while IFS= read -r -d : dir; do
    case "$dir" in
      /*) dir="$(CDPATH="" cd -P -- "$dir" 2>/dev/null && pwd -P)" || continue ;;
      *) continue ;;
    esac
    case "$dir" in
      "$ROOT" | "$ROOT"/*) continue ;;
    esac
    [ -f "$dir/go" ] && [ -x "$dir/go" ] || continue
    version="$(env -i "PATH=$SYSTEM_PATH" "HOME=$SCRATCH_HOME" GOTOOLCHAIN=local GOENV=off GOFLAGS= "$dir/go" version 2>/dev/null)"
    version="${version#go version }"
    version="${version%% *}"
    if found="$(go_version_number "$version")"; then
      read -r -a got <<<"$found"
      if [ "${got[0]}" -gt "${req[0]}" ] ||
        { [ "${got[0]}" -eq "${req[0]}" ] && { [ "${got[1]}" -gt "${req[1]}" ] ||
          { [ "${got[1]}" -eq "${req[1]}" ] && [ "${got[2]}" -ge "${req[2]}" ]; }; }; }; then
        GO="$dir/go"
        break
      fi
    fi
    rejected="$rejected $dir/go (${version:-no version})"
  done <<<"$candidates:"
  [ -n "$GO" ] || {
    [ -n "$rejected" ] || die "go not found in $candidates; install the Go toolchain go.mod requires (go $want)"
    die "go.mod requires go >= $want, and no go in $candidates is that new:$rejected; install go $want"
  }
  case "$(keyring_platform)" in
    macos) cache="$REAL_HOME/Library/Caches/go-build" ;;
    *) cache="$REAL_HOME/.cache/go-build" ;;
  esac
  GO_ENV=("PATH=$SYSTEM_PATH" "HOME=$SCRATCH_HOME" "LANG=C" "LC_ALL=C" "GOFLAGS=" "GOWORK=off" "GOENV=off"
    "GOTOOLCHAIN=local" "CGO_ENABLED=0" "GOCACHE=$cache" "GOPATH=$REAL_HOME/go" "GOMODCACHE=$REAL_HOME/go/pkg/mod"
    "GIT_CONFIG_NOSYSTEM=1" "GIT_CONFIG_GLOBAL=/dev/null" "KUBERC=off")
  [ -z "${TMPDIR-}" ] || GO_ENV+=("TMPDIR=$TMPDIR")
}

# check_build_files PACKAGE...: exits when a directory of a package go compiles for PACKAGE (the
# repository's own packages among its dependencies), or go.mod or go.sum, holds a file git does not track,
# ignored or not: go would compile a planted .go, .s or .syso file in it. Tracked files, edited or not, are
# trusted. Needs use_go; git runs as in check_chart_files.
check_build_files() {
  local dirs dir rel extra paths=()
  dirs="$(env -i "${GO_ENV[@]}" "$GO" -C "$ROOT" list -mod=readonly -deps -f '{{if not .Standard}}{{.Dir}}{{end}}' "$@")" ||
    die "go cannot list the packages of $*"
  while IFS= read -r dir; do
    case "$dir" in
      "$ROOT") paths+=(.) ;;
      "$ROOT"/*)
        rel="${dir#"$ROOT"/}"
        paths+=("$rel")
        ;;
    esac
  done <<<"$dirs"
  [ "${#paths[@]}" -gt 0 ] || die "go listed no package of this repository for $*"
  extra="$(git -c core.attributesFile=/dev/null -c core.excludesFile=/dev/null -c core.hooksPath=/dev/null -c core.fsmonitor=false \
    -C "$ROOT" --work-tree="$ROOT" ls-files -o -z -- go.mod go.sum "${paths[@]}" | tr '\0' '\n')" ||
    die "git cannot list the files of the packages go would build; is $ROOT a git work tree?"
  [ -z "$extra" ] || die "the packages go would build hold files git does not track (untracked or ignored); go would compile them. Remove them or commit them:
$(printf '%s\n' "$extra" | head -n 20)"
}

# valid_port PORT: a port in 1024..65535 and nothing else, so no host, path or flag can ride in on it.
valid_port() {
  [[ "$1" =~ ^[0-9]{4,5}$ ]] && [ "$1" -ge 1024 ] && [ "$1" -le 65535 ]
}

log() {
  printf '%s: %s\n' "$_script_name" "$*" >&2
}

die() {
  log "error: $*"
  exit 1
}

require_cmd() {
  local name="${1:?require_cmd NAME HINT}"
  local hint="${2:-}"
  command -v "$name" >/dev/null 2>&1 || die "$name not found on PATH; $hint"
}

# Reads the variable by name and never prints its value.
require_env() {
  local var="${1:?require_env VAR}"
  [ -n "${!var:-}" ] || die "environment variable $var is required (unset or empty)"
}

platform() {
  local os arch
  os="$(uname -s)"
  arch="$(uname -m)"
  case "$os-$arch" in
    Darwin-arm64) echo darwin-arm64 ;;
    Linux-x86_64 | Linux-amd64) echo linux-amd64 ;;
    Linux-aarch64 | Linux-arm64) echo linux-arm64 ;;
    *) die "unsupported platform: $os $arch" ;;
  esac
}

sha256_of() {
  local file="${1:?sha256_of FILE}"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$file" | cut -d ' ' -f 1
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$file" | cut -d ' ' -f 1
  else
    die "neither sha256sum nor shasum found on PATH"
  fi
}

_lower() {
  printf '%s' "$1" | tr '[:upper:]' '[:lower:]'
}

# oci_digest REFERENCE: prints the digest install/oci-digests.txt records for registry/path:tag, which the
# scripts that install or read an upstream chart pull it by. Exactly one well-formed line, or the script stops.
oci_digest() {
  local ref="$1" record="$ROOT/install/oci-digests.txt" name digest found="" lines=0
  local fix="add a new reference to oci_references in hack/check-versions.sh, then run hack/drift.sh --update-digests"
  [ -f "$record" ] || die "install/oci-digests.txt is missing; restore it from git"
  while read -r name digest || [ -n "$name" ]; do
    [ "$name" = "$ref" ] || continue
    found="$digest"
    lines=$((lines + 1))
  done <"$record"
  [ "$lines" -eq 1 ] || die "install/oci-digests.txt has $lines lines for $ref, need 1; $fix"
  [[ "$found" =~ ^sha256:[0123456789abcdef]{64}$ ]] ||
    die "install/oci-digests.txt has a malformed digest for $ref: '$found'; $fix"
  printf '%s\n' "$found"
}

verify_sha256() {
  local file="${1:?verify_sha256 FILE HEX}"
  local want got
  want="$(_lower "${2:?verify_sha256 FILE HEX}")"
  got="$(sha256_of "$file")"
  [ "$got" = "$want" ] || die "sha256 mismatch for $file: expected $want, got $got"
}

# How many times fetch_get tries a download. A script lowers it once it can only fail anyway (drift.sh).
FETCH_TRIES=4

# fetch_get URL [CURL-ARG...]: one GET of URL over HTTPS only, a redirect included, with 10 seconds to
# connect, 10 minutes for a try, and a transfer under 1 KiB/s for 30 seconds given up. A failure that a later
# try can cure (no connection, a reset, a stall, HTTP 408, 429, 500, 502-504 or 52x) is tried again after 2,
# 4 and 8 seconds, each time with a line on standard error, unless 2 minutes have passed since the first try.
# Any other failure, a 404 or a bad certificate included, returns at once. curl's own --retry does not take
# HTTP 522 (a CDN that cannot reach its origin) as transient, and --retry-all-errors would retry a 404. Only
# for a request that changes nothing. The arguments must send the response to a file (-o), which the next
# try overwrites: standard output carries the HTTP code.
fetch_get() {
  local url="$1" try=1 pause=2 started=$SECONDS code rc
  shift
  while :; do
    rc=0
    code="$(curl -q -fsS --proto '=https' --proto-redir '=https' --connect-timeout 10 --max-time 600 \
      --speed-limit 1024 --speed-time 30 -w '%{http_code}' "$@" "$url")" || rc=$?
    [ "$rc" -ne 0 ] || return 0
    case "$rc:$code" in
      # The server's answer decides, whatever curl exits with: over HTTP/2 some versions end a 404 with 56.
      *:408 | *:429 | *:500 | *:502 | *:503 | *:504 | *:52[0-9]) ;;
      *:[45][0-9][0-9]) break ;;
      5:* | 6:* | 7:* | 16:* | 18:* | 28:* | 35:* | 52:* | 55:* | 56:* | 92:*) ;;
      *) break ;;
    esac
    if [ "$try" -ge "$FETCH_TRIES" ] || [ $((SECONDS - started)) -ge 120 ]; then break; fi
    log "GET $url failed (exit $rc from curl, HTTP $code); retry $try of $((FETCH_TRIES - 1)) in ${pause}s"
    sleep "$pause"
    try=$((try + 1))
    pause=$((pause * 2))
  done
  log "GET $url failed (exit $rc from curl, HTTP $code)"
  return "$rc"
}

fetch_verified() {
  local url="${1:?fetch_verified URL DEST HEX}"
  local dest="${2:?fetch_verified URL DEST HEX}"
  local want
  want="$(_lower "${3:?fetch_verified URL DEST HEX}")"
  if [ -d "$dest" ]; then
    die "refusing directory destination: $dest"
  fi
  if [ -f "$dest" ] && [ ! -L "$dest" ] && [ "$(sha256_of "$dest")" = "$want" ]; then
    return 0
  fi
  local tmp got
  mkdir -p "$ROOT/.cache" "$(dirname "$dest")"
  tmp="$(mktemp "$ROOT/.cache/fetch.XXXXXX")"
  if ! fetch_get "$url" -L -o "$tmp"; then
    rm -f "$tmp"
    die "download failed: $url"
  fi
  got="$(sha256_of "$tmp")" || {
    rm -f "$tmp"
    die "could not hash the download of $url"
  }
  if [ "$got" != "$want" ]; then
    rm -f "$tmp"
    die "sha256 mismatch for $url: expected $want, got $got"
  fi
  mv "$tmp" "$dest" || {
    rm -f "$tmp"
    die "could not write $dest"
  }
}
