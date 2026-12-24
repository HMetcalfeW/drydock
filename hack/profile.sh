#!/bin/bash -p
# Usage: profile.sh [--rotate-keys] [mock|anthropic|bedrock|openrouter|anthropic,openrouter|bedrock,openrouter]
# Installs drydock's own resources with the Helm chart at charts/drydock, using the profile's overlay
# (charts/drydock/profiles/<profile>.yaml). Re-running it reverts out-of-band edits and prunes what
# the run no longer renders, so switching to anthropic removes mock-llm.
# The argument is a selection: a comma-separated set of backends, in any order (openrouter,anthropic is
# anthropic,openrouter; the logs spell it with the Claude backend first). mock, anthropic and bedrock are the
# Claude backends: each serves all three claude-* names and a selection names at most one. openrouter is
# additive: it brings its own models. With no Claude backend named (openrouter alone) the claude-* names are
# the mock's. Refused with exit 2, before the keyring, a values file or the cluster is touched: anything
# outside [a-z,], an unknown, repeated or empty name (the usage line), two Claude backends, and
# mock,openrouter (openrouter alone is that state).
# With no selection (make apply) the run takes it, and the list of deployment files, from <your home
# directory>/.config/drydock/apply.env (the home directory of the password database; XDG_CONFIG_HOME is ignored), and
# then goes on as if the two had been given. The file is data and is never sourced: INFERENCE_PROFILE=<selection>
# (required) and DRYDOCK_VALUES=<absolute paths separated by ':'> (optional), each at most once, no quotes and no ~.
# As in install/versions.env, an empty line and a line that starts with # are skipped, and any other line is refused,
# a line of spaces, an indented comment and a carriage return included. The file and its directory must be yours, not
# links, not writable by your group or by others, and the directory outside the repository, as for aws.tfvars. A
# DRYDOCK_VALUES set in the environment is then refused: two sources for one list is how a wrong file gets applied.
# So is an INFERENCE_PROFILE, which would otherwise be left out unsaid (an empty one of either is unset, as
# everywhere here). Every refusal is exit 2, before a tool, the keyring or the cluster. A message about a line of the
# file gives its number and never its content; the later checks of DRYDOCK_VALUES name the path they refuse,
# whether the file or the environment gave it. With a selection the file is not looked at.
# The apply is stateless: the release holds exactly what this run declares (the chart defaults, the profile
# files and the deployment files, helm upgrade --reset-values), and nothing else, so a model or an agent left
# out of the files is gone at the next run and nothing of an earlier profile survives a switch. Two keys belong
# to sibling scripts and are carried over from the release's own user-supplied values (helm get values, read
# once): orchestration, minus decisionModel and privateRepositories (hack/local-gateway.sh) and subscription
# (hack/subscription-image.sh).
# They go to Helm as the first -f, a JSON file in the private directory. No release yet means no carry file; a
# failure to read the release, any but Helm's "release: not found", ends the run before anything is changed.
# The values files then go to Helm as the profile files (openrouter.yaml when the selection names openrouter,
# then the Claude backend's file), then the deployment files. The profile files are wiring only (a provider, its
# Secret, the Claude names on it) and hold disjoint keys, so their order carries no meaning; it is fixed so that
# the argument list is the same on every run. The deployment files come last and the last one wins.
# No --set is ever passed.
# The deployment file: every selection (mock and anthropic too) reads $DRYDOCK_VALUES when it is set and not
# empty. It holds 1 to 16 absolute paths separated by ':' (an empty element, a relative one, one with a . or ..
# component and a seventeenth file are refused with exit 2, before the keyring and the cluster). Each is passed
# to Helm as -f, by its physical path, in the order written and after the profile files, so the last one wins.
# Each must exist and be a regular file that is yours, not a link, not writable by
# its group or by others. Where it may live: under a selection that names bedrock every file must be outside
# the repository and outside every git work tree (docs/bedrock.md; a real AWS region or model ID must never
# enter a tree). Under any other selection a file in no git work tree is accepted, and a file inside one (this
# repository included) is accepted only when git tracks it there, modified or not; an untracked or ignored
# file is refused, and so is any git answer but "tracked" or "not a git repository" (dubious ownership, a
# broken .git file, a work tree git places somewhere but where the file's nearest .git is). A work tree that is a
# linked worktree of the repository around it needs no submodule entry there. Unset or empty means no file, and
# the script says so: installing the chart defaults.
# The bedrock profile alone has a default path (docs/bedrock.md): <your home directory>/.config/drydock/values.yaml
# (the home directory of the password database; XDG_CONFIG_HOME is ignored), read when DRYDOCK_VALUES is unset
# or empty. The bedrock profile gets its AWS session credentials from profiles/secrets/k8s/put-aws-secret.sh: in
# CI from the environment, on a workstation from `aws sts assume-role` into the invoke role, run with the AWS
# profile named by AWS_PROFILE (default drydock) that you signed in to with `aws sso login`. On a workstation it
# first checks that aws, the profile name and aws_account_id in <your home directory>/.config/drydock/aws.tfvars are
# usable (bedrock_workstation_preflight), and exits 2 if not, before the keyring or the cluster is touched.
# The openrouter profile (docs/openrouter.md) reads OPENROUTER_API_KEY from the keyring and stores it as the
# Secret openrouter-api-key (off CI only as the keep rule below says). It is wiring only: it declares no host and no
# model, so every selection that names openrouter needs a deployment file, and with DRYDOCK_VALUES unset or empty
# exits 2 before any tool, the keyring or the cluster. The message names the example deployment as a file to copy;
# this script never reads it.
# It has no default path: a bedrock file in ~/.config/drydock must not be merged into it. Under
# bedrock,openrouter the files serve both (bedrock's rules): bedrock's own default path, which that selection
# must find (it is its private values file), is the deployment file openrouter needs.
# Before the keyring is read and before anything is changed, one offline `helm install --dry-run=client -o json`
# with the same -f list asks Helm what the values come to. A refusal (the schema, a template) ends the run there
# with Helm's message. From the JSON (jq, .chart.values * .config: the chart's defaults under the user values)
# the script learns, with no model name written anywhere in it: the models to await (every key that is not
# null, plus "<model>.max" where an agent sets or allows reasoningEffort max on it), whether one has api: decisions
# (svc/inference-gateway must then expose port 8081, the `decisions` listener), whether the mock serves one (the
# mock-llm rollout is awaited), and the provider types in use. Each type must be mock, selfhosted or a backend the
# selection names, else exit 2: a selection without openrouter leaves nothing that bills its key. selfhosted (an
# endpoint the operator runs, declared in a deployment file) uses no key this script stores, so every selection takes
# it, except on DRYDOCK_PLATFORM=disposable, which stays mock-only (exit 2). The script waits for the gateway to accept
# such a model and never calls its endpoint; it logs one line that says so. The key Secret of a selfhosted provider that
# serves a model is the operator's own, created out of band: each is looked up by name with -o name (kubectl receives
# the whole object and prints only the name, so this script never holds a value), after the dry run and before the
# Namespace. A missing one ends the run with exit 2 and one line for each name, and a lookup that fails ends it too:
# nothing is changed. After the upgrade one check remains: an AgentgatewayModel in the namespace that
# the values do not declare (left by a failed upgrade or applied by hand) is an error that names it and the
# kubectl delete line. The agents and models the release declared at the last apply and this run no longer
# does are logged. Secrets are never deleted.
# The run then waits for what a caller needs: the models, the gateway's filter (when orchestration.enabled is true) and,
# last of all, every agent the values declare, ready on what this run installed. An edit of a prompt or a model moves
# no generation of the Agent, so a Ready from before it says nothing. Before anything is changed the script reads,
# of namespace kagent, each Agent's uid and revisions and the uid and generation of each AgentTemplate and
# ModelConfig, those fields only and never a prompt. After the upgrade it reads them again every AGENT_POLL_SECONDS,
# for up to AGENT_WAIT_SECONDS (10 minutes), until each agent's status is of its generation, desiredRevision is
# latestSuccessfulRevision, Ready is True and, where its template or model changed, desiredRevision is another one.
# kagent may make no new revision for some edits, so an agent that lacks only that after AGENT_UNCHANGED_SECONDS (60)
# is accepted, with a line that says so. An agent that is not ready at the end is named with the reason (exit 1, no
# ready line). Before the ready line the run says which agents callers can reach and how, or that the gateway is not
# installed.
# Each live backend's key is stored as its own Secret, the Claude backend's first, by its own run of
# put-secret.sh (or put-aws-secret.sh), after the Namespace and before Helm. Off CI a key Secret (anthropic-api-key,
# openrouter-api-key) that is already in the cluster is kept, so that an apply with nobody at the keychain (over SSH)
# can run: before the keyring is looked at, each is looked up by name with -o name (kubectl receives the whole object
# and prints only the name, so this script never holds a value), and for one that exists there is no presence check,
# no read and no store, only a line that names it. A lookup that fails ends the run with exit 1: nothing is changed.
# A leading --rotate-keys skips the lookups and reads and stores every key of the
# selection. CI makes no lookup and stores every key on every run, and so does every run for bedrock-credentials, which
# expire. This script holds no value:
# each store reads its key from the keyring, one read per key per run, so anthropic,openrouter with neither Secret makes
# two keychain prompts on macOS, which look the same; off CI the script says before the first read which keys and how
# many prompts to expect. A store that fails stops the run before Helm: the release and the Secret that failed
# are unchanged, and a Secret stored earlier in the run was only rewritten with the keyring's current value.
# A key this run reads that is missing from the keyring is found before any read (a presence check never prompts): a
# single backend names its first missing key, and a combination names every missing key, then exits 2.
# The environment holds secrets (ANTHROPIC_API_KEY, OPENROUTER_API_KEY, the AWS session credentials), so the script
# re-executes itself once under env -i (clean_env) keeping only the variables above, PATH is the system
# directories, and kubectl, helm and jq are the binaries make tools verified (trusted_tool): .bin is
# ignored by git and anything can sit in it. The re-executed script makes the secrets (marked with ! in
# the clean_env list) shell variables that no child process receives, as its first step: it has started
# no process by then, git included (a global git config with trace2.envVars would write an exported
# secret to a file). After that every child, git and kubectl and helm included, runs with HOME set to a
# fresh empty directory, so no file under the user's home steers it. Only put-secret.sh and
# put-aws-secret.sh receive a secret, and they take it on stdin. The release's values and the dry run's output
# can hold a region and model IDs: they stay in shell variables and go to jq on its standard input, Helm's
# stderr for them goes to a file in the private directory, and only names that jq checked against the
# DNS-label pattern (a Secret's name: the DNS-subdomain one) are printed (Helm's own message about a refused file is the exception: see below). Every tool reaches the cluster through a
# kubeconfig the script generates (use_cluster_kubeconfig), not .kube/config, and the chart is refused
# when charts/drydock holds a file git does not track (check_chart_files): helm renders every file in
# that directory.
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM DRYDOCK_KUBECONFIG DRYDOCK_DISPOSABLE_TRUST_FILE DRYDOCK_DISPOSABLE_TRUST_SHA256 DRYDOCK_VALUES INFERENCE_PROFILE AWS_PROFILE @ANTHROPIC_API_KEY @OPENROUTER_API_KEY @AWS_ACCESS_KEY_ID @AWS_SECRET_ACCESS_KEY @AWS_SESSION_TOKEN !AWS_CREDENTIAL_EXPIRATION" "$@"

