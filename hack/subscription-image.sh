#!/usr/bin/env bash
# Usage: subscription-image.sh
# Builds drydock/claude-subscription:dev, publishes it to a throwaway local registry on the kind
# network, and applies profiles/subscription/harness.yaml pinned to the pushed digest.
#
# `kind load` is not enough: Substrate's atelet pulls the actor image itself, straight from a
# registry (go-containerregistry), never from the node's containerd, and kagent only accepts an
# image pinned by sha256 digest. A plain-HTTP registry on a private kind-network address satisfies
# both. The registry has no authentication: it is for the local drydock cluster only.
set -euo pipefail
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

IMAGE=drydock/claude-subscription
REGISTRY_NAME=drydock-registry
REGISTRY_PORT="${DRYDOCK_REGISTRY_PORT:-5001}"
NETWORK=kind
PLACEHOLDER=SUBSCRIPTION_IMAGE_REF

[ "$#" -eq 0 ] || {
  log "usage: subscription-image.sh"
  exit 2
}
require_cmd docker "install Docker"
require_cmd kubectl "run hack/tools.sh"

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
log "applying Harness claude-subscription with image $ref"
sed "s|$PLACEHOLDER|$ref|" "$ROOT/profiles/subscription/harness.yaml" |
  kubectl apply --server-side --force-conflicts -f - || die "kubectl apply failed"
