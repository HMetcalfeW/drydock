#!/bin/bash -p
# -p: bash ignores SHELLOPTS, BASHOPTS and BASH_ENV from the environment, so nothing traces the token.
# Runs the PR review client, cmd/pr-review, against the orchestration gateway (docs/pr-review.md):
#   hack/pr-review.sh submit|get|verify-mcp|cancel ...
# DRYDOCK_GATEWAY_URL is the gateway's bare HTTPS origin; DRYDOCK_GATEWAY_CA, when set, the absolute path of
# the PEM file the client trusts for it (else the system's trust store); DRYDOCK_GATEWAY_ACCEPTANCE_ID an
# optional correlation ID for the gateway's access log.
# It hands a credential to a program it builds, so it is on a secret path:
#   - it re-executes itself once under env -i (clean_env), keeping only the three variables above;
#   - it builds the client from the working tree with go from fixed directories, never .bin, under an
#     explicit environment (use_go), after refusing a file git does not track in a package directory the
#     build compiles, or in go.mod and go.sum (check_build_files); tracked files are trusted;
#   - it mints a 10 minute token for kagent/drydock-orchestrator for each call (gateway-client.sh) through
#     the verified kubectl and a kubeconfig of its own, and hands it to the client on its standard input
#     only: never in an environment, an argument list, a file or a log line.
# The client runs with the system PATH, the scratch HOME, no git or kubectl configuration (it runs git on the
# reviewed repository) and the three variables, nothing else.
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_GATEWAY_URL DRYDOCK_GATEWAY_CA DRYDOCK_GATEWAY_ACCEPTANCE_ID" "$@"
# shellcheck disable=SC1091
. "$ROOT/hack/gateway-client.sh"

KUBECTL=""
CLIENT_PID=""

cleanup() {
  TOKEN=""
  if [ -n "$CLIENT_PID" ]; then
    kill "$CLIENT_PID" 2>/dev/null || true
    wait "$CLIENT_PID" 2>/dev/null || true
    CLIENT_PID=""
  fi
  remove_private_dirs
}

main() {
  local client origin status=0 env=()
  origin="$(gateway_origin)"
  check_gateway_ca
  use_go
  check_build_files ./cmd/pr-review
  # shellcheck disable=SC2034 # mint_gateway_token (gateway-client.sh) runs it
  KUBECTL="$(trusted_tool kubectl)"
  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  use_cluster_kubeconfig

  client="$SCRATCH_HOME/pr-review"
  env -i "${GO_ENV[@]}" "$GO" -C "$ROOT" build -mod=readonly -o "$client" ./cmd/pr-review ||
    die "could not build cmd/pr-review"
  announce_gateway "$origin"
  mint_gateway_token 10m

  # The client reads the reviewed commits with git: no git configuration of the user's steers it.
  env=("PATH=$SYSTEM_PATH" "HOME=$SCRATCH_HOME" "LANG=C" "LC_ALL=C" "GIT_CONFIG_NOSYSTEM=1" "GIT_CONFIG_GLOBAL=/dev/null"
    "KUBERC=off" "DRYDOCK_GATEWAY_URL=$DRYDOCK_GATEWAY_URL")
  [ -z "${TMPDIR-}" ] || env+=("TMPDIR=$TMPDIR")
  [ -z "${DRYDOCK_GATEWAY_CA-}" ] || env+=("DRYDOCK_GATEWAY_CA=$DRYDOCK_GATEWAY_CA")
  [ -z "${DRYDOCK_GATEWAY_ACCEPTANCE_ID-}" ] || env+=("DRYDOCK_GATEWAY_ACCEPTANCE_ID=$DRYDOCK_GATEWAY_ACCEPTANCE_ID")
  # The client runs in the background so INT and TERM reach it through cleanup.
  env -i "${env[@]}" "$client" "$@" < <(printf '%s\n' "$TOKEN") &
  CLIENT_PID=$!
  TOKEN=""
  wait "$CLIENT_PID" || status=$?
  CLIENT_PID=""
  return "$status"
}

main "$@"