# The AWS profile name is an input of the bedrock Secret's script only (put-aws-secret.sh, below): no other
# child needs it. INFERENCE_PROFILE is read here only to refuse it beside no selection.
withhold_from_children AWS_PROFILE INFERENCE_PROFILE

usage() {
  echo "usage: profile.sh mock|anthropic|bedrock|openrouter|anthropic,openrouter|bedrock,openrouter" >&2
  echo "  --rotate-keys before the selection reads every key of the selection from the keyring and stores it, also when its Secret exists" >&2
  echo "  with no selection, the selection and DRYDOCK_VALUES come from $SAVED_APPLY" >&2
  exit 2
}

# The saved selection, as the messages name it: never the real home directory.
# shellcheck disable=SC2088 # text for a person, not a path to expand
SAVED_APPLY='~/.config/drydock/apply.env'
SELECTIONS="mock|anthropic|bedrock|openrouter|anthropic,openrouter|bedrock,openrouter"

# refuse_saved MESSAGE: apply.env cannot be used. MESSAGE never holds anything read from the file.
refuse_saved() {
  log "error: $1"
  exit 2
}

# read_saved_apply: sets selection, and DRYDOCK_VALUES when the file has that line, from apply.env (see the header),
# or exits 2. The selection is judged with the argument's, below; the paths of the list pass the checks of every
# DRYDOCK_VALUES there too.
read_saved_apply() {
  local dir="$REAL_HOME/.config/drydock" file path shown problem physical line number=0 have_selection=0 have_values=0
  local paths='^/[^:]*(:/[^:]*)*$'
  file="$dir/apply.env"
  if [ ! -e "$file" ] && [ ! -L "$file" ]; then
    log "error: $SAVED_APPLY does not exist, and with no selection the run reads it. Write these two lines there (the second only if you have deployment files), or give a selection:"
    printf '  %s\n' "INFERENCE_PROFILE=<$SELECTIONS>" "DRYDOCK_VALUES=<absolute paths of your deployment files, separated by ':'>" >&2
    usage
  fi
  for path in "$dir" "$file"; do
    shown="$SAVED_APPLY"
    [ "$path" = "$file" ] || shown="${SAVED_APPLY%/*}"
    if problem="$(private_path_problem "$path")"; then
      refuse_saved "$shown $problem; the file and its directory must be yours, not links, not writable by your group or by others"
    fi
  done
  [ -f "$file" ] || refuse_saved "$SAVED_APPLY is not a regular file"
  # Asked here, because bash's own message about a redirection would print the home directory.
  [ -r "$file" ] || refuse_saved "$SAVED_APPLY cannot be read; make it readable with chmod 600"
  physical="$(CDPATH="" cd -P -- "$dir" 2>/dev/null && pwd -P)" || refuse_saved "cannot resolve ${SAVED_APPLY%/*}"
  tmpdir_ok "$physical" || refuse_saved "${SAVED_APPLY%/*} is not a directory you own outside the repository"
  # read drops a NUL byte, so a line would be taken as something else than the file holds.
  [ "$(tr -d '\0' <"$file" | wc -c)" -eq "$(wc -c <"$file")" ] || refuse_saved "$SAVED_APPLY holds a NUL byte; write it again as plain text"
  while IFS= read -r line || [ -n "$line" ]; do
    number=$((number + 1))
    case "$line" in
      "" | "#"*) continue ;;
      *[[:cntrl:]]*) ;;
      INFERENCE_PROFILE=*)
        [ "$have_selection" = 0 ] || refuse_saved "$SAVED_APPLY line $number repeats INFERENCE_PROFILE; write it once"
        have_selection=1
        selection="${line#*=}"
        continue
        ;;
      DRYDOCK_VALUES=*)
        [ "$have_values" = 0 ] || refuse_saved "$SAVED_APPLY line $number repeats DRYDOCK_VALUES; write it once, with ':' between the paths"
        have_values=1
        [[ "${line#*=}" =~ $paths ]] ||
          refuse_saved "$SAVED_APPLY line $number: DRYDOCK_VALUES must be absolute paths separated by ':' (no quotes, ~ or \$HOME); leave the line out when there is no deployment file"
        DRYDOCK_VALUES="${line#*=}"
        continue
        ;;
    esac
    refuse_saved "$SAVED_APPLY line $number is not INFERENCE_PROFILE=..., DRYDOCK_VALUES=..., a blank line or a # comment"
  done <"$file"
  [ "$have_selection" = 1 ] || refuse_saved "$SAVED_APPLY has no INFERENCE_PROFILE line; add INFERENCE_PROFILE=<$SELECTIONS>"
}

# bad_selection: the selection is outside the closed pattern. From apply.env it is named as that, without its value.
bad_selection() {
  [ "$saved" = 0 ] || refuse_saved "INFERENCE_PROFILE in $SAVED_APPLY is not a selection; write one of $SELECTIONS"
  usage
}

# The selection is checked against a closed pattern before it is split: only lowercase letters and commas,
# no empty element (a leading, trailing or doubled comma), then each name is one of the four and none repeats.
# What follows is read from three facts only: the Claude backend ($claude, mock when none is named, and
# $claude_named), and $openrouter. No part of the argument reaches Helm except as one of four fixed file names.
# The one flag is --rotate-keys, and only before the selection: anything else is the usage line. With no selection
# argument (saved=1) it is read from apply.env, and then checked the same way.
rotate_keys=0
if [ "${1-}" = --rotate-keys ]; then
  rotate_keys=1
  shift
fi
saved=0
selection=""
case "$#" in
  0)
    saved=1
    if [ -n "${DRYDOCK_VALUES-}" ]; then
      log "error: DRYDOCK_VALUES is set and no selection is given: with no selection the deployment files come from $SAVED_APPLY alone; unset DRYDOCK_VALUES, or give the selection as the argument"
      usage
    fi
    if [ -n "${INFERENCE_PROFILE-}" ]; then
      log "error: INFERENCE_PROFILE is set and no selection is given: with no selection it comes from $SAVED_APPLY alone; unset INFERENCE_PROFILE, or give the selection as the argument"
      usage
    fi
    read_saved_apply
    ;;
  1) selection="$1" ;;
  *) usage ;;
esac
case "$selection" in
  "" | *[!a-z,]* | ,* | *, | *,,*) bad_selection ;;
esac
seen=","
rest="$selection,"
while [ -n "$rest" ]; do
  name="${rest%%,*}"
  rest="${rest#*,}"
  case "$name" in
    mock | anthropic | bedrock | openrouter) ;;
    *) bad_selection ;;
  esac
  case "$seen" in *",$name,"*) bad_selection ;; esac
  seen="$seen$name,"
done
unset name rest

