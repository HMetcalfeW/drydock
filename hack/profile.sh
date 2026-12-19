#!/bin/bash -p
# Usage: profile.sh mock|anthropic|bedrock|openrouter|anthropic,openrouter|bedrock,openrouter
# Installs drydock's own resources with the Helm chart at charts/drydock, using the profile's overlay
# (charts/drydock/profiles/<profile>.yaml). Re-running it reverts out-of-band edits and prunes what
# the profile no longer renders, so switching to anthropic removes mock-llm.
# The argument is a selection: a comma-separated set of backends, in any order (openrouter,anthropic is
# anthropic,openrouter; the logs spell it with the Claude backend first). mock, anthropic and bedrock are the
# Claude backends: each serves all three claude-* names and a selection names at most one. openrouter is
# additive: it brings its own models. With no Claude backend named (openrouter alone) the claude-* names are
# the mock's. Refused with exit 2, before the keyring, a values file or the cluster is touched: anything
# outside [a-z,], an unknown, repeated or empty name (the usage line), two Claude backends, and
# mock,openrouter (openrouter alone is that state). bedrock,openrouter is accepted and runs only where
# bedrock does.
# The values files go to Helm in this order, and the order is load-bearing: openrouter.yaml, then the Claude
# backend's file, then the private file. openrouter.yaml pins the claude-* names to the mock and moves the
# sample agent to an OpenRouter model, so applied first the Claude backend's file overrides both, which is the
# combination; applied alone it is the openrouter profile as it has always been. The reverse order would
# install the plain openrouter profile and report success. A single selection gets the one file it always did.
# The bedrock profile also needs the private values file (docs/bedrock.md): $DRYDOCK_VALUES, else
# <your home directory>/.config/drydock/values.yaml (the home directory of the password database;
# XDG_CONFIG_HOME is ignored). The file must be yours, not a link, not writable by others. It must exist and must be outside the repository and outside every git
# work tree. mock and anthropic never read it. The bedrock profile runs only in CI for now
# (refuse_bedrock_on_workstation): the AWS session credentials come from the CI environment and are stored
# by profiles/secrets/k8s/put-aws-secret.sh. Anywhere else it exits 2 before it reads anything.
# The openrouter profile (docs/openrouter.md) reads OPENROUTER_API_KEY from the keyring and stores it as the
# Secret openrouter-api-key. It reads a private values file only when DRYDOCK_VALUES is set and not empty,
# under the same rules as bedrock's, and never from a default path: a bedrock file in ~/.config/drydock
# must not be merged into it. Under bedrock,openrouter one file serves both (bedrock's rules). Alone, the
# profile pins the claude-* names to the mock, so what it installs besides them is the OpenRouter models;
# the cluster is asked which exist and each is awaited. A model that bills the OpenRouter key is one with
# provider Openrouter, or one that reads the Secret openrouter-api-key whatever its provider. A decision model
# (docs/openrouter.md, "Decision model") is provider Custom, and its Secret name is the overlay's to choose,
# so the cluster is asked for every provider Custom model too, whatever Secret it uses.
# A decision model is served exactly when the selection includes mock or openrouter: both declare jev-1-14,
# and anthropic.yaml and bedrock.yaml say nothing of it, so under anthropic,openrouter and bedrock,openrouter
# it stays, and it is one of the OpenRouter models. Every selection without openrouter removes the OpenRouter
# and decision models a former run left installed (--set models.<name>=null: --reset-then-reuse-values keeps a
# model key until something nulls it), so switching away stops requests that bill a live key. A model that a
# selected profile file itself declares under models: is left to that file, which repoints it (the mock profile
# repoints jev-1-14 to the mock), because a --set would override the file. Under anthropic or bedrock alone no
# file declares the decision model, so it goes, and orchestration.decisionModel is set to null with it. The
# null removes only a key the reused release values hold, so after the upgrade the cluster is asked again: any
# model that bills the OpenRouter key (one a failed openrouter upgrade left, or one applied out of band) is an
# error, and so is a decision model no selected file declares. The decision models a file declares are awaited
# like the claude-* ones. While one exists svc/inference-gateway must also expose port 8081, the listener the
# decision models' parentRefs name (the `decisions` listener). Secrets are never deleted.
# Each live backend's key is stored as its own Secret, the Claude backend's first, by its own run of
# put-secret.sh (or put-aws-secret.sh), after the Namespace and before Helm. This script holds no value:
# each reads its key from the keyring, one read per key per run, so anthropic,openrouter makes two keychain
# prompts on macOS, which look the same; off CI the script says before the first read which keys and how
# many prompts to expect. A store that fails stops the run before Helm: the release and the Secret that failed
# are unchanged, and a Secret stored earlier in the run was only rewritten with the keyring's current value.
# A key missing from the keyring is found before any read (a presence check never prompts): a single backend
# names its first missing key, and a combination names every missing key, then exits 2.
# The environment holds secrets (ANTHROPIC_API_KEY, OPENROUTER_API_KEY, the AWS session credentials), so the script
# re-executes itself once under env -i (clean_env) keeping only the variables above, PATH is the system
# directories, and kubectl and helm are the binaries make tools verified (trusted_tool): .bin is
# ignored by git and anything can sit in it. The re-executed script makes the secrets (marked with ! in
# the clean_env list) shell variables that no child process receives, as its first step: it has started
# no process by then, git included (a global git config with trace2.envVars would write an exported
# secret to a file). After that every child, git and kubectl and helm included, runs with HOME set to a
# fresh empty directory, so no file under the user's home steers it. Only put-secret.sh and
# put-aws-secret.sh receive a secret, and they take it on stdin. Every tool reaches the cluster through a
# kubeconfig the script generates (use_cluster_kubeconfig), not .kube/config, and the chart is refused
# when charts/drydock holds a file git does not track (check_chart_files): helm renders every file in
# that directory.
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_VALUES @ANTHROPIC_API_KEY @OPENROUTER_API_KEY @AWS_ACCESS_KEY_ID @AWS_SECRET_ACCESS_KEY @AWS_SESSION_TOKEN !AWS_CREDENTIAL_EXPIRATION" "$@"

