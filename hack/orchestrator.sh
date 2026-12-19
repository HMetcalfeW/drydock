#!/bin/bash -p
# -p: bash ignores SHELLOPTS, BASHOPTS and BASH_ENV from the environment, so an inherited
# `SHELLOPTS=xtrace` cannot trace the token onto stderr.
# Connects a local Claude Code or Codex session to drydock's orchestration gateway, which serves MCP at
# DRYDOCK_GATEWAY_URL/mcp. See docs/orchestrator.md.
#   hack/orchestrator.sh print-config   the exact `claude mcp add-json` line and the Codex config.toml snippet
#                                       for DRYDOCK_GATEWAY_URL (pure stdio `bridge --origin` on enrolled remote
#                                       or disposable gateways; HTTP + `header` on local kind), or with none
#                                       for the local gateway `forward` serves; runs neither
#   hack/orchestrator.sh forward        (make orchestrator) forwards https://localhost:18443 to the private
#                                       gateway make up installed on kind, writes its CA to
#                                       .kube/orchestration-ca.pem and prints the registration; Ctrl-C stops it
#   hack/orchestrator.sh header         {"Authorization":"Bearer TOKEN"}: local-kind-only header helper
#   hack/orchestrator.sh bridge --origin URL [--ttl 3600]
#                                       fixed-origin MCP stdio bridge for enrolled remote or disposable
#                                       gateways; mints short-lived tokens on tool calls via the enrolled helper
# It mints tokens, so it is on a secret path: it re-executes itself once under env -i (clean_env).
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM DRYDOCK_DISPOSABLE_TRUST_FILE DRYDOCK_DISPOSABLE_TRUST_SHA256 DRYDOCK_GATEWAY_URL DRYDOCK_GATEWAY_CA DRYDOCK_TOKEN_HELPER DRYDOCK_GATEWAY_ACCEPTANCE_ID CLAUDE_CODE_MCP_SERVER_URL" "$@"
# shellcheck disable=SC1091
. "$ROOT/hack/gateway-client.sh"

KUBECTL=""
HEADER_TTL=10m
HELPER_ORIGIN=""
FORWARD_PID=""
BRIDGE_PID=""

usage() {
  log 'usage: orchestrator.sh print-config | forward | header | bridge --origin URL [--ttl SECS]'
  exit 2
}

cleanup() {
  TOKEN=""
  if [ -n "$FORWARD_PID" ]; then
    kill "$FORWARD_PID" 2>/dev/null || true
    wait "$FORWARD_PID" 2>/dev/null || true
    FORWARD_PID=""
  fi
  if [ -n "$BRIDGE_PID" ]; then
    kill "$BRIDGE_PID" 2>/dev/null || true
    wait "$BRIDGE_PID" 2>/dev/null || true
    BRIDGE_PID=""
  fi
  remove_private_dirs
}

# check_helper_endpoint: the URL Claude Code is connecting to, when it says, must be a gateway's /mcp.
# Sets HELPER_ORIGIN to the effective normalized origin (from CLAUDE_CODE_MCP_SERVER_URL if set, else
# DRYDOCK_GATEWAY_URL if set, else empty).
check_helper_endpoint() {
  local url="${CLAUDE_CODE_MCP_SERVER_URL-}" origin="" gw_origin=""
  HELPER_ORIGIN=""
  if [ -n "$url" ]; then
    if [ "$url" = "${url%/mcp}" ] || ! origin="$(normalize_gateway_origin "${url%/mcp}")"; then
      die "the Claude Code MCP server is not an HTTPS gateway's /mcp endpoint; remove the old drydock registration and rerun make orchestrator-config"
    fi
    if [ -n "${DRYDOCK_GATEWAY_URL-}" ]; then
      gw_origin="$(gateway_origin)"
      [ "$origin" = "$gw_origin" ] ||
        die "the Claude Code MCP endpoint differs from DRYDOCK_GATEWAY_URL; rerun make orchestrator-config"
    fi
    HELPER_ORIGIN="$origin"
  elif [ -n "${DRYDOCK_GATEWAY_URL-}" ]; then
    HELPER_ORIGIN="$(gateway_origin)"
  fi
}

