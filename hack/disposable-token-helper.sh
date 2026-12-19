#!/bin/bash -p
# Test-only token helper for DRYDOCK_PLATFORM=disposable clusters.
# Mints a short-lived ServiceAccount TokenRequest token for kagent/drydock-orchestrator
# (audience kagent-invocation) via verified .bin/kubectl and hack/existing-admin.sh's
# projected kubeconfig + live kube-system/drydock-e2e-disposable marker check.
#   hack/disposable-token-helper.sh --ttl <600..3600> --caller <orchestrator|task|pr-review>
# Prints the raw bearer token followed by a single newline on stdout; never logs it.
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM DRYDOCK_DISPOSABLE_TRUST_FILE DRYDOCK_DISPOSABLE_TRUST_SHA256 DRYDOCK_GATEWAY_URL" "$@"
# shellcheck disable=SC1091
. "$ROOT/hack/gateway-client.sh"

KUBECTL=""
TOKEN=""

usage() {
  log 'usage: disposable-token-helper.sh --ttl <600..3600> --caller <orchestrator|task|pr-review>'
  exit 2
}

cleanup() {
  TOKEN=""
  remove_private_dirs
}

is_allowed_disposable_origin() {
  local LC_ALL=C origin="$1"
  local label='[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?'
  if [[ "$origin" =~ ^https://disposable\.($label\.)*$label(:[1-9][0-9]{0,4})?$ ]]; then
    return 0
  fi
  if [[ "$origin" =~ ^https://localhost:[1-9][0-9]{0,4}$ ]]; then
    return 0
  fi
  return 1
}

main() {
  local ttl="" caller="" origin="" err token

  if [ "${DRYDOCK_PLATFORM-}" != disposable ]; then
    log "error: disposable-token-helper.sh requires DRYDOCK_PLATFORM=disposable"
    exit 2
  fi

  while [ "$#" -gt 0 ]; do
    case "$1" in
      --ttl)
        [ "$#" -ge 2 ] && [ -z "$ttl" ] || usage
        ttl="$2"
        shift 2
        ;;
      --caller)
        [ "$#" -ge 2 ] && [ -z "$caller" ] || usage
        caller="$2"
        shift 2
        ;;
      *)
        usage
        ;;
    esac
  done

  [[ "$ttl" =~ ^[1-9][0-9]{2,3}$ ]] && [ "$ttl" -ge 600 ] && [ "$ttl" -le 3600 ] || {
    log "error: --ttl must be an integer in 600..3600"
    exit 2
  }
  case "$caller" in
    orchestrator | task | pr-review) ;;
    *)
      log "error: --caller must be orchestrator, task, or pr-review"
      exit 2
      ;;
  esac

  [ -n "${DRYDOCK_GATEWAY_URL-}" ] || {
    log "error: DRYDOCK_GATEWAY_URL is required"
    exit 2
  }
  origin="$(normalize_gateway_origin "$DRYDOCK_GATEWAY_URL")" || {
    log "error: DRYDOCK_GATEWAY_URL must be a bare HTTPS origin"
    exit 2
  }
  is_allowed_disposable_origin "$origin" || {
    log "error: disposable-token-helper.sh accepts only https://disposable.* or https://localhost:<port> origins"
    exit 2
  }

  # Verify disposable trust file digest, enrolled origin, CA digest, and helper identity before kubectl.
  /usr/bin/python3 -I -B "$ROOT/hack/orchestrator-bridge.py" resolve-trust \
    --platform disposable \
    --root "$ROOT" \
    --real-home "$REAL_HOME" \
    --origin "$origin" \
    --disposable-trust-file "${DRYDOCK_DISPOSABLE_TRUST_FILE-}" \
    --disposable-trust-sha256 "${DRYDOCK_DISPOSABLE_TRUST_SHA256-}" >/dev/null || exit 2

  KUBECTL="$(trusted_tool kubectl)"
  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM

  use_cluster_kubeconfig

  err="$(mktemp "$SCRATCH_HOME/stderr.XXXXXX")"
  if ! token="$("$KUBECTL" -n "$GATEWAY_NS" create token "$GATEWAY_SERVICE_ACCOUNT" --audience "$GATEWAY_AUDIENCE" --duration "${ttl}s" 2>"$err")" ||
    [ -z "$token" ]; then
    die "could not mint a disposable token for $GATEWAY_NS/$GATEWAY_SERVICE_ACCOUNT: $(head -c 300 "$err")"
  fi
  [[ "$token" =~ ^[A-Za-z0-9._~+/=-]+$ ]] ||
    die "kubectl printed something that is not a token for $GATEWAY_NS/$GATEWAY_SERVICE_ACCOUNT"
  TOKEN="$token"
  printf '%s\n' "$TOKEN"
  TOKEN=""
}

main "$@"