usage() {
  echo "usage: profile.sh mock|anthropic|bedrock|openrouter|anthropic,openrouter|bedrock,openrouter" >&2
  exit 2
}

# The selection is checked against a closed pattern before it is split: only lowercase letters and commas,
# no empty element (a leading, trailing or doubled comma), then each name is one of the four and none repeats.
# What follows is read from three facts only: the Claude backend ($claude, mock when none is named, and
# $claude_named), and $openrouter. No part of the argument reaches Helm except as one of four fixed file names.
[ "$#" -eq 1 ] || usage
selection="$1"
case "$selection" in
  "" | *[!a-z,]* | ,* | *, | *,,*) usage ;;
esac
seen=","
rest="$selection,"
while [ -n "$rest" ]; do
  name="${rest%%,*}"
  rest="${rest#*,}"
  case "$name" in
    mock | anthropic | bedrock | openrouter) ;;
    *) usage ;;
  esac
  case "$seen" in *",$name,"*) usage ;; esac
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
  log "error: the selection names more than one Claude backend ($claude_list); they both serve the Claude names (claude-opus-5-5, claude-sonnet-5-5 and claude-haiku-5-5), and a selection names at most one of mock, anthropic and bedrock"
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
# A combination is a Claude backend named together with openrouter: the selections that need two keys.
combination=0
if [ "$claude_named" = 1 ] && [ "$openrouter" = 1 ]; then
  combination=1
fi

ns=drydock-inference

# kubectl and helm run as the verified binaries, resolved below before any secret is used.
kubectl() {
  "$KUBECTL" "$@"
}
helm() {
  "$HELM" "$@"
}
models="claude-opus-5-5 claude-sonnet-5-5 claude-haiku-5-5"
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

