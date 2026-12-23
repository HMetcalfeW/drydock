#!/usr/bin/env bash
# Regenerates the kagent dry-run export into a temp directory and diffs it against the committed
# install/kagent-export/. Fails on drift, which a CLI bump or a config change causes. A check also asks
# cr.agentgateway.dev and ghcr.io, anonymously, what each tag points to now (needs network; a registry that
# does not answer fails the check, never passes it) and fails unless it is what drydock recorded: the charts
# and images of install/oci-digests.txt, and the agentgateway controller and proxy images that
# install/versions.env pins.
#
#   hack/drift.sh                   check
#   hack/drift.sh --update          replace the committed export with a fresh one
#   hack/drift.sh --update-digests  rewrite install/oci-digests.txt for the pinned versions (needs network)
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

RECORD="$ROOT/install/oci-digests.txt"
REGISTRY=cr.agentgateway.dev
# The media types a tag is published as: an index for a multi-arch image, a manifest for a chart. The registry
# answers with the type it stores; an answer converted to another type would have another digest.
ACCEPT="application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

# registry_get URL OUT [HEADER...]: a bounded GET through fetch_get (HTTPS only, transient failures tried
# again) with no credential and no redirect; the response headers go to $SCRATCH/headers.
registry_get() {
  local url="$1" out="$2" args=() header
  shift 2
  for header in "$@"; do
    args+=(-H "$header")
  done
  fetch_get "$url" --max-time 30 --max-filesize 1048576 -D "$SCRATCH/headers" -o "$out" ${args[@]+"${args[@]}"}
}

# registry_digest REGISTRY PATH TAG: prints the digest of REGISTRY/PATH:TAG, which it computes from the body it
# received and requires to be the one the registry named in Docker-Content-Digest.
registry_digest() {
  local registry="$1" path="$2" tag="$3" auth token header got
  case "$registry" in
    cr.agentgateway.dev) auth="https://$registry/v2/auth?service=$registry&scope=repository:$path:pull" ;;
    ghcr.io) auth="https://$registry/token?service=$registry&scope=repository:$path:pull" ;;
    *)
      log "no anonymous token endpoint is known for the registry '$registry'"
      return 1
      ;;
  esac
  registry_get "$auth" "$SCRATCH/token.json" || return 1
  token="$(sed -n 's#.*"token"[[:space:]]*:[[:space:]]*"\([A-Za-z0-9._~+/=-]*\)".*#\1#p' "$SCRATCH/token.json" | head -n 1)"
  [ -n "$token" ] || {
    log "$registry gave no pull token for $path"
    return 1
  }
  registry_get "https://$registry/v2/$path/manifests/$tag" "$SCRATCH/manifest" \
    "Authorization: Bearer $token" "Accept: $ACCEPT" || return 1
  header="$(tr -d '\r' <"$SCRATCH/headers" | awk 'tolower($1) == "docker-content-digest:" { v = $2 } END { print v }')"
  got="sha256:$(sha256_of "$SCRATCH/manifest")"
  [ "$header" = "$got" ] || {
    log "$registry/$path:$tag: Docker-Content-Digest is '${header:-<none>}', but the body hashes to $got"
    return 1
  }
  printf '%s\n' "$got"
}

# reference_digest REGISTRY/PATH:TAG: registry_digest of a reference as the record writes it.
reference_digest() {
  local registry="${1%%/*}" rest="${1#*/}"
  registry_digest "$registry" "${rest%:*}" "${rest##*:}"
}

# check_record: every line of install/oci-digests.txt is what its registry serves for that tag now.
check_record() {
  local ref want got failed=0 lines=0
  [ -f "$RECORD" ] || die "install/oci-digests.txt is missing; restore it from git"
  while read -r ref want || [ -n "$ref" ]; do
    case "$ref" in '' | '#'*) continue ;; esac
    lines=$((lines + 1))
    if ! got="$(reference_digest "$ref")"; then
      log "could not resolve $ref; not reported as current"
      failed=1
      # shellcheck disable=SC2034 # fetch_get in lib.sh reads it
      FETCH_TRIES=1 # the check fails now: retries for the rest would only spend the CI job's time
    elif [ "$got" != "$want" ]; then
      log "$ref is $got, but install/oci-digests.txt records '$want'"
      failed=1
    fi
  done <"$RECORD"
  [ "$lines" -gt 0 ] || die "install/oci-digests.txt records nothing; restore it from git"
  [ "$failed" -eq 0 ]
}

