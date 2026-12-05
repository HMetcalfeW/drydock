#!/usr/bin/env bash
# Regenerates the kagent dry-run export into a temp directory and diffs it against the committed
# install/kagent-export/. Fails on drift, which a CLI bump or a config change causes.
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
  log "no drift"
}

main "$@"
