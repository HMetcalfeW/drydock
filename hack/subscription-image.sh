#!/bin/bash -p
# Usage: subscription-image.sh
# Builds drydock/claude-subscription:dev, publishes it to a throwaway local registry on the kind
# network, and enables subscription mode in the drydock chart pinned to the pushed digest.
#
# `kind load` is not enough: Substrate's atelet pulls the actor image itself, straight from a
# registry (go-containerregistry), never from the node's containerd, and kagent only accepts an
# image pinned by sha256 digest. A plain-HTTP registry on a private kind-network address satisfies
# both. The registry has no authentication: it is for the local drydock cluster only.
# helm talks to the cluster with its credentials and writes the release Secret, so the script is on a
# secret path like profile.sh: it re-executes itself once under env -i (clean_env) keeping only
# DRYDOCK_REGISTRY_PORT, helm is the binary make tools verified (trusted_tool), helm reaches the cluster
# through a kubeconfig the script generates (use_cluster_kubeconfig), and the chart must hold only
# tracked files (check_chart_files). PATH is the system directories plus those docker lives in
# (use_docker_path); docker holds no secret of this script's and is not a project tool.
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM DRYDOCK_REGISTRY_PORT" "$@"
require_kind_platform
use_docker_path

IMAGE=drydock/claude-subscription
REGISTRY_NAME=drydock-registry
REGISTRY_PORT="${DRYDOCK_REGISTRY_PORT:-5001}"
NETWORK=kind

[ "$#" -eq 0 ] || {
  log "usage: subscription-image.sh"
  exit 2
}
# A port number only: it goes to docker run -p, docker tag and docker push.
valid_port "$REGISTRY_PORT" || {
  log "error: DRYDOCK_REGISTRY_PORT must be a port from 1024 to 65535, not '$REGISTRY_PORT'"
  exit 2
}
require_cmd docker "install Docker"
use_docker_host
use_docker_buildx
HELM="$(trusted_tool helm)"
check_chart_files
trap remove_private_dirs EXIT

# Creates the registry once and starts it if it is stopped. It joins the kind network so pods reach it.
ensure_registry() {
  local state
  state="$(docker inspect --format '{{.State.Running}}' "$REGISTRY_NAME" 2>/dev/null || true)"
  case "$state" in
    true) ;;
    false) docker start "$REGISTRY_NAME" >/dev/null ;;
    *)
      docker run -d --restart unless-stopped --name "$REGISTRY_NAME" --network "$NETWORK" \
        -p "127.0.0.1:$REGISTRY_PORT:5000" "$REGISTRY_IMAGE" >/dev/null
      ;;
  esac
}

# Prints the registry's address on the kind network, the only one a pod can reach.
registry_ip() {
  docker inspect --format "{{(index .NetworkSettings.Networks \"$NETWORK\").IPAddress}}" "$REGISTRY_NAME"
}

log "building $IMAGE:dev"
# No provenance or SBOM attestation: they turn the image into an index and change the digest.
docker build --provenance=false --sbom=false -q -t "$IMAGE:dev" "$ROOT/images/claude-subscription" >/dev/null ||
  die "docker build failed"

ensure_registry
ip="$(registry_ip 2>/dev/null)" || ip=""
[ -n "$ip" ] || die "registry $REGISTRY_NAME has no address on the $NETWORK network"

docker tag "$IMAGE:dev" "localhost:$REGISTRY_PORT/$IMAGE:dev"
pushed="$(docker push "localhost:$REGISTRY_PORT/$IMAGE:dev")" || die "docker push failed"
digest="$(printf '%s\n' "$pushed" | sed -n 's/.*digest: \(sha256:[a-f0-9]\{64\}\).*/\1/p' | tail -n 1)"
[ -n "$digest" ] || die "could not read the pushed image digest"

ref="$ip:5000/$IMAGE@$digest"
# No --install: the stack must already be up. --reset-then-reuse-values keeps the profile that
# hack/profile.sh chose; the chart's schema rejects a reference that is not pinned by digest.
log "enabling subscription mode with image $ref"
# The cluster credentials are written only now: the docker phase above needs none of them.
use_cluster_kubeconfig
"$HELM" upgrade drydock "$ROOT/charts/drydock" --namespace drydock-inference \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  --set subscription.enabled=true --set-string "subscription.image=$ref" ||
  die "helm upgrade failed; is the stack up? run make up"
