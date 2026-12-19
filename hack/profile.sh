#!/bin/bash -p
# Usage: profile.sh mock|anthropic|bedrock|openrouter
# Installs drydock's own resources with the Helm chart at charts/drydock, using the profile's overlay
# (charts/drydock/profiles/<profile>.yaml). Re-running it reverts out-of-band edits and prunes what
# the profile no longer renders, so switching to anthropic removes mock-llm.
# The bedrock profile also needs the private values file (docs/bedrock.md): $DRYDOCK_VALUES, else
# <your home directory>/.config/drydock/values.yaml (the home directory of the password database;
# XDG_CONFIG_HOME is ignored). The file must be yours, not a link, not writable by others. It must exist and must be outside the repository and outside every git
# work tree. mock and anthropic never read it. The bedrock profile runs only in CI for now
# (refuse_bedrock_on_workstation): the AWS session credentials come from the CI environment and are stored
# by profiles/secrets/k8s/put-aws-secret.sh. Anywhere else it exits 2 before it reads anything.
# The openrouter profile (docs/openrouter.md) reads OPENROUTER_API_KEY from the keyring and stores it as the
# Secret openrouter-api-key. It reads a private values file only when DRYDOCK_VALUES is set and not empty,
# under the same rules as bedrock's, and never from a default path: a bedrock file in ~/.config/drydock
# must not be merged into it. The profile pins the claude-* names to the mock, so what it installs besides
# them is the OpenRouter models; the cluster is asked which exist and each is awaited. A model that bills the
# OpenRouter key is one with provider Openrouter, or one that reads the Secret openrouter-api-key whatever its
# provider. A decision model (docs/openrouter.md, "Decision model") is provider Custom, and its Secret name is
# the overlay's to choose, so the cluster is asked for every provider Custom model too, whatever Secret it uses.
# Every other profile removes the OpenRouter and decision models a former run left installed (--set
# models.<name>=null: --reset-then-reuse-values keeps a model key until something nulls it), so switching away
# stops requests that bill a live key. A model the target profile's own file declares under models: is left to
# that file, which repoints it (the mock profile repoints jev-1-14 to the mock), because a --set would override
# the file. The null removes only a key the reused release values hold, so after the upgrade the cluster is
# asked again: any model that bills the OpenRouter key (one a failed openrouter upgrade left, or one applied
# out of band) is an error, and so is a decision model the profile file does not declare. The decision models
# the file declares are awaited like the claude-* ones. While one exists svc/inference-gateway must also expose
# port 8081, the listener the decision models' parentRefs name (the `decisions` listener).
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
  echo "usage: profile.sh mock|anthropic|bedrock|openrouter" >&2
  exit 2
}

[ "$#" -eq 1 ] || usage
profile="$1"
case "$profile" in
  mock | anthropic | bedrock | openrouter) ;;
  *) usage ;;
esac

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

profile_file="$ROOT/charts/drydock/profiles/$profile.yaml"
values_args=(-f "$profile_file")
case "$profile" in
  anthropic)
    require_secret ANTHROPIC_API_KEY
    ;;
  openrouter)
    require_secret OPENROUTER_API_KEY
    if [ -n "${DRYDOCK_VALUES-}" ]; then
      check_private_values "$DRYDOCK_VALUES" docs/openrouter.md
      values_args+=(-f "$PRIVATE_VALUES")
    fi
    ;;
  bedrock)
    refuse_bedrock_on_workstation
    private_values="${DRYDOCK_VALUES:-$REAL_HOME/.config/drydock/values.yaml}"
    check_private_values "$private_values" docs/bedrock.md
    require_secret AWS_ACCESS_KEY_ID
    require_secret AWS_SECRET_ACCESS_KEY
    secret_present AWS_SESSION_TOKEN ||
      log "AWS_SESSION_TOKEN is required: drydock accepts only temporary credentials and refuses a long-lived IAM key; run aws sts get-session-token or assume a role first (docs/bedrock.md)"
    require_secret AWS_SESSION_TOKEN
    values_args+=(-f "$PRIVATE_VALUES")
    ;;
esac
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