claude=mock
claude_named=0
claude_count=0
claude_list=""
for name in mock anthropic bedrock; do
  case "$seen" in
    *",$name,"*)
      claude="$name"
      claude_named=1
      claude_count=$((claude_count + 1))
      claude_list="${claude_list:+$claude_list,}$name"
      ;;
  esac
done
unset name
openrouter=0
case "$seen" in *,openrouter,*) openrouter=1 ;; esac
if [ "$claude_count" -gt 1 ]; then
  log "error: the selection names more than one Claude backend ($claude_list); they both serve the Claude names (claude-opus-5-6, claude-sonnet-5-5 and claude-haiku-5-5), and a selection names at most one of mock, anthropic and bedrock"
  exit 2
fi
if [ "$claude" = mock ] && [ "$claude_named" = 1 ] && [ "$openrouter" = 1 ]; then
  log "error: mock,openrouter is not a selection: openrouter alone already serves the Claude names from the mock; use openrouter"
  exit 2
fi
# The canonical spelling, which the logs use: the Claude backend first.
profile=""
[ "$claude_named" = 0 ] || profile="$claude"
[ "$openrouter" = 0 ] || profile="${profile:+$profile,}openrouter"
[ "$saved" = 0 ] || log "no selection was given: applying selection $profile, from $SAVED_APPLY"
# A combination is a Claude backend named together with openrouter: the selections that need two keys.
combination=0
if [ "$claude_named" = 1 ] && [ "$openrouter" = 1 ]; then
  combination=1
fi

if [ "${DRYDOCK_PLATFORM:-kind}" = disposable ] && [ "$profile" != mock ]; then
  log "error: DRYDOCK_PLATFORM=disposable supports only INFERENCE_PROFILE=mock (refusing profile '$profile')"
  exit 2
fi

ns=drydock-inference

# kubectl and helm run as the verified binaries, resolved below before any secret is used.
kubectl() {
  "$KUBECTL" "$@"
}
helm() {
  "$HELM" "$@"
}
# jq reads the release's values and the dry run's output: JQ is the binary make tools verified.
jq() {
  "$JQ" "$@"
}
crds="gateways.gateway.networking.k8s.io agentgatewaymodels.agentgateway.dev agentgatewayparameters.agentgateway.dev modelconfigs.api.kagent.dev agents.api.kagent.dev"

