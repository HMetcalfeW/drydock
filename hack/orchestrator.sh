#!/bin/bash -p
# Ignore inherited SHELLOPTS and BASH_ENV so the credential cannot be traced.
export -n DRYDOCK_GATEWAY_TOKEN
export -n SHELLOPTS
unset BASH_ENV ENV

# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
# shellcheck disable=SC1091
. "$ROOT/hack/gateway-client.sh"

usage() {
  log 'usage: orchestrator.sh print-config'
  exit 2
}

helper_command() {
  local script="$ROOT/hack/orchestrator.sh"
  case "$script" in
    *[\'\"\\\$\`]* | *$'\n'* | *$'\r'* | *$'\t'*) die "the checkout path contains an unsupported character; move the checkout" ;;
    *) printf '\\"%s\\" header \\"%s\\"' "$script" "$1" ;;
  esac
}

print_config() {
  local origin helper
  origin="$(gateway_origin)"
  helper="$(helper_command "$origin")"
  printf '%s\n' '# Run the line for your harness where you use it. Start the harness with DRYDOCK_GATEWAY_TOKEN exported.'
  printf "claude mcp add-json --scope local drydock '{\"type\":\"http\",\"url\":\"%s/mcp\",\"headersHelper\":\"%s\"}'\n" "$origin" "$helper"
  printf "codex mcp add drydock --url '%s/mcp' --bearer-token-env-var DRYDOCK_GATEWAY_TOKEN\n" "$origin"
}

print_header() {
  local origin
  origin="$(gateway_origin)"
  [ "$1" = "$origin" ] && [ "${CLAUDE_CODE_MCP_SERVER_URL:-$origin/mcp}" = "$origin/mcp" ] ||
    die "the Claude Code MCP endpoint differs from DRYDOCK_GATEWAY_URL; rerun make orchestrator-config"
  require_gateway_token
  printf '{"Authorization":"Bearer %s"}\n' "$DRYDOCK_GATEWAY_TOKEN"
}

case "${1:-}" in
  print-config)
    [ "$#" -eq 1 ] || usage
    print_config
    ;;
  header)
    [ "$#" -eq 2 ] || die "replace the old Claude Code registration using make orchestrator-config"
    print_header "$2"
    ;;
  token | forward)
    die "the controller bridge was removed; set DRYDOCK_GATEWAY_URL and use an operator-issued DRYDOCK_GATEWAY_TOKEN (docs/orchestrator.md)"
    ;;
  *) usage ;;
esac
