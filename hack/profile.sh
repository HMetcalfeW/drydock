#!/bin/bash -p
# Usage: profile.sh mock|anthropic|bedrock
# Installs drydock's own resources with the Helm chart at charts/drydock, using the profile's overlay
# (charts/drydock/profiles/<profile>.yaml). Re-running it reverts out-of-band edits and prunes what
# the profile no longer renders, so switching to anthropic removes mock-llm.
# The bedrock profile also needs the private values file (docs/bedrock.md): $DRYDOCK_VALUES, else
# <your home directory>/.config/drydock/values.yaml (the home directory of the password database;
# XDG_CONFIG_HOME is ignored). The file must be yours, not a link, not writable by others. It must exist and must be outside the repository and outside every git
# work tree. mock and anthropic never read it. The bedrock profile gets its AWS session credentials
# from profiles/secrets/k8s/put-aws-secret.sh: in CI from the environment, on a workstation from
# `aws sts assume-role` into the invoke role, run with the AWS profile named by AWS_PROFILE (default
# drydock) that you signed in to with `aws sso login`. Before it reads the cluster the workstation path checks
# that aws, the profile name and aws_account_id in <your home directory>/.config/drydock/aws.tfvars are usable
# (bedrock_workstation_preflight), and exits 2 if not.
# The environment holds secrets (ANTHROPIC_API_KEY, the AWS session credentials), so the script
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
clean_env "DRYDOCK_VALUES AWS_PROFILE @ANTHROPIC_API_KEY @AWS_ACCESS_KEY_ID @AWS_SECRET_ACCESS_KEY @AWS_SESSION_TOKEN !AWS_CREDENTIAL_EXPIRATION" "$@"

# The AWS profile name is an input of the bedrock Secret's script only (put-aws-secret.sh, below): no other
# child needs it.
withhold_from_children AWS_PROFILE

usage() {
  echo "usage: profile.sh mock|anthropic|bedrock" >&2
  exit 2
}

[ "$#" -eq 1 ] || usage
profile="$1"
case "$profile" in
  mock | anthropic | bedrock) ;;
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
crds="gateways.gateway.networking.k8s.io agentgatewaymodels.agentgateway.dev modelconfigs.api.kagent.dev agents.api.kagent.dev"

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

