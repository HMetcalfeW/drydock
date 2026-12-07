#!/bin/bash -p
# Keep the bearer out of shell traces and utility subprocesses.
set +ax
unset review_gateway_bearer
review_gateway_bearer="${DRYDOCK_GATEWAY_TOKEN-}"
unset DRYDOCK_GATEWAY_TOKEN
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
unset KUBECONFIG DRYDOCK_REVIEW_KUBECONFIG

require_cmd go "install the Go toolchain pinned in go.mod"
scratch="$(mktemp -d)"
client_pid=""
# shellcheck disable=SC2329 # invoked by the EXIT trap
cleanup() {
  if [ -n "$client_pid" ]; then
    kill "$client_pid" 2>/dev/null || true
    wait "$client_pid" 2>/dev/null || true
  fi
  rm -f -- "$scratch/pr-review"
  rmdir -- "$scratch"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

go -C "$ROOT" build -o "$scratch/pr-review" ./cmd/pr-review
DRYDOCK_GATEWAY_TOKEN="$review_gateway_bearer" "$scratch/pr-review" "$@" &
client_pid=$!
unset review_gateway_bearer
status=0
wait "$client_pid" || status=$?
client_pid=""
exit "$status"