# resolve_path FILE: prints FILE's physical absolute path, following a symlink in the file name and in
# every directory above it (macOS has no readlink -f before 13).
resolve_path() {
  local p="$1" dir link hops=0
  while [ -L "$p" ]; do
    hops=$((hops + 1))
    [ "$hops" -le 40 ] || return 1
    link="$(readlink "$p")"
    case "$link" in
      /*) p="$link" ;;
      *) p="$(dirname "$p")/$link" ;;
    esac
  done
  dir="$(cd "$(dirname "$p")" && pwd -P)" || return 1
  printf '%s/%s\n' "$dir" "$(basename "$p")"
}

# file_id PATH: prints "device:inode". GNU stat takes -c; BSD stat (macOS) rejects it and takes -f.
file_id() {
  stat -c '%d:%i' "$1" 2>/dev/null || stat -f '%d:%i' "$1"
}

# inside_repo DIR: succeeds when DIR or any directory above it is the repository root. It compares
# device and inode, not spelling: a case-insensitive volume (macOS) accepts /users/me/repo for
# /Users/me/repo, and `pwd -P` keeps the case as typed.
inside_repo() {
  local dir parent
  dir="$(cd "$1" && pwd -P)" || return 0
  while :; do
    [ "$(file_id "$dir")" != "$ROOT_ID" ] || return 0
    parent="$(dirname "$dir")"
    [ "$parent" != "$dir" ] || return 1
    dir="$parent"
  done
}

# MAX_VALUES_FILES is how many files DRYDOCK_VALUES may name.
MAX_VALUES_FILES=16
# VALUES_LIST holds the paths DRYDOCK_VALUES (or bedrock's default path) names, as written, once
# split_values_list has accepted the list. DEPLOYMENT_FILES holds their physical paths, which are the ones
# Helm is given, once check_private_values has accepted each.
VALUES_LIST=()
DEPLOYMENT_FILES=()

# accept_values_element EL DOC: adds EL to VALUES_LIST, or exits 2. EL must be an absolute path (helm reads - as
# stdin and scheme://... through a getter, and a relative path would mean one thing here and another to a
# tool started elsewhere) with no comma (helm's -f splits its value at commas, so the pieces of a name with
# one would reach Helm unchecked, and a piece named - reads stdin), and the list must not outgrow
# MAX_VALUES_FILES. DOC is the document the messages cite.
accept_values_element() {
  local el="$1" doc="$2"
  case "$el" in
    /*) ;;
    *)
      log "error: the private values file must be an absolute path to a file, not '$el' (set DRYDOCK_VALUES to absolute paths separated by ':'; $doc)"
      exit 2
      ;;
  esac
  # A . or .. component: a logical path and its physical one would name different files (W/lnk/../z.yaml is
  # one file to a shell that follows the link and another to the kernel), and the checks and Helm must read one.
  case "/$el/" in
    */./* | */../*)
      log "error: the private values file path '$el' holds a . or .. component; name the file by its path without them ($doc)"
      exit 2
      ;;
  esac
  case "$el" in
    *,*)
      log "error: the private values file path '$el' holds a comma, which Helm's -f would read as several files; use a path without one ($doc)"
      exit 2
      ;;
  esac
  if [ "${#VALUES_LIST[@]}" -ge "$MAX_VALUES_FILES" ]; then
    log "error: DRYDOCK_VALUES names more than $MAX_VALUES_FILES files; name at most $MAX_VALUES_FILES separated by ':' ($doc)"
    exit 2
  fi
  VALUES_LIST+=("$el")
}

# split_values_list LIST DOC: puts the ':'-separated paths of LIST in VALUES_LIST, or exits 2. The list is
# judged as a whole before any file is looked at, so a bad one ends the run before the keyring, a tool or the
# cluster is touched: an empty element (a leading, trailing or doubled ':') and whatever
# accept_values_element refuses.
split_values_list() {
  local rest="$1:" doc="$2" el
  VALUES_LIST=()
  while [ -n "$rest" ]; do
    el="${rest%%:*}"
    rest="${rest#*:}"
    if [ -z "$el" ]; then
      log "error: DRYDOCK_VALUES has an empty element (a leading, trailing or doubled ':'); name 1 to $MAX_VALUES_FILES absolute paths separated by ':' ($doc)"
      exit 2
    fi
    accept_values_element "$el" "$doc"
  done
}

# check_private_values FILE DOC MODE: exits unless FILE passes the checks of MODE, and then adds its physical
# path to DEPLOYMENT_FILES. DOC is the document the messages point to (docs/bedrock.md or
# docs/openrouter.md). FILE is absolute (split_values_list saw to that). MODE is confidential, for a selection
# that names bedrock: neither the file nor what it links to may be inside the repository or inside any git work
# tree, so a file with a region and model IDs cannot be committed by accident. Any other MODE is tracked: a file
# in no git work tree passes, one inside a work tree passes only when git tracks it there. Both modes then
# require what a file with operator authority needs: yours, not a link, not writable by its group or by others.
check_private_values() {
  local file="$1" doc="$2" mode="$3" target have_git=1
  [ -f "$file" ] || die "private values file $file does not exist; create it as described in $doc"
  target="$(resolve_path "$file")" || die "cannot resolve private values file $file"
  case "$target" in
    *,*)
      log "error: private values file $file resolves to $target, which holds a comma that Helm's -f would read as several files; use a path without one ($doc)"
      exit 2
      ;;
  esac
  if [ "$mode" = tracked ]; then
    if problem="$(private_path_problem "$file")"; then
      die "private values file $file $problem; it must be yours, not a link, not writable by others ($doc)"
    fi
    command -v git >/dev/null 2>&1 || die "git not found; it is needed to check that a deployment file inside a git work tree is tracked ($doc)"
    require_tracked_or_outside "$file" "$target" "$doc"
    DEPLOYMENT_FILES+=("$target")
    return 0
  fi
  ROOT_ID="$(file_id "$ROOT")"
  ! inside_repo "$(dirname "$file")" || die "private values file $file is inside the repository; keep it outside ($doc)"
  ! inside_repo "$(dirname "$target")" || die "private values file $file resolves to $target, inside the repository; keep it outside ($doc)"
  # Only the git work-tree check needs git. The ownership, link and permission check below always runs,
  # and after the work-tree check when there is one, so a file in a work tree is still named as that.
  command -v git >/dev/null 2>&1 || have_git=0
  if [ "$have_git" = 1 ]; then
    refuse_git_work_tree "$file" "$(dirname "$file")" "$doc"
    refuse_git_work_tree "$target" "$(dirname "$target")" "$doc"
  fi
  if problem="$(private_path_problem "$file")"; then
    die "private values file $file $problem; it must be yours, not a link, not writable by others ($doc)"
  fi
  if [ "$have_git" = 0 ]; then
    log "warning: git not found, so only the check that the private values file is outside every git work tree was skipped (the repository and ownership checks ran)"
  fi
  DEPLOYMENT_FILES+=("$target")
}

# check_deployment_files MODE DOC: runs check_private_values on every file of VALUES_LIST, in order.
check_deployment_files() {
  local file
  for file in "${VALUES_LIST[@]}"; do
    check_private_values "$file" "$2" "$1"
  done
}

# git_clean ARGS...: git with the environment that changes where it looks for a repository removed, so
# a caller's GIT_DIR or GIT_CEILING_DIRECTORIES cannot make the answer wrong in either direction.
# Discovery is allowed across file systems: git stops at a mount point by default, and a work tree
# above one is still a work tree.
git_clean() {
  env -u GIT_DIR -u GIT_WORK_TREE -u GIT_COMMON_DIR -u GIT_CEILING_DIRECTORIES -u GIT_INDEX_FILE \
    -u GIT_OBJECT_DIRECTORY -u GIT_NAMESPACE LC_ALL=C GIT_DISCOVERY_ACROSS_FILESYSTEM=1 git "$@"
}

# refuse_git_work_tree FILE DIR DOC: exits when DIR is inside a git work tree or git directory, found by
# a .git (directory or file) in DIR or a parent. That covers another worktree or clone of this
# repository and a dotfiles repository that tracks ~/.config, neither of which the inode check against
# this checkout can see. It fails closed: only git's "not a git repository" answer passes; any other
# failure (dubious ownership, a broken .git file) refuses. Known miss: a bare repository used through
# --git-dir and --work-tree leaves no .git in the tree for git to find.
refuse_git_work_tree() {
  local file="$1" dir="$2" doc="$3" out rc=0 top
  out="$(git_clean -C "$dir" rev-parse --is-inside-work-tree 2>&1)" || rc=$?
  if [ "$rc" -eq 0 ]; then
    top="$(git_clean -C "$dir" rev-parse --show-toplevel 2>/dev/null)" || top="$(git_clean -C "$dir" rev-parse --absolute-git-dir 2>/dev/null)" || top="a git directory"
    die "private values file $file is inside the git work tree $top; keep it outside every git repository ($doc)"
  fi
  case "$out" in
    *"not a git repository (or any of the parent directories)"*) return 0 ;;
  esac
  die "git could not tell whether the directory of private values file $file is inside a git work tree (git said: $(printf '%s' "$out" | head -n 1)); refusing, fix that or move the file ($doc)"
}

# tracked_entry DIR NAME KIND: succeeds when git, run from DIR, tracks exactly one entry for NAME, whose path is
# DIR's own path from the top of its work tree plus NAME, and whose kind is KIND: file (mode 100644 or 100755)
# or gitlink (160000, a submodule). It is not enough that something under NAME is tracked: a directory of that
# name holds tracked files, and an untracked file that replaced it must not pass. A tracked symbolic link
# (120000) is not a file, and an unmerged path (stage other than 0) has several entries. The listing is
# read with -z and one name per line, so a newline in a name is refused first by the caller.
# Same overrides as check_chart_files; --literal-pathspecs makes NAME a name and not a pattern.
tracked_entry() {
  local dir="$1" name="$2" kind="$3" prefix lines meta path mode stage
  prefix="$(git_clean -C "$dir" rev-parse --show-prefix 2>/dev/null)" || return 1
  lines="$(git_clean --literal-pathspecs -c core.attributesFile=/dev/null -c core.excludesFile=/dev/null -c core.hooksPath=/dev/null -c core.fsmonitor=false \
    -C "$dir" ls-files -z --stage --full-name -- "$name" 2>/dev/null | tr '\0' '\n')" || return 1
  [ -n "$lines" ] || return 1
  case "$lines" in *$'\n'*) return 1 ;; esac
  IFS=$'\t' read -r meta path <<<"$lines"
  mode="${meta%% *}"
  stage="${meta##* }"
  [ "$stage" = 0 ] && [ "$path" = "$prefix$name" ] || return 1
  case "$kind:$mode" in
    file:100644 | file:100755 | gitlink:160000) return 0 ;;
  esac
  return 1
}

# work_tree_root DIR: prints the nearest directory at or above DIR, spelled as typed (no link resolved), that
# holds a .git (a directory, or the file of a linked work tree or submodule), or nothing. It is how the typed
# path and its physical path are told to disagree about the work tree they are in.
work_tree_root() {
  local dir="$1"
  while :; do
    if [ -e "$dir/.git" ]; then
      printf '%s\n' "$dir"
      return 0
    fi
    [ "$dir" != / ] || return 0
    dir="$(dirname "$dir")"
  done
}

# same_directory A B: succeeds when A and B are the same directory. Each is resolved with cd -P, so a link to a
# directory (L/repo -> W) is the directory it points to, and then compared by device and inode, not by
# spelling: a case-insensitive volume (macOS) spells one directory two ways.
same_directory() {
  local a b
  a="$(cd -P -- "$1" 2>/dev/null && pwd -P)" || return 1
  b="$(cd -P -- "$2" 2>/dev/null && pwd -P)" || return 1
  [ "$(file_id "$a")" = "$(file_id "$b")" ]
}

# linked_worktree INNER OUTER: succeeds when INNER, the root of a work tree, is a registered linked worktree of
# the repository whose work tree is OUTER, and says so from both sides. Its .git is a regular file of one line,
# gitdir: ADMIN, where ADMIN is a directory directly under OUTER's <common git directory>/worktrees; the gitdir
# file in ADMIN names exactly INNER's .git; and `git worktree list` of OUTER lists INNER. A .git file that merely
# names the repository's own directory or another worktree's admin directory makes git read that index, so any
# path it tracks would count as tracked in an untracked directory: such a forgery is none of these.
# Such a work tree is part of the repository around it, which does not track it, and needs no entry there.
linked_worktree() {
  local inner="$1" outer="$2" line admin common back listed found=1
  [ -f "$1/.git" ] && [ ! -L "$1/.git" ] || return 1
  IFS= read -r line <"$inner/.git" || return 1
  case "$line" in "gitdir: "?*) admin="${line#gitdir: }" ;; *) return 1 ;; esac
  case "$admin" in /*) ;; *) admin="$inner/$admin" ;; esac
  [ -d "$admin" ] || return 1
  common="$(git_clean -C "$outer" rev-parse --path-format=absolute --git-common-dir 2>/dev/null)" || return 1
  [ -n "$common" ] && [ -d "$common/worktrees" ] || return 1
  same_directory "$(dirname "$admin")" "$common/worktrees" || return 1
  IFS= read -r back <"$admin/gitdir" || return 1
  [ "$(basename "$back")" = .git ] && same_directory "$(dirname "$back")" "$inner" || return 1
  while IFS= read -r listed; do
    case "$listed" in
      "worktree "?*) ! same_directory "${listed#worktree }" "$inner" || found=0 ;;
    esac
  done < <(git_clean -C "$outer" worktree list --porcelain 2>/dev/null)
  return "$found"
}

# require_same_work_tree FILE TARGET DOC: exits when the path as typed and its physical path are not in the
# same work tree: a tracked directory replaced by a link to a directory elsewhere would otherwise be judged
# only where the link points. Both in no work tree, or both in the same one (the same directory once each
# root is resolved with cd -P: a work-tree root reached through a link, L/repo -> W, is W), pass.
require_same_work_tree() {
  local typed physical
  typed="$(cd -- "$(dirname "$1")" && pwd -L)" || die "cannot resolve the directory of private values file $1"
  typed="$(work_tree_root "$typed")"
  physical="$(work_tree_root "$(dirname "$2")")"
  [ -n "$typed$physical" ] || return 0
  if [ -n "$typed" ] && [ -n "$physical" ] && same_directory "$typed" "$physical"; then
    return 0
  fi
  die "private values file $1 is reached through a link, and its path as typed and its physical path $2 are not in the same git work tree; name the physical path ($3)"
}

# require_tracked_or_outside FILE TARGET DOC: succeeds when TARGET (FILE's physical path) is in no git work
# tree, or in one that tracks it as a regular file at that very path: a modified file passes, as in
# check_chart_files, because the tracked path is what counts. An untracked or ignored file refuses, and so does
# a file inside a work tree that is itself inside another one without being a tracked submodule there (a
# clone or a nested repository that the outer repository does not track): each enclosing work tree must track
# the one inside it, except a linked worktree of that very repository (linked_worktree), which needs no entry. It
# fails closed like refuse_git_work_tree: only git's "not a git repository" answer ends the walk, and any other
# failure (dubious ownership, a broken .git file) refuses, and so does a work tree git puts anywhere but where
# the nearest .git of the file's directory is (a planted repository whose core.worktree points elsewhere). git
# runs from the file's directory.
require_tracked_or_outside() {
  local file="$1" doc="$3" dir name top out rc nearest prev="" kind=file
  case "$2" in *$'\n'*) die "private values file $file resolves to a path with a newline in it; use a path without one ($doc)" ;; esac
  require_same_work_tree "$file" "$2" "$doc"
  dir="$(dirname "$2")"
  name="$(basename "$2")"
  while :; do
    rc=0
    out="$(git_clean -C "$dir" rev-parse --is-inside-work-tree 2>&1)" || rc=$?
    if [ "$rc" -ne 0 ]; then
      case "$out" in
        *"not a git repository (or any of the parent directories)"*) return 0 ;;
      esac
      die "git could not tell whether the directory of private values file $file is inside a git work tree (git said: $(printf '%s' "$out" | head -n 1)); refusing, fix that or move the file ($doc)"
    fi
    top="$(git_clean -C "$dir" rev-parse --show-toplevel 2>/dev/null)" || top="a git directory"
    if [ "$top" != "a git directory" ]; then
      nearest="$(work_tree_root "$dir")"
      if [ -z "$nearest" ] || ! same_directory "$nearest" "$top"; then
        die "git places the work tree of private values file $file at $top, which is not where the nearest .git above the file is (${nearest:-none}); a configured core.worktree or a planted repository can do that; refusing, move the file outside every git repository ($doc)"
      fi
    fi
    if [ "$top" = "a git directory" ] || ! tracked_entry "$dir" "$name" "$kind"; then
      if [ "$top" != "a git directory" ] && [ "$kind" = gitlink ] && linked_worktree "$prev" "$top"; then
        : # a linked worktree of this repository: part of it, with no submodule entry to look for
      elif [ "$kind" = file ]; then
        die "private values file $file is inside the git work tree $top and git does not track it (untracked or ignored, or a tracked directory, link or submodule of that name); track it there or move it outside every git repository ($doc)"
      else
        die "private values file $file is inside the git work tree $top, which is inside another git work tree that does not track it as a submodule; the file counts as untracked there; move it outside every git repository or track it ($doc)"
      fi
    fi
    [ "$top" != / ] || return 0
    prev="$top"
    dir="$(dirname "$top")"
    name="$(basename "$top")"
    kind=gitlink
  done
}

# require_keys "NAME ...": exits 2 unless the keyring (in CI, the environment) holds every key, in the order
# given. It is require_secret's presence check, which never reads a value and so never prompts. A single
# backend stops at its first missing key, as it always did. A combination checks every key and prints one
# line per missing one, in the form require_secret prints, before it exits 2: a user with neither key learns
# of both in one run. Each check runs in a subshell so that require_secret's exit ends only that check:
# status 2 is a missing key, any other status (an unusable login keychain) is final.
require_keys() {
  local name rc missing=0
  for name in $1; do
    if [ "$name" = AWS_SESSION_TOKEN ] && ! secret_present "$name"; then
      log "AWS_SESSION_TOKEN is required: drydock accepts only temporary credentials and refuses a long-lived IAM key; run aws sts get-session-token or assume a role first (docs/bedrock.md)"
    fi
    if [ "$combination" = 0 ]; then
      require_secret "$name"
      continue
    fi
    rc=0
    (require_secret "$name") || rc=$?
    case "$rc" in
      0) ;;
      2) missing=1 ;;
      *) exit "$rc" ;;
    esac
  done
  [ "$missing" = 0 ] || exit 2
}

# The preconditions, all before anything is changed, in this order: the Claude backend's checks first (so
# bedrock,openrouter on a workstation with no usable aws makes no keyring call at all), then the verified tools,
# the chart files and the kubeconfig, then (off CI) the lookup of each key Secret, then the presence of every key
# the run reads (the Claude backend's before OpenRouter's),
# then the CRDs, the release's values and Helm's dry run. The deployment files are judged before all of that:
# bedrock's with its other checks, the other selections' right after the Claude backend's.
wanted=""
case "$claude" in
  anthropic)
    wanted="ANTHROPIC_API_KEY"
    ;;
  bedrock)
    require_kind_platform
    if [ -n "${DRYDOCK_VALUES-}" ]; then
      split_values_list "$DRYDOCK_VALUES" docs/bedrock.md
    else
      VALUES_LIST=()
      accept_values_element "$REAL_HOME/.config/drydock/values.yaml" docs/bedrock.md
    fi
    check_deployment_files confidential docs/bedrock.md
    # In CI the three values must be in the environment. On a workstation there is no key to look for: aws derives
    # them when the Secret is written, and what can be refused without a network call is refused here.
    if secrets_from_env; then
      wanted="AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN"
    else
      bedrock_workstation_preflight
    fi
    ;;
esac
[ "$openrouter" = 0 ] || wanted="${wanted:+$wanted }OPENROUTER_API_KEY"
# Every file check of a selection without bedrock needs only git and the file system, so it runs here, before
# any tool, the kubeconfig (a read-only cluster call under existing and disposable), the keyring or the cluster.
if [ "$claude" != bedrock ]; then
  if [ -n "${DRYDOCK_VALUES-}" ]; then
    split_values_list "$DRYDOCK_VALUES" docs/openrouter.md
    check_deployment_files tracked docs/openrouter.md
  elif [ "$openrouter" = 1 ]; then
    # The profile is wiring only: with no deployment file there is no host and no model to install. Under bedrock
    # the private values file is required above, so bedrock,openrouter never gets here.
    log "error: the openrouter profile is wiring only and declares no host and no model; name a deployment file in DRYDOCK_VALUES, for example a copy of examples/openrouter-deployment.yaml (docs/openrouter.md)"
    exit 2
  fi
fi

# Verify tools, tracked chart files, and cluster enrollment/kubeconfig BEFORE consulting the keyring
# so an unenrolled or tampered target never triggers macOS security or Linux secret-tool.
KUBECTL="$(trusted_tool kubectl)"
HELM="$(trusted_tool helm)"
JQ="$(trusted_tool jq)"
check_chart_files
use_cluster_kubeconfig

# secret_exists NAME: whether the Secret is in the cluster, asked by name with -o name: kubectl receives the whole
# object and prints only the name, so this script never holds a value. A lookup that fails ends the run: read as
# "absent" it would ask the keyring, and as "present" it would skip a store.
# Any answer but this Secret's own name counts as absent, which is the path that stores the key.
secret_exists() {
  local found
  found="$(kubectl -n "$ns" get secret "$1" --ignore-not-found -o name)" ||
    die "could not look up the Secret $1 in $ns; nothing was changed"
  [ "$found" = "secret/$1" ]
}

# read_keys: the keys this run requires, reads and stores. kept_keys: the ones whose Secret is kept (off CI, without
# --rotate-keys). Every lookup is made before the first call to the keyring. The AWS credentials expire, so they are
# never looked up.
read_keys=""
kept_keys=""
for name in $wanted; do
  case "$name" in
    ANTHROPIC_API_KEY) secret="anthropic-api-key" ;;
    OPENROUTER_API_KEY) secret="openrouter-api-key" ;;
    *) secret="" ;;
  esac
  if [ -n "$secret" ] && [ "$rotate_keys" = 0 ] && ! secrets_from_env && secret_exists "$secret"; then
    kept_keys="${kept_keys:+$kept_keys }$name:$secret"
  else
    read_keys="${read_keys:+$read_keys }$name"
  fi
done
unset name secret

require_keys "$read_keys"

# The values files: the profile files, then the deployment files (see the header).
values_args=()
if [ "$openrouter" = 1 ]; then
  values_args+=(-f "$ROOT/charts/drydock/profiles/openrouter.yaml")
fi
if [ "$claude_named" = 1 ]; then
  values_args+=(-f "$ROOT/charts/drydock/profiles/$claude.yaml")
fi
if [ "${#DEPLOYMENT_FILES[@]}" -gt 0 ]; then
  for file in "${DEPLOYMENT_FILES[@]}"; do
    values_args+=(-f "$file")
  done
  unset file
  log "applying the deployment file${DEPLOYMENT_FILES[1]+s} after the profile files, the last one winning: ${DEPLOYMENT_FILES[*]}"
else
  log "no deployment file (DRYDOCK_VALUES is not set): installing the chart defaults for $profile"
fi

# Helm already refuses a missing CRD, but with a bare "no matches for kind"; name the cause instead.
missing=""
for crd in $crds; do
  kubectl get crd "$crd" >/dev/null 2>&1 || missing="$missing $crd"
done
[ -z "$missing" ] || die "missing CRDs:$missing; run make install and make gateway first"

# The release's user-supplied values (helm get values, without --all) are read once, into $release_values: the
# carry takes two keys from them and the log of what left the release takes the models and agents. The values can
# hold a region and model IDs: they stay in this shell variable, go to jq on its standard input, and Helm's
# stderr goes to a file in the private directory, which nothing prints. A first install has no release (Helm's
# whole stderr is one line that ends in "release: not found", alone or after a "...: " prefix; the phrase in the
# middle of a line, or on a line of a longer message, is not that): no values, no carry. Any other failure of
# Helm, an empty answer or a failure of jq ends the run before anything is changed.
release_values=""
err="$SCRATCH_HOME/helm-get-values.err"
if release_values="$(helm get values drydock -n "$ns" -o json 2>"$err")"; then
  [ -n "$release_values" ] || die "could not read the values of the drydock release in $ns (an empty answer); nothing was changed"
else
  release_values=""
  awk 'NR == 1 && /(^|: )release: not found$/ { ok = 1 } END { exit !(ok && NR == 1) }' "$err" ||
    die "could not read the values of the drydock release in $ns; nothing was changed"
fi
# The carry: orchestration (hack/local-gateway.sh) without decisionModel, which a profile or a deployment file
# declares and a carried name could point at a model the new values do not hold, and without
# privateRepositories, which the deployment files hold whole (Helm merges maps, so a carried repository would
# stay allowed after it left the file), and subscription (hack/subscription-image.sh). Empty objects are
# dropped; with nothing left there is no carry file.
if [ -n "$release_values" ]; then
  # shellcheck disable=SC2016 # a jq program, not a shell expansion
  carry="$(printf '%s' "$release_values" | jq -c '
    def obj: if type == "object" then . else {} end;
    {orchestration: ((.orchestration | obj) | del(.decisionModel, .privateRepositories)), subscription: (.subscription | obj)}
    | with_entries(select(.value != {}))
  ')" || die "could not read the values of the drydock release in $ns; nothing was changed"
  if [ "$carry" != "{}" ]; then
    printf '%s\n' "$carry" >"$SCRATCH_HOME/carry.json"
    values_args=(-f "$SCRATCH_HOME/carry.json" "${values_args[@]}")
    # Say what is carried, by key name only (each checked against a plain key pattern, never a value): a key a
    # deployment file wrote once stays in orchestration until make orchestration changes it, and this makes it visible.
    # shellcheck disable=SC2016 # a jq program, not a shell expansion
    carried="$(printf '%s' "$carry" | jq -r '
      to_entries | map(.key + " (" + (.value | keys | map(select(test("\\A[A-Za-z][A-Za-z0-9_-]{0,62}\\z"))) | join(" ")) + ")") | join(", ")
    ')" || die "could not read the values of the drydock release in $ns; nothing was changed"
    log "carrying from the release, which make orchestration and make subscription-image own: $carried"
    unset carried
  fi
  unset carry
fi

# Before the keyring is read or anything is changed, Helm says offline what these values come to. The output
# can hold a region and model IDs, so it stays in a variable. A refusal (the schema, a template) ends the run
# with Helm's own message, printed as it is: a schema error can echo a malformed value (`'X' does not match
# pattern`), as a failed helm upgrade could before.
err="$SCRATCH_HOME/helm-dry-run.err"
dry_run="$(helm install drydock "$ROOT/charts/drydock" --namespace "$ns" --dry-run=client -o json "${values_args[@]}" 2>"$err")" || {
  log "error: helm refuses the values of this run (helm said:)"
  head -c 4000 "$err" >&2 || true
  die "the values of this run were refused; nothing was changed"
}
# What the rest of the script needs, with no name written in it: .chart.values * .config is the chart's defaults
# under the user values (jq's recursive merge standing in for Helm's own; a model set to null is gone). One
# line each: "model NAME" (every key that is not null), "agent NAME", "decisions" (some model has api:
# decisions), "gateway" (orchestration.enabled is true), "type T" (the type of the provider that serves a model), "secret NAME" (the secretRef.name of a
# selfhosted provider that serves a model) and "!" or "!secret" for a name or a type that is not a plain one,
# which jq refused to print. A model that an agent sets reasoningEffort max on, or lists max
# for in allowedEfforts, also has the gateway model "NAME.max", which the chart renders beside it, so that is a
# "model" line too. The "agent" lines are sorted by name.
# shellcheck disable=SC2016 # a jq program, not a shell expansion
facts="$(printf '%s' "$dry_run" | jq -r '
  def dns: type == "string" and length <= 63 and test("\\A[a-z0-9]([-a-z0-9]*[a-z0-9])?\\z");
  def subdomain: type == "string" and length <= 253 and test("\\A[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*\\z");
  def obj: if type == "object" then . else {} end;
  def live: to_entries | map(select(.value | type == "object"));
  ((.chart.values | obj) * (.config | obj)) as $v
  | ($v.providers | obj) as $providers
  | ($v.models | obj | live) as $models
  | ($v.agents | obj | live) as $agents
  | ($models[] | if (.key | dns) then "model " + .key else "!" end),
    ([$agents[] | .value.models | arrays | .[0] | objects
        | select(.reasoningEffort == "max" or any(.allowedEfforts | arrays | .[]; . == "max")) | .use]
      | unique[] | if dns then "model " + . + ".max" else "!" end),
    ($models[] | select(.value.api == "decisions") | "decisions"),
    (if ($v.orchestration | obj | .enabled) == true then "gateway" else empty end),
    ($models[] | ($providers[.value.provider | if type == "string" then . else "" end] | obj | .type) as $t
      | if ($t | type) == "string" and ($t | test("\\A[a-z]+\\z")) then "type " + $t else "!" end),
    ($models[] | ($providers[.value.provider | if type == "string" then . else "" end] | obj)
      | select(.type == "selfhosted" and .secretRef != null)
      | (.secretRef | obj | .name) as $n | if ($n | subdomain) then "secret " + $n else "!secret" end),
    ($agents | sort_by(.key)[] | if (.key | dns) then "agent " + .key else "!" end)
' | awk '!seen[$0]++')" || die "could not read the values Helm computed; nothing was changed"
wait_models=""
new_agents=""
has_decisions=0
has_gateway=0
mock_served=0
selfhosted_served=0
key_secrets=""
while IFS= read -r line; do
  case "$line" in
    "model "*) wait_models="$wait_models ${line#model }" ;;
    "agent "*) new_agents="$new_agents ${line#agent }" ;;
    decisions) has_decisions=1 ;;
    gateway) has_gateway=1 ;;
    "type mock") mock_served=1 ;;
    "type selfhosted")
      if [ "${DRYDOCK_PLATFORM:-kind}" = disposable ]; then
        log "error: DRYDOCK_PLATFORM=disposable is mock-only and the values of this run serve models through provider type selfhosted; remove its models from the deployment file; nothing was changed"
        exit 2
      fi
      selfhosted_served=1
      ;;
    "secret "*) key_secrets="$key_secrets ${line#secret }" ;;
    "type "*)
      # Every provider type is mock or a backend the selection names: a selection without openrouter leaves
      # nothing that bills its key, whatever file declared it.
      case "$seen" in
        *",${line#type },"*) ;;
        *)
          log "error: the values of this run serve models through provider type ${line#type }, which the selection $profile does not name; add ${line#type } to INFERENCE_PROFILE or remove its models from the deployment file; nothing was changed"
          exit 2
          ;;
      esac
      ;;
    "!") die "the values of this run hold a model, an agent or a provider type whose name is not a plain one (lowercase letters, digits and -, at most 63 characters); nothing was changed" ;;
    "!secret") die "the values of this run hold a selfhosted provider whose secretRef.name is not the name of a Secret; nothing was changed" ;;
  esac
done <<<"$facts"

# The key Secret of a selfhosted provider is the operator's own: no store below writes it, and a missing one
# would show only after the upgrade. Each is looked up by its name alone (-o name, which prints no data)
# before anything is changed.
absent=0
for name in $key_secrets; do
  found="$(kubectl -n "$ns" get secret "$name" --ignore-not-found -o name)" ||
    die "could not look up the Secret $name in $ns; nothing was changed"
  if [ -z "$found" ]; then
    log "error: the Secret $name, which a selfhosted provider names, does not exist in namespace $ns; create it (docs/selfhosted.md, Store the key); nothing was changed"
    absent=1
  fi
done
unset name found
[ "$absent" = 0 ] || exit 2

# agent_state: one line for each Agent, AgentTemplate and ModelConfig of kagent, fields separated by '|': kind,
# name, uid, generation, observedGeneration, desiredRevision, latestSuccessfulRevision, the Ready status and the
# name of a template's model. These fields are all the script sees: no prompt and no other part of a spec.
agent_state() {
  kubectl -n kagent get agents.api.kagent.dev,agenttemplates.api.kagent.dev,modelconfigs.api.kagent.dev \
    --ignore-not-found --request-timeout=30s \
    -o 'jsonpath={range .items[*]}{.kind}|{.metadata.name}|{.metadata.uid}|{.metadata.generation}|{.status.observedGeneration}|{.status.desiredRevision}|{.status.latestSuccessfulRevision}|{.status.conditions[?(@.type=="Ready")].status}|{.spec.modelConfig.name}{"\n"}{end}'
}

# What the agents are made of now, to tell after the upgrade which of them it changed. On a first install the
# kinds may not exist yet, which is an empty answer.
before=""
if [ -n "$new_agents" ]; then
  err="$SCRATCH_HOME/agent-state.err"
  if ! before="$(agent_state 2>"$err")"; then
    case "$(cat "$err")" in
      *"doesn't have a resource type"*) before="" ;;
      *)
        cat "$err" >&2
        die "could not read the agents in kagent before the upgrade (kubectl's message is above); nothing was changed"
        ;;
    esac
  fi
fi

# The release needs its namespace before Helm can store its record, and the Secret must exist before
# the models that reference it. The chart itself renders no Namespace.
kubectl apply --server-side -f - <<NAMESPACE
apiVersion: v1
kind: Namespace
metadata:
  name: $ns
NAMESPACE

# store_failed SECRET STATUS: a store that fails stops the run here, before Helm, with the exit status of the
# store. The release is as it was, and so is the Secret that failed (put-secret.sh says "nothing changed" of
# it, so this line says the same of the same Secret instead of leaving the two to read as a contradiction).
# A Secret an earlier store of this run wrote was rewritten with its key's current value, which is what a
# re-run is documented to do, and the line names it as the one that was.
stored=""
store_failed() {
  log "error: storing the Secret $1 failed; that Secret was not changed and the Helm release was not changed${stored:+; rewritten earlier in this run with the current value of its key: $stored}"
  exit "$2"
}

# A kept Secret is never skipped silently: one line for each, with the way to replace its key. A run that read
# apply.env is repeated with no selection: with one, its deployment files would be left out.
rotate="$profile"
[ "$saved" = 0 ] || rotate="with no selection, so that $SAVED_APPLY is read again, and"
for name in $kept_keys; do
  log "keeping the existing Secret ${name#*:} in $ns: ${name%%:*} is not read from the keyring. To replace the key, store the new one with hack/secret.sh set ${name%%:*}, then run hack/profile.sh --rotate-keys $rotate with the same DRYDOCK_* settings as this run (on a server that nobody sits at, see docs/deployment.md)"
done
unset name rotate

# Off CI each key is one read of the keyring, and on macOS one keychain prompt that looks like the others:
# say which keys are read, in order, and how many prompts to expect, so a further one is known to be one to deny.
if [ -n "$read_keys" ] && ! secrets_from_env; then
  prompts=0
  for name in $read_keys; do
    prompts=$((prompts + 1))
  done
  unset name
  plural=s
  [ "$prompts" -ne 1 ] || plural=""
  log "reading ${read_keys// /, } from the keyring, one read each in that order: expect $prompts keychain prompt$plural (Allow each, never Always Allow; the Secret Service on Linux normally shows none); deny any beyond that count"
fi

# reads_key NAME: whether this run reads NAME, and so stores its Secret.
reads_key() {
  case " $read_keys " in
    *" $1 "*) return 0 ;;
  esac
  return 1
}

# One store per live backend whose Secret is not kept, the Claude backend first.
case "$claude" in
  anthropic)
    if reads_key ANTHROPIC_API_KEY; then
      with_secrets "ANTHROPIC_API_KEY" "$ROOT/profiles/secrets/k8s/put-secret.sh" "$ns" anthropic-api-key Authorization ANTHROPIC_API_KEY || store_failed anthropic-api-key "$?"
      stored="anthropic-api-key"
    fi
    ;;
  bedrock)
    (
      export AWS_CREDENTIAL_EXPIRATION="${AWS_CREDENTIAL_EXPIRATION:-}"
      [ -z "${AWS_PROFILE+x}" ] || export AWS_PROFILE
      with_secrets "AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN" "$ROOT/profiles/secrets/k8s/put-aws-secret.sh" "$ns" bedrock-credentials
    ) || store_failed bedrock-credentials "$?"
    stored="bedrock-credentials"
    ;;
esac
if reads_key OPENROUTER_API_KEY; then
  with_secrets "OPENROUTER_API_KEY" "$ROOT/profiles/secrets/k8s/put-secret.sh" "$ns" openrouter-api-key Authorization OPENROUTER_API_KEY || store_failed openrouter-api-key "$?"
  stored="${stored:+$stored }openrouter-api-key"
fi

# --force-conflicts: the chart is the source of truth. --reset-values: the release holds what this run
# declares and the two carried keys (orchestration and subscription, which hack/local-gateway.sh and
# hack/subscription-image.sh own), and nothing else.
# No --wait: Helm's readiness watcher does not read AgentgatewayModel conditions; the waits below do.
log "installing the drydock chart with profile $profile"
helm upgrade --install drydock "$ROOT/charts/drydock" --namespace "$ns" \
  --server-side=true --force-conflicts --reset-values \
  "${values_args[@]}" || die "helm upgrade failed"

# An AgentgatewayModel the values do not declare (left by a failed upgrade, whose delete set comes from the
# last deployed manifest, or applied by hand) still routes whatever it names, with the stored key: an error,
# whatever its provider.
# One that is being deleted (it has a deletionTimestamp) is on its way out, but a finalizer can hold it with its
# spec still routing. It is waited for, listing again every STRAY_POLL_SECONDS for up to STRAY_WAIT_SECONDS, and
# reported only if it is still there when that time is up. The wait runs even when a stray that is not being
# deleted is already certain, so what is said of a held model is true whenever it is said; the plain stray is
# reported after the wait.
STRAY_WAIT_SECONDS=30
STRAY_POLL_SECONDS=2
stray_deadline=$((SECONDS + STRAY_WAIT_SECONDS))
while :; do
  present="$(kubectl -n "$ns" get agentgatewaymodel -o 'jsonpath={range .items[*]}{.metadata.name}{"\t"}{.metadata.deletionTimestamp}{"\n"}{end}')" || die "could not list the AgentgatewayModels in $ns"
  stray=""
  held=""
  while IFS=$'\t' read -r name deleting; do
    [ -n "$name" ] || continue
    case "$wait_models " in
      *" $name "*) continue ;;
    esac
    if [ -n "$deleting" ]; then
      held="$held $(printf '%q' "$name")"
    else
      stray="$stray $(printf '%q' "$name")"
    fi
  done <<<"$present"
  if [ -z "$held" ] || [ "$SECONDS" -ge "$stray_deadline" ]; then
    break
  fi
  log "waiting for AgentgatewayModels that are being deleted:$held"
  sleep "$STRAY_POLL_SECONDS"
done
# Plain strays keep deleting as the remedy. A model still held after the wait has been deleted already: another
# delete does nothing, so it is named apart, with no command, and the run still fails.
if [ -n "$stray" ]; then
  log "error: AgentgatewayModels that the values of this run do not declare are installed after the upgrade, so requests to them still reach their provider:$stray; delete them with: kubectl -n $ns delete agentgatewaymodel$stray"
fi
if [ -n "$held" ]; then
  log "error: AgentgatewayModels that the values of this run do not declare are being deleted but still installed after ${STRAY_WAIT_SECONDS}s, held by a finalizer or the controller that owns it, so requests to them still reach their provider:$held; deleting them again changes nothing: find what holds them (kubectl -n $ns get agentgatewaymodel -o yaml, under metadata.finalizers) and fix that"
fi
[ -z "$stray$held" ] || exit 1

# What left the release since the last apply: the models and agents its user values declared that this run's
# do not. Only names that jq checked are printed.
if [ -n "$release_values" ]; then
  # shellcheck disable=SC2016 # a jq program, not a shell expansion
  gone="$(printf '%s' "$release_values" | jq -r --arg models "$wait_models" --arg agents "$new_agents" '
    def dns: type == "string" and length <= 63 and test("\\A[a-z0-9]([-a-z0-9]*[a-z0-9])?\\z");
    def obj: if type == "object" then . else {} end;
    def gone($new): obj | to_entries | map(select(.value | type == "object") | .key | select(dns)) - ($new | split(" "));
    (.models | gone($models)) as $m | (.agents | gone($agents)) as $a
    | (if ($m | length) > 0 then "models: " + ($m | join(" ")) else empty end),
      (if ($a | length) > 0 then "agents: " + ($a | join(" ")) else empty end)
  ')" || die "could not compare the values of the release with this run's"
  while IFS= read -r line; do
    [ -z "$line" ] || log "removed since the last apply, which the values of this run no longer declare, $line"
  done <<<"$gone"
fi

# The Gateway's data plane is created by the controller; wait for it to appear.
i=0
until kubectl -n "$ns" get deployment/inference-gateway >/dev/null 2>&1; do
  i=$((i + 1))
  [ "$i" -le 60 ] || die "deployment/inference-gateway was not created within 120s"
  sleep 2
done
kubectl -n "$ns" rollout status deployment/inference-gateway --timeout=300s
# The mock-llm Deployment exists when some model is served by a provider of type mock, and only then.
if [ "$mock_served" = 1 ]; then
  kubectl -n "$ns" rollout status deployment/mock-llm --timeout=300s
fi

# Wait for the Gateway controller to reconcile the latest spec before checking its Service.
gateway_programmed() {
  local gw_state gen status obs
  gw_state="$(kubectl -n "$ns" get gateway inference-gateway \
    -o jsonpath="{.metadata.generation} {.status.conditions[?(@.type=='Programmed')].status} {.status.conditions[?(@.type=='Programmed')].observedGeneration}" 2>/dev/null || true)"
  read -r gen status obs <<<"$gw_state"
  [[ "$gen" =~ ^[1-9][0-9]*$ ]] && [ "$status" = True ] && [ "$obs" = "$gen" ]
}

deadline=$((SECONDS + 120))
until gateway_programmed; do
  if [ "$SECONDS" -ge "$deadline" ]; then
    kubectl -n "$ns" get gateway inference-gateway -o yaml >&2 || true
    die "gateway/inference-gateway did not report Programmed=True at current generation within 120s"
  fi
  sleep 2
done

# Fail loudly if agentgateway does not expose the Service the ModelConfigs use, or exposes it outside the cluster.
if ! svc_info="$(kubectl -n "$ns" get svc inference-gateway \
  -o jsonpath='{.spec.type}{"\n"}{.spec.ports[*].port}{"\n"}{.spec.externalIPs[*]}{"\n"}END' 2>/dev/null)"; then
  log "services in $ns:"
  kubectl -n "$ns" get svc >&2 || true
  die "failed to read svc/inference-gateway"
fi
svc_type=""
ports=""
external_ips=""
svc_end=""
{
  IFS= read -r svc_type
  IFS= read -r ports
  IFS= read -r external_ips
  IFS= read -r svc_end
} <<<"$svc_info" || true
if [ "$svc_end" != END ]; then
  log "services in $ns:"
  kubectl -n "$ns" get svc >&2 || true
  die "unexpected svc/inference-gateway output"
fi
case " $ports " in
  *" 8080 "*) ;;
  *)
    log "services in $ns:"
    kubectl -n "$ns" get svc >&2 || true
    die "svc/inference-gateway is missing or does not expose port 8080 (ports: ${ports:-none})"
    ;;
esac
# The decision models' parentRefs name the gateway's `decisions` listener (port 8081), so the Service must expose it
# while one exists.
if [ "$has_decisions" = 1 ]; then
  case " $ports " in
    *" 8081 "*) ;;
    *)
      log "services in $ns:"
      kubectl -n "$ns" get svc >&2 || true
      die "svc/inference-gateway does not expose port 8081, which the decision models (provider Custom) need (ports: ${ports:-none})"
      ;;
  esac
fi
if [ "$svc_type" != ClusterIP ]; then
  log "services in $ns:"
  kubectl -n "$ns" get svc >&2 || true
  die "svc/inference-gateway must be type ClusterIP (got: ${svc_type:-none})"
fi
if [ -n "$external_ips" ]; then
  log "services in $ns:"
  kubectl -n "$ns" get svc >&2 || true
  die "svc/inference-gateway must not set externalIPs (got: $external_ips)"
fi

model_condition() {
  kubectl -n "$ns" get agentgatewaymodel "$1" \
    -o jsonpath="{.status.parents[*].conditions[?(@.type=='$2')].status}" 2>/dev/null || true
}

deadline=$((SECONDS + 120))
for m in $wait_models; do
  for cond in Accepted ResolvedRefs; do
    until [ "$(model_condition "$m" "$cond")" = True ]; do
      if [ "$SECONDS" -ge "$deadline" ]; then
        kubectl -n "$ns" get agentgatewaymodel "$m" -o yaml >&2 || true
        die "agentgatewaymodel/$m did not report $cond=True within 120s"
      fi
      sleep 2
    done
  done
done
[ "$selfhosted_served" = 0 ] || log "the self-hosted endpoint was not called: the gateway accepted its models, so a wrong address or key is not reported here"

# A dry run with no chart values says nothing about the agents or the gateway: an error, never a run with neither.
printf '%s' "$dry_run" | jq -e '.chart.values | objects' >/dev/null 2>&1 ||
  die "could not read the agents of this run from the values Helm computed; the release has been upgraded, and no agent was waited for"
if [ "$has_gateway" = 1 ]; then
  rebuild=""
  [ "${DRYDOCK_PLATFORM:-kind}" != kind ] || rebuild="; make orchestration rebuilds it"
  kubectl -n kagent rollout status deployment/orchestration-filter --timeout=300s ||
    die "the release has been upgraded, but deployment/orchestration-filter in kagent did not finish rolling out, so no agent was waited for$rebuild"
fi

# state_line STATE KIND NAME: the line of agent_state's answer STATE for that object, or nothing.
state_line() {
  local line
  while IFS= read -r line; do
    case "$line" in
      "$2|$3|"*)
        printf '%s\n' "$line"
        return 0
        ;;
    esac
  done <<<"$1"
}

# definition STATE NAME: what the agent NAME is made of in STATE: its AgentTemplate's uid and generation, the
# model that one names and that ModelConfig's uid and generation.
definition() {
  local uid="" generation="" model="" model_uid="" model_generation=""
  IFS='|' read -r _ _ uid generation _ _ _ _ model <<<"$(state_line "$1" AgentTemplate "$2")"
  IFS='|' read -r _ _ model_uid model_generation _ <<<"$(state_line "$1" ModelConfig "$model")"
  printf '%s\n' "$uid $generation $model $model_uid $model_generation"
}

# judge_agent NAME: sets reason to why the agent in $state is not ready on what this run installed, or to "", and
# only_revision to 1 when a new revision is all it lacks. The order is that of e2eguard.AgentNotReady.
judge_agent() {
  local uid="" generation="" observed="" desired="" latest="" ready="" old_uid="" old_desired="" earlier=0
  reason=""
  only_revision=0
  IFS='|' read -r _ _ uid generation observed desired latest ready _ <<<"$(state_line "$state" Agent "$1")"
  if [ -z "$uid" ]; then
    reason="does not exist"
    return 0
  fi
  IFS='|' read -r _ _ old_uid _ _ old_desired _ <<<"$(state_line "$before" Agent "$1")"
  if [ "$uid" = "$old_uid" ] && [ "$desired" = "$old_desired" ] &&
    [ "$(definition "$before" "$1")" != "$(definition "$state" "$1")" ]; then
    earlier=1
  fi
  if [ "$observed" != "$generation" ] || [ -z "$desired" ]; then
    reason="not prepared yet"
  elif [ "$earlier" = 1 ]; then
    reason="still on the earlier version"
    if [ "$latest" = "$desired" ] && [ "$ready" = True ]; then
      only_revision=1
    fi
  elif [ "$latest" != "$desired" ]; then
    reason="not prepared yet"
  elif [ "$ready" != True ]; then
    reason="not Ready"
  fi
}

# Every declared agent, until each is ready on what this run installed. A failed read is tried again.
AGENT_WAIT_SECONDS=600
AGENT_UNCHANGED_SECONDS=60
AGENT_POLL_SECONDS=5
if [ -n "$new_agents" ]; then
  err="$SCRATCH_HOME/agent-state.err"
  started=$SECONDS
  pending="$new_agents"
  missing=""
  told=0
  while :; do
    if state="$(agent_state 2>"$err")"; then
      pending_next=""
      missing=""
      for name in $pending; do
        judge_agent "$name"
        [ -n "$reason" ] || continue
        if [ "$only_revision" = 1 ] && [ $((SECONDS - started)) -ge "$AGENT_UNCHANGED_SECONDS" ]; then
          log "agent $name: its definition changed and kagent made no new revision for it in ${AGENT_UNCHANGED_SECONDS}s, so this run does not wait for one"
          continue
        fi
        pending_next="$pending_next $name"
        missing="$missing${missing:+, }$name ($reason)"
      done
      pending="$pending_next"
      [ -n "$pending" ] || break
      [ "$told" = 1 ] || log "waiting for these agents, up to ${AGENT_WAIT_SECONDS}s: $missing"
      told=1
    fi
    if [ $((SECONDS - started)) -ge "$AGENT_WAIT_SECONDS" ]; then
      if [ -z "$missing" ]; then
        cat "$err" >&2
        die "the release has been upgraded, but the agents could not be read in ${AGENT_WAIT_SECONDS}s; see kubectl -n kagent get agent"
      fi
      die "the release has been upgraded, but these agents are not Ready on it after ${AGENT_WAIT_SECONDS}s: $missing; see kubectl -n kagent get agent"
    fi
    sleep "$AGENT_POLL_SECONDS"
  done
fi
if [ "$has_gateway" = 0 ]; then
  log "the orchestration gateway is not installed, so no caller can reach an agent yet; make orchestration installs it on local kind, and docs/orchestrator.md has the steps for another cluster"
elif [ -z "$new_agents" ]; then
  log "the gateway is installed, and the values of this run declare no agent to call"
else
  log "agents that callers can reach:$new_agents"
  # hack/task.sh works on kind only.
  if [ "${DRYDOCK_PLATFORM:-kind}" = kind ]; then
    log "call one with hack/task.sh --agent <name> \"<task>\", or over A2A at the path /agents/kagent/<name>"
  else
    log "call one over A2A at the path /agents/kagent/<name>"
  fi
  log "in Claude Code, Codex or another MCP client, ask for an agent by name or describe the task; to connect one, see docs/orchestrator.md"
fi
case "$profile" in
  bedrock) log "profile bedrock ready; requests to these models are billed to the AWS account whose credentials you supplied" ;;
  openrouter) log "profile openrouter ready; requests to its OpenRouter models are billed to the account whose key you stored" ;;
  anthropic,openrouter) log "profile anthropic,openrouter ready; requests to the Claude models are billed to the Anthropic account and requests to the OpenRouter models to the OpenRouter account whose keys you stored" ;;
  bedrock,openrouter) log "profile bedrock,openrouter ready; requests to the Claude models are billed to the AWS account whose credentials you supplied and requests to the OpenRouter models to the OpenRouter account whose key you stored" ;;
  *) log "profile $profile ready" ;;
esac
