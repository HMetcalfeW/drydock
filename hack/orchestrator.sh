#!/bin/bash -p
# -p: bash ignores SHELLOPTS, BASHOPTS and BASH_ENV from the environment, so an inherited
# `SHELLOPTS=xtrace` cannot trace the token onto stderr.
# Connects a local Claude Code or Codex session to drydock's orchestration gateway, which serves MCP at
# DRYDOCK_GATEWAY_URL/mcp. See docs/orchestrator.md.
#   hack/orchestrator.sh print-config   the exact `claude mcp add-json` line and the Codex config.toml snippet
#                                       (http_headers_helper) for DRYDOCK_GATEWAY_URL; runs neither
#   hack/orchestrator.sh header         {"Authorization":"Bearer TOKEN"}: the header helper both harnesses run
# The gateway's filter checks a ServiceAccount token for kagent/drydock-orchestrator, audience
# kagent-invocation, with TokenReview. `header` mints a 10 minute one on every call and prints it on stdout,
# never on a command line, in a file or in a log line. Claude Code names the server it is connecting to in
# CLAUDE_CODE_MCP_SERVER_URL; when that is set, `header` refuses unless it is an HTTPS origin's /mcp (and
# DRYDOCK_GATEWAY_URL's, when that is set too), so a stale registration of the old plain-HTTP bridge on
# 127.0.0.1 never receives a token. Nothing here writes ~/.claude or ~/.codex: print-config prints.
# It mints tokens, so it is on a secret path: it re-executes itself once under env -i (clean_env, keeping
# DRYDOCK_GATEWAY_URL and CLAUDE_CODE_MCP_SERVER_URL), kubectl is the binary make tools verified
# (trusted_tool), and kubectl reaches the cluster through a kubeconfig written from the verified
# `kind get kubeconfig` (use_cluster_kubeconfig), not .kube/config.
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_GATEWAY_URL CLAUDE_CODE_MCP_SERVER_URL" "$@"
# shellcheck disable=SC1091
. "$ROOT/hack/gateway-client.sh"

KUBECTL=""
HEADER_TTL=10m

usage() {
  log 'usage: orchestrator.sh print-config | header'
  exit 2
}

cleanup() {
  TOKEN=""
  remove_private_dirs
}

# check_helper_endpoint: the URL Claude Code is connecting to, when it says, must be a gateway's /mcp.
check_helper_endpoint() {
  local url="${CLAUDE_CODE_MCP_SERVER_URL-}" origin
  [ -n "$url" ] || return 0
  if [ "$url" = "${url%/mcp}" ] || ! origin="$(normalize_gateway_origin "${url%/mcp}")"; then
    die "the Claude Code MCP server is not an HTTPS gateway's /mcp endpoint; remove the old drydock registration and rerun make orchestrator-config"
  fi
  [ -z "${DRYDOCK_GATEWAY_URL-}" ] || [ "$origin" = "$(gateway_origin)" ] ||
    die "the Claude Code MCP endpoint differs from DRYDOCK_GATEWAY_URL; rerun make orchestrator-config"
}

cmd_header() {
  [ "$#" -eq 0 ] || usage
  check_helper_endpoint
  KUBECTL="$(trusted_tool kubectl)"
  trap cleanup EXIT
  use_cluster_kubeconfig
  mint_gateway_token "$HEADER_TTL"
  printf '{"Authorization":"Bearer %s"}\n' "$TOKEN"
}

# Prints the path ready to sit inside the JSON string of headersHelper, always wrapped in escaped double
# quotes so the shell that runs the helper reads ; & | * ? ( ) < > and spaces as part of the path. A
# character that is special inside double quotes or the single-quoted JSON argument, or any control
# character (a tab breaks the JSON string), is refused.
helper_command() {
  local script="$ROOT/hack/orchestrator.sh"
  case "$script" in
    *[\'\"\\\$\`]* | *[[:cntrl:]]*) die "the checkout path contains a quote, backslash, dollar sign, backtick or control character; move the checkout" ;;
    *) printf '\\"%s\\" header' "$script" ;;
  esac
}

# Prints the Codex config.toml snippet. Codex runs http_headers_helper itself on each connection, so no
# token is in any environment, and the Codex desktop app, which never sees terminal environment
# variables, works too. `codex mcp add` has no flag for it, hence a snippet to paste into
# ~/.codex/config.toml. The command is the script path and the word header; a path with anything but
# letters, digits and _ . / + - may be split by Codex, so then only a note is printed.
codex_snippet() {
  local url="$1" script="$ROOT/hack/orchestrator.sh"
  case "$script" in
    *[!A-Za-z0-9_./+-]*)
      printf '# Codex: the checkout path has a character Codex may split a command on; move the checkout to use Codex\n'
      return 0
      ;;
  esac
  printf '# Codex: add this to ~/.codex/config.toml. Codex runs the helper itself and mints a 10 minute token on every\n'
  printf '# connection; no token sits in an environment, and the Codex app, which never sees terminal environment\n'
  printf '# variables, works as well\n'
  printf '[mcp_servers.drydock]\nurl = "%s"\nhttp_headers_helper = "%s header"\n' "$url" "$script"
}

cmd_print_config() {
  [ "$#" -eq 0 ] || usage
  local url helper
  url="$(gateway_origin)/mcp"
  helper="$(helper_command)"
  printf '# Claude Code: the helper mints a 10 minute token on every connection\n'
  printf "claude mcp add-json --scope local drydock '{\"type\":\"http\",\"url\":\"%s\",\"headersHelper\":\"%s\"}'\n" "$url" "$helper"
  codex_snippet "$url"
}

main() {
  [ "$#" -ge 1 ] || usage
  local cmd="$1"
  shift
  case "$cmd" in
    header) cmd_header "$@" ;;
    print-config) cmd_print_config "$@" ;;
    token) die "orchestrator.sh token was removed: Claude Code and Codex run hack/orchestrator.sh header, which mints a token on every connection; run make orchestrator-config" ;;
    forward) die "the controller bridge was removed: the orchestration gateway serves MCP at DRYDOCK_GATEWAY_URL/mcp (docs/orchestrator.md)" ;;
    *) usage ;;
  esac
}

main "$@"