# check_private_values FILE: exits unless FILE exists and neither it nor what it links to is inside
# the repository, so a file with a region and model IDs cannot be committed by accident.
check_private_values() {
  local file="$1" target
  # An absolute path only: helm reads - as stdin and scheme://... through a getter, and a relative one
  # would mean one thing here and another to a tool started elsewhere.
  case "$file" in
    /*) ;;
    *)
      log "error: the private values file must be an absolute path to a file, not '$file' (set DRYDOCK_VALUES to one; docs/bedrock.md)"
      exit 2
      ;;
  esac
  [ -f "$file" ] || die "private values file $file does not exist; create it as described in docs/bedrock.md"
  ROOT_ID="$(file_id "$ROOT")"
  target="$(resolve_path "$file")" || die "cannot resolve private values file $file"
  PRIVATE_VALUES="$target"
  ! inside_repo "$(dirname "$file")" || die "private values file $file is inside the repository; keep it outside (docs/bedrock.md)"
  ! inside_repo "$(dirname "$target")" || die "private values file $file resolves to $target, inside the repository; keep it outside (docs/bedrock.md)"
  if ! command -v git >/dev/null 2>&1; then
    log "warning: git not found, so the check that the private values file is outside every git work tree was skipped (the repository check ran)"
    return 0
  fi
  refuse_git_work_tree "$file" "$(dirname "$file")"
  refuse_git_work_tree "$target" "$(dirname "$target")"
  if problem="$(private_path_problem "$file")"; then
    die "private values file $file $problem; it must be yours, not a link, not writable by others (docs/bedrock.md)"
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

# refuse_git_work_tree FILE DIR: exits when DIR is inside a git work tree or git directory, found by
# a .git (directory or file) in DIR or a parent. That covers another worktree or clone of this
# repository and a dotfiles repository that tracks ~/.config, neither of which the inode check against
# this checkout can see. It fails closed: only git's "not a git repository" answer passes; any other
# failure (dubious ownership, a broken .git file) refuses. Known miss: a bare repository used through
# --git-dir and --work-tree leaves no .git in the tree for git to find.
refuse_git_work_tree() {
  local file="$1" dir="$2" out rc=0 top
  out="$(git_clean -C "$dir" rev-parse --is-inside-work-tree 2>&1)" || rc=$?
  if [ "$rc" -eq 0 ]; then
    top="$(git_clean -C "$dir" rev-parse --show-toplevel 2>/dev/null)" || top="$(git_clean -C "$dir" rev-parse --absolute-git-dir 2>/dev/null)" || top="a git directory"
    die "private values file $file is inside the git work tree $top; keep it outside every git repository (docs/bedrock.md)"
  fi
  case "$out" in
    *"not a git repository (or any of the parent directories)"*) return 0 ;;
  esac
  die "git could not tell whether the directory of private values file $file is inside a git work tree (git said: $(printf '%s' "$out" | head -n 1)); refusing, fix that or move the file (docs/bedrock.md)"
}

values_args=(-f "$ROOT/charts/drydock/profiles/$profile.yaml")
case "$profile" in
  anthropic)
    require_secret ANTHROPIC_API_KEY
    ;;
  bedrock)
    private_values="${DRYDOCK_VALUES:-$REAL_HOME/.config/drydock/values.yaml}"
    check_private_values "$private_values"
    if secrets_from_env; then
      require_secret AWS_ACCESS_KEY_ID
      require_secret AWS_SECRET_ACCESS_KEY
      secret_present AWS_SESSION_TOKEN ||
        log "AWS_SESSION_TOKEN is required: drydock accepts only temporary credentials and refuses a long-lived IAM key; run aws sts get-session-token or assume a role first (docs/bedrock.md)"
      require_secret AWS_SESSION_TOKEN
    else
      bedrock_workstation_preflight
    fi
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
  bedrock)
    (
      export AWS_CREDENTIAL_EXPIRATION="${AWS_CREDENTIAL_EXPIRATION:-}"
      [ -z "${AWS_PROFILE+x}" ] || export AWS_PROFILE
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

# The Gateway's data plane is created by the controller; wait for it to appear.
i=0
until kubectl -n "$ns" get deployment/inference-gateway >/dev/null 2>&1; do
  i=$((i + 1))
  [ "$i" -le 60 ] || die "deployment/inference-gateway was not created within 120s"
  sleep 2
done
kubectl -n "$ns" rollout status deployment/inference-gateway --timeout=300s
if [ "$profile" = mock ]; then
  kubectl -n "$ns" rollout status deployment/mock-llm --timeout=300s
fi

# Fail loudly if agentgateway does not expose the Service the ModelConfigs use.
ports="$(kubectl -n "$ns" get svc inference-gateway -o jsonpath='{.spec.ports[*].port}' 2>/dev/null || true)"
case " $ports " in
  *" 8080 "*) ;;
  *)
    log "services in $ns:"
    kubectl -n "$ns" get svc >&2 || true
    die "svc/inference-gateway is missing or does not expose port 8080 (ports: ${ports:-none})"
    ;;
esac

model_condition() {
  kubectl -n "$ns" get agentgatewaymodel "$1" \
    -o jsonpath="{.status.parents[*].conditions[?(@.type=='$2')].status}" 2>/dev/null || true
}

deadline=$((SECONDS + 120))
for m in $models; do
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
if [ "$profile" = bedrock ]; then
  log "profile bedrock ready; requests to these models are billed to the AWS account whose credentials you supplied"
else
  log "profile $profile ready"
fi