# profile_declares_model NAME: succeeds when the profile's own file has a key NAME under its top-level
# models: block (two-space indent, as every file in charts/drydock/profiles is written), whatever its value,
# null included. A file that is absent declares nothing.
profile_declares_model() {
  profile_model_entry "$1" any
}

# profile_nulls_model NAME: succeeds when that key's value is exactly null (spaces and a # comment may follow),
# which is how a profile removes a model its predecessor left in the release values.
profile_nulls_model() {
  profile_model_entry "$1" null
}

# profile_model_entry NAME MODE: the awk behind the two above; MODE any or null.
profile_model_entry() {
  awk -v want="$1" -v mode="$2" '
    /^[^[:space:]#]/ { in_models = ($0 == "models:"); next }
    in_models && index($0, "  " want ":") == 1 {
      rest = substr($0, length(want) + 4)
      if (rest != "" && rest !~ /^[[:space:]]/) next
      if (mode == "any" || rest ~ /^[[:space:]]*null[[:space:]]*(#.*)?$/) found = 1
    }
    END { exit !found }
  ' "$profile_file" 2>/dev/null
}

# claude_model NAME: succeeds for the three names every profile serves.
claude_model() {
  local m
  for m in $models; do
    [ "$1" != "$m" ] || return 0
  done
  return 1
}

# Every other profile removes the OpenRouter and decision models: --reset-then-reuse-values keeps a model key
# a former profile added until something nulls it, and each one is a route that may bill a live key. The
# claude-* names are skipped (the profile points them elsewhere and a null here would override that), and so
# is a model the profile's file itself declares (the mock profile repoints jev-1-14). A name goes
# into Helm's --set only when it is a plain model key (a DNS label), so no comma, dot, equals sign or
# bracket from the cluster can change what is set. All of this happens before anything is changed.
if [ "$profile" != openrouter ]; then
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

case "$profile" in
  anthropic)
    with_secrets "ANTHROPIC_API_KEY" "$ROOT/profiles/secrets/k8s/put-secret.sh" "$ns" anthropic-api-key Authorization ANTHROPIC_API_KEY
    ;;
  openrouter)
    with_secrets "OPENROUTER_API_KEY" "$ROOT/profiles/secrets/k8s/put-secret.sh" "$ns" openrouter-api-key Authorization OPENROUTER_API_KEY
    ;;
  bedrock)
    (
      export AWS_CREDENTIAL_EXPIRATION="${AWS_CREDENTIAL_EXPIRATION:-}"
      with_secrets "AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN" "$ROOT/profiles/secrets/k8s/put-aws-secret.sh" "$ns" bedrock-credentials
    )
    ;;
esac

# --force-conflicts: the chart is the source of truth. --reset-then-reuse-values: this script owns the
# profile and subscription-image.sh owns subscription mode, so neither resets the other's values.
# No --wait: Helm's readiness watcher does not read AgentgatewayModel conditions; the waits below do.
log "installing the drydock chart with profile $profile"
helm upgrade --install drydock "$ROOT/charts/drydock" --namespace "$ns" \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  "${values_args[@]}" || die "helm upgrade failed"

# The models the profile and the overlay installed are only known to the cluster, so it is asked now that
# Helm has applied them. For openrouter none that bills the key means the profile file or the overlay left
# nothing to route through, and every model found, decision models included, is awaited. For every other
# profile a model that bills the key is an error: --set models.<name>=null removes only a key the reused
# release values hold, so a model a failed openrouter upgrade left (Helm's delete set comes from the last
# deployed manifest) or one applied out of band survives it, and still routes to OpenRouter with the key.
# A decision model the profile file does not declare, or declares as null, is an error too; one it declares
# with a value is awaited.
wait_models="$models"
has_custom=0
if [ "$profile" = openrouter ]; then
  billing="$(openrouter_models)" || die "could not list the AgentgatewayModels in $ns"
  custom="$(custom_models)" || die "could not list the AgentgatewayModels in $ns"
  [ -n "$billing" ] || die "the openrouter profile installed no OpenRouter model"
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
if [ "$profile" = mock ] || [ "$profile" = openrouter ]; then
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
  *) log "profile $profile ready" ;;
esac