# update_digests: rewrites the record for the pinned versions. It writes nothing unless every reference
# resolved, and shows what changed: a digest that changed under the same tag means upstream moved the tag.
update_digests() {
  local refs ref got new="$SCRATCH/oci-digests.txt"
  refs="$("$ROOT/hack/check-versions.sh" --oci-references | LC_ALL=C sort)" || die "cannot list the references to record"
  printf '%s\n' \
    '# Digests of the upstream charts and images drydock installs, one "REFERENCE DIGEST" per line.' \
    '# Written by hack/drift.sh --update-digests. A digest that changes under the same tag means upstream' \
    '# moved the tag: find out why before you commit it (AGENTS.md, Versions).' >"$new"
  for ref in $refs; do
    got="$(reference_digest "$ref")" || die "could not resolve $ref; install/oci-digests.txt is unchanged"
    printf '%s %s\n' "$ref" "$got" >>"$new"
  done
  if [ -f "$RECORD" ] && diff -u "$RECORD" "$new"; then
    log "install/oci-digests.txt is unchanged"
    return 0
  fi
  cp "$new" "$RECORD"
  chmod 644 "$RECORD"
  log "updated install/oci-digests.txt"
}

# check_agentgateway_digests: every pinned digest of an agentgateway image must be what the registry serves.
check_agentgateway_digests() {
  local failed=0 entry name var want got
  for entry in "controller AGENTGATEWAY_CONTROLLER_DIGEST" "agentgateway AGENTGATEWAY_PROXY_DIGEST"; do
    name="${entry% *}"
    var="${entry#* }"
    want="${!var:-}"
    if ! got="$(registry_digest "$REGISTRY" "$name" "v$AGENTGATEWAY_VERSION")"; then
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
    "" | --update | --update-digests) ;;
    *)
      log "usage: drift.sh [--update | --update-digests]"
      exit 2
      ;;
  esac
  [ "$mode" = "--update-digests" ] || require_cmd kagent "run hack/tools.sh"
  SCRATCH="$(mktemp -d)"
  trap 'rm -rf "$SCRATCH"' EXIT
  if [ "$mode" = "--update-digests" ]; then
    update_digests
    return 0
  fi
  fresh="$SCRATCH/out"
  if [ "$mode" = "--update" ]; then
    export_into "$fresh"
    rm -rf "$COMMITTED"
    mkdir -p "$(dirname "$COMMITTED")"
    cp -R "$fresh" "$COMMITTED"
    chmod -R u+rwX,go+rX "$COMMITTED" # the CLI writes 0600 files and a 0700 directory
    log "updated install/kagent-export"
    return 0
  fi

  # The record first, and both are reported: a chart whose tag moved can change the export too, and the
  # export's diff alone would not say why.
  local record_ok=1 export_ok=1
  check_record || {
    record_ok=0
    log "install/oci-digests.txt is stale or unverifiable: a tag moved upstream or a registry did not answer. Find out why before you run hack/drift.sh --update-digests (AGENTS.md, Versions)"
  }
  export_into "$fresh"
  [ -d "$COMMITTED" ] || die "install/kagent-export is missing; run hack/drift.sh --update"
  diff -ru "$COMMITTED" "$fresh" || {
    export_ok=0
    log "install/kagent-export has drifted; review the diff above, then run hack/drift.sh --update"
  }
  check_agentgateway_digests
  [ "$record_ok" -eq 1 ] && [ "$export_ok" -eq 1 ] || die "drift found, see above"
  log "no drift"
}

main "$@"
