#!/bin/bash -p
# Usage: build-image.sh
#
# Builds the build agent's sandbox image (images/build-agent) for the architecture of the Docker server
# and pushes it to the local registry that kind's nodes pull from. The one line on stdout is the image's
# reference by digest, at the registry's address on the kind network, the only one a pod can reach.
# Messages go to stderr. kind only: it makes no cluster call, runs no helm and reads no secret.
# images/build-agent must hold only tracked files (check_image_sources); a tracked file that was modified is
# built as it is.
#
# Environment: DRYDOCK_PLATFORM (kind only), DRYDOCK_REGISTRY_PORT (the registry's port on this host,
# default 5001).
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM DRYDOCK_REGISTRY_PORT" "$@"
require_kind_platform
use_docker_path

IMAGE=drydock/build-agent
REGISTRY_NAME=drydock-registry
REGISTRY_PORT="${DRYDOCK_REGISTRY_PORT:-5001}"
NETWORK=kind

[ "$#" -eq 0 ] || {
  log "usage: build-image.sh"
  exit 2
}
# A port number only: it goes to docker run -p, docker tag and docker push.
valid_port "$REGISTRY_PORT" || {
  log "error: DRYDOCK_REGISTRY_PORT must be a port from 1024 to 65535, not '$REGISTRY_PORT'"
  exit 2
}
# The build context: tracked files only, so that no planted .dockerignore steers the build.
check_image_sources "build agent image" images/build-agent
require_cmd docker "install Docker"
use_docker_host
use_docker_buildx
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
# With no --platform the daemon builds for its own architecture (clean_env drops DOCKER_DEFAULT_PLATFORM).
# No provenance or SBOM attestation: they turn the image into an index and change the digest.
docker build --provenance=false --sbom=false -q -t "$IMAGE:dev" "$ROOT/images/build-agent" >/dev/null ||
  die "docker build failed"

ensure_registry
ip="$(registry_ip 2>/dev/null)" || ip=""
[ -n "$ip" ] || die "registry $REGISTRY_NAME has no address on the $NETWORK network"

docker tag "$IMAGE:dev" "localhost:$REGISTRY_PORT/$IMAGE:dev"
pushed="$(docker push "localhost:$REGISTRY_PORT/$IMAGE:dev")" || die "docker push failed"
digest="$(printf '%s\n' "$pushed" | sed -n 's/.*digest: \(sha256:[a-f0-9]\{64\}\).*/\1/p' | tail -n 1)"
[ -n "$digest" ] || die "could not read the pushed image digest"
printf '%s\n' "$ip:5000/$IMAGE@$digest"