cmd_header() {
  [ "$#" -eq 0 ] || usage
  check_helper_endpoint
  if [ "${DRYDOCK_PLATFORM:-kind}" != kind ]; then
    log "error: orchestrator.sh header is supported only on local kind origins; use hack/orchestrator.sh bridge for remote or disposable gateways"
    exit 2
  fi
  if [ -n "$HELPER_ORIGIN" ] && ! is_loopback_origin "$HELPER_ORIGIN"; then
    log "error: orchestrator.sh header is supported only on local kind loopback origins; use hack/orchestrator.sh bridge for remote gateways"
    exit 2
  fi
  if [ -n "${DRYDOCK_TOKEN_HELPER-}" ]; then
    log "error: DRYDOCK_TOKEN_HELPER is not allowed on local kind origins"
    exit 2
  fi
  KUBECTL="$(trusted_tool kubectl)"
  trap cleanup EXIT
  use_cluster_kubeconfig
  mint_gateway_token "$HEADER_TTL" orchestrator
  printf '{"Authorization":"Bearer %s"}\n' "$TOKEN"
}

validate_checkout_script() {
  local script="$ROOT/hack/orchestrator.sh"
  case "$script" in
    *[\'\"\\\$\`]* | *[[:cntrl:]]*) die "the checkout path contains a quote, backslash, dollar sign, backtick or control character; move the checkout" ;;
  esac
  printf '%s' "$script"
}

# Prints the path ready to sit inside the JSON string of headersHelper, always wrapped in escaped double
# quotes so the shell that runs the helper reads ; & | * ? ( ) < > and spaces as part of the path. A
# character that is special inside double quotes or the single-quoted JSON argument, or any control
# character (a tab breaks the JSON string), is refused.
helper_command() {
  local script
  script="$(validate_checkout_script)" || return 1
  printf '\\"%s\\" header' "$script"
}

# Prints the Codex config.toml snippet for local kind. Codex runs http_headers_helper itself on each
# connection, so no token is in any environment, and the Codex desktop app, which never sees terminal
# environment variables, works too. `codex mcp add` has no flag for it, hence a snippet to paste into
# ~/.codex/config.toml. The command is the script path and the word header; a path with anything but
# letters, digits and _ . / + - may be split by Codex, so then only a note is printed.
codex_snippet() {
  local url="$1" ca="${2-}" script="$ROOT/hack/orchestrator.sh"
  case "$script" in
    *[!A-Za-z0-9_./+-]*)
      printf '# Codex: the checkout path has a character Codex may split a command on; move the checkout to use Codex\n'
      return 0
      ;;
  esac
  printf '# Codex: add this to ~/.codex/config.toml. Codex runs the helper itself and mints a 10 minute token on every\n'
  printf '# connection; no token sits in an environment, and the Codex app, which never sees terminal environment\n'
  printf '# variables, works as well\n'
  [ -z "$ca" ] || printf "# start Codex with CODEX_CA_CERTIFICATE='%s' codex (the app does not read it)\n" "$ca"
  printf '[mcp_servers.drydock]\nurl = "%s"\nhttp_headers_helper = "%s header"\n' "$url" "$script"
  printf '[mcp_servers.drydock.tools.invoke_agent]\napproval_mode = "prompt"\n'
}

# Prints the Codex config.toml snippet for enrolled remote/disposable gateways (pure stdio bridge +
# explicit per-tool approval for all 7 MCP tools).
codex_remote_snippet() {
  local origin="$1" script="$2" tool
  printf '# Codex: add this to ~/.codex/config.toml (fixed-origin stdio bridge; no token sits in an environment)\n'
  printf '[mcp_servers.drydock]\ncommand = "%s"\nargs = ["bridge", "--origin", "%s"]\n' "$script" "$origin"
  for tool in list_agents prepare_invoke invoke_agent find_invocation list_sessions list_tasks get_task; do
    printf '[mcp_servers.drydock.tools.%s]\napproval_mode = "prompt"\n' "$tool"
  done
}