# check_private_values FILE DOC: exits unless FILE exists and neither it nor what it links to is inside
# the repository, so a file with a region and model IDs cannot be committed by accident. DOC is the
# document the messages point to (docs/bedrock.md or docs/openrouter.md).
check_private_values() {
  local file="$1" doc="$2" target
  # An absolute path only: helm reads - as stdin and scheme://... through a getter, and a relative one
  # would mean one thing here and another to a tool started elsewhere.
  case "$file" in
    /*) ;;
    *)
      log "error: the private values file must be an absolute path to a file, not '$file' (set DRYDOCK_VALUES to one; $doc)"
      exit 2
      ;;
  esac
  [ -f "$file" ] || die "private values file $file does not exist; create it as described in $doc"
  ROOT_ID="$(file_id "$ROOT")"
  target="$(resolve_path "$file")" || die "cannot resolve private values file $file"
  PRIVATE_VALUES="$target"
  ! inside_repo "$(dirname "$file")" || die "private values file $file is inside the repository; keep it outside ($doc)"
  ! inside_repo "$(dirname "$target")" || die "private values file $file resolves to $target, inside the repository; keep it outside ($doc)"
  if ! command -v git >/dev/null 2>&1; then
    log "warning: git not found, so the check that the private values file is outside every git work tree was skipped (the repository check ran)"
    return 0
  fi
  refuse_git_work_tree "$file" "$(dirname "$file")" "$doc"
  refuse_git_work_tree "$target" "$(dirname "$target")" "$doc"
  if problem="$(private_path_problem "$file")"; then
    die "private values file $file $problem; it must be yours, not a link, not writable by others ($doc)"
  fi
}
# check_private_values leaves the physical path of the file here; helm is given that, not what was typed.
PRIVATE_VALUES=""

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

# The preconditions, all before the cluster is touched, in this order: bedrock's refusal first (so
# bedrock,openrouter on a workstation makes no keyring call at all), then the Claude backend's checks, then
# the presence of every key (the Claude backend's before OpenRouter's), then OpenRouter's values file. A
# selection reads one private values file at most: bedrock's when bedrock is selected, else DRYDOCK_VALUES
# for openrouter when it is set.
wanted=""
case "$claude" in
  anthropic)
    wanted="ANTHROPIC_API_KEY"
    ;;
  bedrock)
    refuse_bedrock_on_workstation
    private_values="${DRYDOCK_VALUES:-$REAL_HOME/.config/drydock/values.yaml}"
    check_private_values "$private_values" docs/bedrock.md
    wanted="AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN"
    ;;
esac
[ "$openrouter" = 0 ] || wanted="${wanted:+$wanted }OPENROUTER_API_KEY"
require_keys "$wanted"
if [ "$openrouter" = 1 ] && [ -z "$PRIVATE_VALUES" ] && [ -n "${DRYDOCK_VALUES-}" ]; then
  check_private_values "$DRYDOCK_VALUES" docs/openrouter.md
fi

# The values files, in the order Helm layers them (see the header): openrouter.yaml, the Claude backend's
# file, the private file. The order is load-bearing: reversed, the Claude backend's file would lose to
# openrouter.yaml's pin of the claude-* names to the mock and the run would install plain openrouter.
values_args=()
if [ "$openrouter" = 1 ]; then
  values_args+=(-f "$ROOT/charts/drydock/profiles/openrouter.yaml")
fi
if [ "$claude_named" = 1 ]; then
  values_args+=(-f "$ROOT/charts/drydock/profiles/$claude.yaml")
fi
if [ -n "$PRIVATE_VALUES" ]; then
  values_args+=(-f "$PRIVATE_VALUES")
fi
KUBECTL="$(trusted_tool kubectl)"
HELM="$(trusted_tool helm)"
check_chart_files
use_cluster_kubeconfig

# Helm already refuses a missing CRD, but with a bare "no matches for kind"; name the cause instead.
missing=""
for crd in $crds; do
  kubectl get crd "$crd" >/dev/null 2>&1 || missing="$missing $crd"
done
[ -z "$missing" ] || die "missing CRDs:$missing; run make install and make gateway first"

# models_where FILTER: prints the name of every AgentgatewayModel in the namespace that matches the jsonpath
# filter, one per line.
models_where() {
  kubectl -n "$ns" get agentgatewaymodel \
    -o "jsonpath={range .items[?($1)]}"'{.metadata.name}{"\n"}{end}'
}

# openrouter_models: prints the name of every AgentgatewayModel in the namespace that bills the OpenRouter
# key, one per line, whichever profile or overlay installed it: one whose provider is Openrouter, and one
# that reads the Secret openrouter-api-key. jsonpath has no ||, so the cluster is asked twice and a model
# both questions find is printed once.
openrouter_models() {
  local by_provider by_secret
  by_provider="$(models_where '@.spec.provider=="Openrouter"')" || return 1
  by_secret="$(models_where '@.spec.policies.auth.secretRef.name=="openrouter-api-key"')" || return 1
  printf '%s\n%s\n' "$by_provider" "$by_secret" | awk 'NF && !seen[$0]++'
}

# custom_models: prints the name of every AgentgatewayModel with provider Custom, one per line. The chart
# renders that provider only for a decision model, which is mock-backed or reads an OpenRouter Secret whose
# name an overlay may change, so no Secret name finds it reliably.
custom_models() {
  models_where '@.spec.provider=="Custom"'
}

# profile_files: prints the selected profile files, one per line, in the order Helm layers them (the same
# order as values_args: openrouter.yaml, then the Claude backend's file). The private values file is not one:
# it holds a region, model IDs and host slugs, never a model.
profile_files() {
  [ "$openrouter" = 0 ] || printf '%s\n' "$ROOT/charts/drydock/profiles/openrouter.yaml"
  [ "$claude_named" = 0 ] || printf '%s\n' "$ROOT/charts/drydock/profiles/$claude.yaml"
}

# profile_model_state NAME: prints what the selected profile files say of the model NAME under their top-level
# models: block (two-space indent, as every file in charts/drydock/profiles is written): none (no file has the
# key), null (the last file that has it sets it to exactly null, spaces and a # comment may follow) or value.
# The files are read in Helm's merge order and the last one to mention the key wins, so a later file's null
# removes a model an earlier file declared and a later declaration restores one an earlier file nulled. A file
# that is absent says nothing.
profile_model_state() {
  local file state="none" one
  while IFS= read -r file; do
    [ -n "$file" ] || continue
    one="$(awk -v want="$1" '
      /^[^[:space:]#]/ { in_models = ($0 == "models:"); next }
      in_models && index($0, "  " want ":") == 1 {
        rest = substr($0, length(want) + 4)
        if (rest != "" && rest !~ /^[[:space:]]/) next
        state = (rest ~ /^[[:space:]]*null[[:space:]]*(#.*)?$/) ? "null" : "value"
      }
      END { print (state == "" ? "none" : state) }
    ' "$file" 2>/dev/null)" || one=none
    [ "$one" = none ] || state="$one"
  done < <(profile_files)
  printf '%s\n' "$state"
}

# profile_declares_model NAME: succeeds when a selected profile file has the key, whatever its value, null
# included, unless nothing mentions it.
profile_declares_model() {
  [ "$(profile_model_state "$1")" != none ]
}

# profile_nulls_model NAME: succeeds when the file that decides NAME's state sets it to null, which is how a
# profile removes a model its predecessor left in the release values.
profile_nulls_model() {
  [ "$(profile_model_state "$1")" = null ]
}

# claude_model NAME: succeeds for the three names every profile serves.
claude_model() {
  local m
  for m in $models; do
    [ "$1" != "$m" ] || return 0
  done
  return 1
}

# A selection without openrouter removes the OpenRouter and decision models: --reset-then-reuse-values keeps a
# model key a former profile added until something nulls it, and each one is a route that may bill a live key.
# The claude-* names are skipped (the profile points them elsewhere and a null here would override that), and
# so is a model a selected profile file itself declares (the mock profile repoints jev-1-14). A name goes
# into Helm's --set only when it is a plain model key (a DNS label), so no comma, dot, equals sign or
# bracket from the cluster can change what is set. All of this happens before anything is changed.
if [ "$openrouter" = 0 ]; then
  # A decision model is served exactly when the selection includes mock or openrouter. Under anthropic or
  # bedrock alone no file names orchestration.decisionModel, and the reused release values would still name
  # a decision model removed below, which the chart's validation refuses. The null is set whether or not the
  # cluster holds one now, because the release values may.
  if [ "$claude" != mock ]; then
    values_args+=(--set "orchestration.decisionModel=null")
  fi
  existing="$(openrouter_models)" || die "could not list the AgentgatewayModels in $ns; nothing was changed"
  custom="$(custom_models)" || die "could not list the AgentgatewayModels in $ns; nothing was changed"
  existing="$(printf '%s\n%s\n' "$existing" "$custom" | awk 'NF && !seen[$0]++')"
  removed=""
  while IFS= read -r name; do
    [ -n "$name" ] || continue
    ! claude_model "$name" || continue
    if [ "${#name}" -gt 63 ] || ! [[ "$name" =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ ]]; then
      die "an AgentgatewayModel that bills the OpenRouter key or is a decision model (provider Custom) is named $(printf '%q' "$name"), which is not a model key (lowercase letters, digits and -, at most 63 characters); delete it with kubectl, then run this again"
    fi
    ! profile_declares_model "$name" || continue
    values_args+=(--set "models.$name=null")
    removed="$removed $name"
  done <<<"$existing"
  [ -z "$removed" ] || log "removing the OpenRouter and decision models an earlier profile left installed:$removed"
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

# Off CI each key is one read of the keyring, and on macOS one keychain prompt that looks like the others:
# say which keys are read, in order, and how many prompts to expect, so a further one is known to be one to deny.
keyring_keys=""
[ "$claude" != anthropic ] || keyring_keys="ANTHROPIC_API_KEY"
[ "$openrouter" = 0 ] || keyring_keys="${keyring_keys:+$keyring_keys }OPENROUTER_API_KEY"
if [ -n "$keyring_keys" ] && ! secrets_from_env; then
  prompts=0
  for name in $keyring_keys; do
    prompts=$((prompts + 1))
  done
  unset name
  plural=s
  [ "$prompts" -ne 1 ] || plural=""
  log "reading ${keyring_keys// /, } from the keyring, one read each in that order: expect $prompts keychain prompt$plural (Allow each, never Always Allow; the Secret Service on Linux normally shows none); deny any beyond that count"
fi

# One store per live backend, the Claude backend first.
case "$claude" in
  anthropic)
    with_secrets "ANTHROPIC_API_KEY" "$ROOT/profiles/secrets/k8s/put-secret.sh" "$ns" anthropic-api-key Authorization ANTHROPIC_API_KEY || store_failed anthropic-api-key "$?"
    stored="anthropic-api-key"
    ;;
  bedrock)
    (
      export AWS_CREDENTIAL_EXPIRATION="${AWS_CREDENTIAL_EXPIRATION:-}"
      with_secrets "AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN" "$ROOT/profiles/secrets/k8s/put-aws-secret.sh" "$ns" bedrock-credentials
    ) || store_failed bedrock-credentials "$?"
    stored="bedrock-credentials"
    ;;
esac
if [ "$openrouter" = 1 ]; then
  with_secrets "OPENROUTER_API_KEY" "$ROOT/profiles/secrets/k8s/put-secret.sh" "$ns" openrouter-api-key Authorization OPENROUTER_API_KEY || store_failed openrouter-api-key "$?"
  stored="${stored:+$stored }openrouter-api-key"
fi

# --force-conflicts: the chart is the source of truth. --reset-then-reuse-values: this script owns the
# profile and subscription-image.sh owns subscription mode, so neither resets the other's values.
# No --wait: Helm's readiness watcher does not read AgentgatewayModel conditions; the waits below do.
log "installing the drydock chart with profile $profile"
helm upgrade --install drydock "$ROOT/charts/drydock" --namespace "$ns" \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  "${values_args[@]}" || die "helm upgrade failed"

# The models the profile and the overlay installed are only known to the cluster, so it is asked now that
# Helm has applied them. With openrouter selected none that bills the key means the profile file or the
# overlay left nothing to route through, and every model found, decision models included, is awaited. Without
# it a model that bills the key is an error: --set models.<name>=null removes only a key the reused
# release values hold, so a model a failed openrouter upgrade left (Helm's delete set comes from the last
# deployed manifest) or one applied out of band survives it, and still routes to OpenRouter with the key.
# A decision model the profile file does not declare, or declares as null, is an error too; one it declares
# with a value is awaited.
wait_models="$models"
has_custom=0
if [ "$openrouter" = 1 ]; then
  billing="$(openrouter_models)" || die "could not list the AgentgatewayModels in $ns"
  custom="$(custom_models)" || die "could not list the AgentgatewayModels in $ns"
  [ -n "$billing" ] || die "the $profile profile installed no OpenRouter model"
  [ -z "$custom" ] || has_custom=1
  existing="$(printf '%s\n%s\n' "$billing" "$custom" | awk 'NF && !seen[$0]++')"
  while IFS= read -r name; do
    [ -n "$name" ] || continue
    ! claude_model "$name" || continue
    wait_models="$wait_models $name"
  done <<<"$existing"
else
  billing="$(openrouter_models)" || die "could not list the AgentgatewayModels in $ns to check that the OpenRouter models are gone"
  custom="$(custom_models)" || die "could not list the AgentgatewayModels in $ns to check that the OpenRouter models are gone"
  remaining=""
  while IFS= read -r name; do
    [ -n "$name" ] || continue
    remaining="$remaining $(printf '%q' "$name")"
  done <<<"$billing"
  [ -z "$remaining" ] ||
    die "AgentgatewayModels that bill the OpenRouter key (provider Openrouter, or the Secret openrouter-api-key) are still installed after the upgrade, so requests to them still reach OpenRouter with the stored key:$remaining; delete them with: kubectl -n $ns delete agentgatewaymodel$remaining (the Secret openrouter-api-key also still exists: kubectl -n $ns delete secret openrouter-api-key)"
  undeclared=""
  while IFS= read -r name; do
    [ -n "$name" ] || continue
    has_custom=1
    ! claude_model "$name" || continue
    if profile_declares_model "$name" && ! profile_nulls_model "$name"; then
      wait_models="$wait_models $name"
    else
      undeclared="$undeclared $(printf '%q' "$name")"
    fi
  done <<<"$custom"
  [ -z "$undeclared" ] ||
    die "decision models (provider Custom) that the $profile profile does not declare, or declares as null, are still installed after the upgrade:$undeclared; delete them with: kubectl -n $ns delete agentgatewaymodel$undeclared"
fi

# The Gateway's data plane is created by the controller; wait for it to appear.
i=0
until kubectl -n "$ns" get deployment/inference-gateway >/dev/null 2>&1; do
  i=$((i + 1))
  [ "$i" -le 60 ] || die "deployment/inference-gateway was not created within 120s"
  sleep 2
done
kubectl -n "$ns" rollout status deployment/inference-gateway --timeout=300s
# The mock serves the claude-* names under mock and under openrouter alone, and no other selection.
if [ "$claude" = mock ]; then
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
if [ "$has_custom" = 1 ]; then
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

kubectl -n kagent wait --for=condition=Ready agent/sample --timeout=10m
case "$profile" in
  bedrock) log "profile bedrock ready; requests to these models are billed to the AWS account whose credentials you supplied" ;;
  openrouter) log "profile openrouter ready; requests to its OpenRouter models are billed to the account whose key you stored" ;;
  anthropic,openrouter) log "profile anthropic,openrouter ready; requests to the Claude models are billed to the Anthropic account and requests to the OpenRouter models to the OpenRouter account whose keys you stored" ;;
  bedrock,openrouter) log "profile bedrock,openrouter ready; requests to the Claude models are billed to the AWS account whose credentials you supplied and requests to the OpenRouter models to the OpenRouter account whose key you stored" ;;
  *) log "profile $profile ready" ;;
esac
