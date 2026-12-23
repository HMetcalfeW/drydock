#!/usr/bin/env bash
# Regenerates the kagent dry-run export into a temp directory and diffs it against the committed
# install/kagent-export/. Fails on drift, which a CLI bump or a config change causes. A check also
# resolves the OCI index digests of the agentgateway controller and proxy images at v$AGENTGATEWAY_VERSION
# from cr.agentgateway.dev, anonymously, and fails unless they are the ones install/versions.env pins
# (needs network; a registry that does not answer fails the check, never passes it).
#
#   hack/drift.sh           check
#   hack/drift.sh --update  replace the committed export with a fresh one
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

COMMITTED="$ROOT/install/kagent-export"

# The export records the key as a ${OLLAMA_API_KEY} placeholder, never its value; the fixed
# placeholder value keeps a real key in the caller's environment out of the process.
export_into() {
  local out="$1"
  OLLAMA_API_KEY=not-a-secret kagent --config "$ROOT/install/kagent-config.yaml" \
    install --dry-run --output-dir "$out" >/dev/null || die "kagent install --dry-run failed"
}

REGISTRY=cr.agentgateway.dev
# The index media types a multi-arch image is published as. An answer in another type has another digest.
ACCEPT_INDEX="application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json"

# registry_get URL OUT [HEADER...]: one bounded, HTTPS-only GET with no credential, no redirect and no
# curl configuration file (-q first); the response headers go to $SCRATCH/headers.
registry_get() {
  local url="$1" out="$2" args=() header
  shift 2
  for header in "$@"; do
    args+=(-H "$header")
  done
  curl -q -fsS --proto '=https' --connect-timeout 10 --max-time 30 --retry 2 --max-filesize 1048576 \
    -D "$SCRATCH/headers" -o "$out" ${args[@]+"${args[@]}"} "$url"
}

# index_digest NAME: prints the digest of the image index $REGISTRY/NAME:v$AGENTGATEWAY_VERSION, which it
# computes from the body it received and requires to be the one the registry named in Docker-Content-Digest.
index_digest() {
  local name="$1" token header got
  registry_get "https://$REGISTRY/v2/auth?service=$REGISTRY&scope=repository:$name:pull" "$SCRATCH/token.json" ||
    return 1
  token="$(sed -n 's#.*"token"[[:space:]]*:[[:space:]]*"\([A-Za-z0-9._~+/=-]*\)".*#\1#p' "$SCRATCH/token.json" | head -n 1)"
  [ -n "$token" ] || {
    log "$REGISTRY gave no pull token for $name"
    return 1
  }
  registry_get "https://$REGISTRY/v2/$name/manifests/v$AGENTGATEWAY_VERSION" "$SCRATCH/manifest" \
    "Authorization: Bearer $token" "Accept: $ACCEPT_INDEX" || return 1
  header="$(tr -d '\r' <"$SCRATCH/headers" | awk 'tolower($1) == "docker-content-digest:" { v = $2 } END { print v }')"
  got="sha256:$(sha256_of "$SCRATCH/manifest")"
  [ "$header" = "$got" ] || {
    log "$REGISTRY/$name:v$AGENTGATEWAY_VERSION: Docker-Content-Digest is '${header:-<none>}', but the body hashes to $got"
    return 1
  }
  printf '%s\n' "$got"
}

# check_agentgateway_digests: every pinned digest of an agentgateway image must be what the registry serves.
check_agentgateway_digests() {
  local failed=0 entry name var want got
  for entry in "controller AGENTGATEWAY_CONTROLLER_DIGEST" "agentgateway AGENTGATEWAY_PROXY_DIGEST"; do
    name="${entry% *}"
    var="${entry#* }"
    want="${!var:-}"
    if ! got="$(index_digest "$name")"; then
      log "could not resolve $REGISTRY/$name:v$AGENTGATEWAY_VERSION; not reported as current"
      failed=1
    elif [ "$got" != "$want" ]; then
      log "$REGISTRY/$name:v$AGENTGATEWAY_VERSION is $got, but $var in install/versions.env is '${want:-<unset>}'"
      failed=1
    fi
  done
  [ "$failed" -eq 0 ] ||
    die "agentgateway image digests are stale or unverifiable: re-resolve both index digests, update install/versions.env and both gateway templates (AGENTS.md, Versions, step 4)"
}

main() {
  local mode="${1:-}" fresh
  case "$mode" in
    "" | --update) ;;
    *)
      log "usage: drift.sh [--update]"
      exit 2
      ;;
  esac
  require_cmd kagent "run hack/tools.sh"
  SCRATCH="$(mktemp -d)"
  trap 'rm -rf "$SCRATCH"' EXIT
  fresh="$SCRATCH/out"
  export_into "$fresh"

  if [ "$mode" = "--update" ]; then
    rm -rf "$COMMITTED"
    mkdir -p "$(dirname "$COMMITTED")"
    cp -R "$fresh" "$COMMITTED"
    chmod -R u+rwX,go+rX "$COMMITTED" # the CLI writes 0600 files and a 0700 directory
    log "updated install/kagent-export"
    return 0
  fi

  [ -d "$COMMITTED" ] || die "install/kagent-export is missing; run hack/drift.sh --update"
  if ! diff -ru "$COMMITTED" "$fresh"; then
    die "install/kagent-export has drifted; review the diff above, then run hack/drift.sh --update"
  fi
  check_agentgateway_digests
  log "no drift"
}

main "$@"