# Prints the registration for DRYDOCK_GATEWAY_URL, or with none for the local gateway. Enrolled remote
# and disposable gateways unconditionally emit pure stdio transport (`bridge --origin <origin>`) with
# explicit 7-tool approval blocks for both Claude Code and Codex.
cmd_print_config() {
  [ "$#" -eq 0 ] || usage
  resolve_gateway_route "${DRYDOCK_GATEWAY_URL-}"
  if [ "$GATEWAY_ROUTE" = remote ]; then
    local script
    script="$(validate_checkout_script)" || return 1
    printf '# Claude Code: fixed-origin stdio bridge (mints a short-lived token on tool calls via the enrolled helper)\n'
    printf "claude mcp add-json --scope local drydock '{\"type\":\"stdio\",\"command\":\"%s\",\"args\":[\"bridge\",\"--origin\",\"%s\"]}'\n" "$script" "$GATEWAY_ORIGIN"
    printf '# Claude Code: require per-call approval for all 7 tools in .claude/settings.json:\n'
    printf '# {"permissions":{"ask":["mcp__drydock__list_agents","mcp__drydock__prepare_invoke","mcp__drydock__invoke_agent","mcp__drydock__find_invocation","mcp__drydock__list_sessions","mcp__drydock__list_tasks","mcp__drydock__get_task"]}}\n'
    codex_remote_snippet "$GATEWAY_ORIGIN" "$script"
    return 0
  fi

  local url helper ca=""
  helper="$(helper_command)" || return 1
  if [ -n "$GATEWAY_ORIGIN" ]; then
    url="$GATEWAY_ORIGIN/mcp"
  else
    url="$LOCAL_GATEWAY_ORIGIN/mcp"
    ca="$LOCAL_GATEWAY_CA_FILE"
    printf '# The local gateway on kind: keep make orchestrator running while a harness is connected. It forwards\n'
    printf '# %s and writes the gateway'"'"'s CA to %s\n' "$LOCAL_GATEWAY_ORIGIN" "$ca"
  fi
  printf '# Claude Code: the helper mints a 10 minute token on every connection\n'
  [ -z "$ca" ] || printf "# start Claude Code with NODE_EXTRA_CA_CERTS='%s' claude\n" "$ca"
  printf "claude mcp add-json --scope local drydock '{\"type\":\"http\",\"url\":\"%s\",\"headersHelper\":\"%s\"}'\n" "$url" "$helper"
  printf '# Claude Code: require per-call approval in .claude/settings.json:\n'
  printf '# {"permissions":{"ask":["mcp__drydock__invoke_agent"]}}\n'
  codex_snippet "$url" "$ca"
}

cmd_bridge() {
  local raw_origin="" ttl=3600 have_ttl="" gw_origin="" status=0
  local -a bridge_args
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --origin)
        [ "$#" -ge 2 ] && [ -z "$raw_origin" ] || usage
        raw_origin="$2"
        shift 2
        ;;
      --ttl)
        [ "$#" -ge 2 ] && [ -z "$have_ttl" ] || usage
        ttl="$2"
        have_ttl=1
        shift 2
        ;;
      *)
        usage
        ;;
    esac
  done
  [ -n "$raw_origin" ] || usage
  [[ "$ttl" =~ ^[1-9][0-9]{2,3}$ ]] && [ "$ttl" -ge 600 ] && [ "$ttl" -le 3600 ] || {
    log "error: --ttl must be an integer in 600..3600"
    exit 2
  }
  validate_acceptance_id "${DRYDOCK_GATEWAY_ACCEPTANCE_ID-}"
  resolve_gateway_route "$raw_origin"
  if [ "$GATEWAY_ROUTE" != remote ]; then
    log "error: orchestrator.sh bridge requires an enrolled remote or disposable gateway origin"
    exit 2
  fi
  if [ -n "${DRYDOCK_GATEWAY_URL-}" ]; then
    gw_origin="$(/usr/bin/python3 -I -B "$ROOT/hack/orchestrator-bridge.py" normalize-origin --origin="$DRYDOCK_GATEWAY_URL")" || exit 2
    [ "$gw_origin" = "$GATEWAY_ORIGIN" ] || {
      log "error: --origin differs from DRYDOCK_GATEWAY_URL"
      exit 2
    }
  fi

  bridge_args=(
    bridge
    --origin "$GATEWAY_ORIGIN"
    --ttl "$ttl"
    --root "$ROOT"
    --real-home "$REAL_HOME"
    --platform "${DRYDOCK_PLATFORM:-kind}"
    --scratch-home "$SCRATCH_HOME"
    --system-path "$SYSTEM_PATH"
  )
  if [ "${DRYDOCK_PLATFORM-}" = disposable ]; then
    bridge_args+=(
      --disposable-trust-file "${DRYDOCK_DISPOSABLE_TRUST_FILE-}"
      --disposable-trust-sha256 "${DRYDOCK_DISPOSABLE_TRUST_SHA256-}"
    )
  fi
  [ -z "${DRYDOCK_GATEWAY_ACCEPTANCE_ID-}" ] || bridge_args+=(--acceptance-id "$DRYDOCK_GATEWAY_ACCEPTANCE_ID")
  [ -z "${DRYDOCK_TOKEN_HELPER-}" ] || bridge_args+=(--env-token-helper "$DRYDOCK_TOKEN_HELPER")
  [ -z "${DRYDOCK_GATEWAY_CA-}" ] || bridge_args+=(--env-gateway-ca "$DRYDOCK_GATEWAY_CA")

  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  # Non-interactive bash -p redirects background jobs' stdin to /dev/null unless `<&0` is explicit.
  /usr/bin/python3 -I -B "$ROOT/hack/orchestrator-bridge.py" "${bridge_args[@]}" <&0 &
  BRIDGE_PID=$!
  wait "$BRIDGE_PID" || status=$?
  BRIDGE_PID=""
  return "$status"
}

# forward: serves the local gateway on LOCAL_GATEWAY_ORIGIN until Ctrl-C, for Claude Code and Codex. The CA
# goes to LOCAL_GATEWAY_CA_FILE through a file of its own in .kube, renamed into place. A link at that name
# is removed first, never followed, and anything else that is not a regular file (a directory) is refused,
# so mv never writes through a link or into a directory. A certificate is not a secret.
cmd_forward() {
  require_kind_platform
  [ "$#" -eq 0 ] || usage
  if [ -n "${DRYDOCK_TOKEN_HELPER-}" ]; then
    log "error: DRYDOCK_TOKEN_HELPER is not allowed on local kind origins"
    exit 2
  fi
  [ -z "${DRYDOCK_GATEWAY_URL-}" ] ||
    die "DRYDOCK_GATEWAY_URL names a deployed gateway; make orchestrator forwards only the local one (unset it, or run make orchestrator-config)"
  local dir="$ROOT/.kube" tmp
  KUBECTL="$(trusted_tool kubectl)"
  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  use_cluster_kubeconfig
  [ -e "$dir" ] || [ -L "$dir" ] || mkdir -m 700 "$dir" || die "cannot create $dir"
  { [ -d "$dir" ] && [ ! -L "$dir" ] && owned_by_user_or_root "$dir"; } || die "$dir is not a directory of yours"
  if [ ! -L "$LOCAL_GATEWAY_CA_FILE" ] && [ -e "$LOCAL_GATEWAY_CA_FILE" ] && [ ! -f "$LOCAL_GATEWAY_CA_FILE" ]; then
    die "$LOCAL_GATEWAY_CA_FILE is not a regular file; remove it, and make orchestrator writes the CA there"
  fi
  # The CA a harness trusts is replaced only by one local_gateway_ca accepts; a refused one leaves none.
  # rm removes a link itself, even one to a directory.
  rm -f "$LOCAL_GATEWAY_CA_FILE" || die "cannot remove $LOCAL_GATEWAY_CA_FILE"
  local_gateway_ca "$SCRATCH_HOME/ca.pem"
  tmp="$(mktemp "$dir/.orchestration-ca.XXXXXX")" || die "cannot write to $dir"
  if ! { cat "$SCRATCH_HOME/ca.pem" >"$tmp" && chmod 644 "$tmp" && mv -f "$tmp" "$LOCAL_GATEWAY_CA_FILE"; }; then
    rm -f "$tmp"
    die "cannot write $LOCAL_GATEWAY_CA_FILE"
  fi
  cmd_print_config
  log "forwarding $LOCAL_GATEWAY_ORIGIN to the local orchestration gateway; Ctrl-C stops it"
  "$KUBECTL" -n "$GATEWAY_NS" port-forward --address 127.0.0.1 "svc/$LOCAL_GATEWAY_SERVICE" "$LOCAL_GATEWAY_PORT:443" >&2 &
  FORWARD_PID=$!
  # Ctrl-C ends the script in its trap; the port-forward ending by itself is an error.
  wait "$FORWARD_PID" || true
  FORWARD_PID=""
  die "the port-forward to the local orchestration gateway stopped"
}

main() {
  [ "$#" -ge 1 ] || usage
  local cmd="$1"
  shift
  case "$cmd" in
    header) cmd_header "$@" ;;
    print-config) cmd_print_config "$@" ;;
    bridge) cmd_bridge "$@" ;;
    token) die "orchestrator.sh token was removed: Claude Code and Codex run hack/orchestrator.sh header, which mints a token on every connection; run make orchestrator-config" ;;
    forward) cmd_forward "$@" ;;
    *) usage ;;
  esac
}

main "$@"
