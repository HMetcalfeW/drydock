#!/bin/bash -p
# -p: bash ignores SHELLOPTS, BASHOPTS and BASH_ENV from the environment, so an inherited
# `SHELLOPTS=xtrace` cannot trace the token onto stderr.
# Lets a local Claude Code or Codex session drive drydock through kagent's own MCP endpoint
# (/mcp on the controller, port 8083). See docs/orchestrator.md.
#   hack/orchestrator.sh forward [PORT]      foreground port-forward, 127.0.0.1 only (default 18083)
#   hack/orchestrator.sh header              {"Authorization":"Bearer TOKEN"} for Claude Code's headersHelper
#   hack/orchestrator.sh token [DURATION]    a bare token for Codex (default 1h, at most 2h, at least 10m)
#   hack/orchestrator.sh print-config [PORT] the exact `claude mcp add-json` line, the Codex config.toml
#                                            snippet (http_headers_helper) and the `codex mcp add` fallback
# The controller requires a bearer token (a ServiceAccount token, audience kagent-invocation). A token
# is only ever printed on stdout by `header` and `token`, never put on a command line, in a file or in
# a log line. Nothing here writes ~/.claude or ~/.codex: print-config prints, it never runs.
# It mints tokens, so it is on a secret path: it re-executes itself once under env -i (clean_env, no
# variable kept), kubectl is the binary make tools verified (trusted_tool), and kubectl reaches the
# cluster through a kubeconfig written from the verified `kind get kubeconfig`
# (use_cluster_kubeconfig), not .kube/config.
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "" "$@"
# print-config only prints text and reaches no cluster or token, so it runs from any checkout.
[ "${1:-}" = print-config ] || require_committed_tree

# Every kubectl call below runs "$KUBECTL", set by trusted_tool in each command. It is a variable, not a
# function, so the backgrounded port-forward is kubectl itself and PF_PID is the process to kill.
KUBECTL=""
NS=kagent
SERVICE_ACCOUNT=drydock-orchestrator
AUDIENCE=kagent-invocation
SERVICE=svc/kagent-controller
REMOTE_PORT=8083
LOOPBACK=127.0.0.1
DEFAULT_PORT=18083
HEADER_TTL=10m
TOKEN_DEFAULT_TTL=1h
TOKEN_MIN_SECONDS=600
TOKEN_MAX_SECONDS=7200
PF_PID=""
ERR_FILE=""
TOKEN=""

usage() {
  log 'usage: orchestrator.sh forward [--address 127.0.0.1] [PORT] | header | token [DURATION] | print-config [PORT]'
  exit 2
}

cleanup() {
  TOKEN=""
  if [ -n "$PF_PID" ]; then
    kill "$PF_PID" 2>/dev/null || true
    wait "$PF_PID" 2>/dev/null || true
    PF_PID=""
  fi
  [ -z "$ERR_FILE" ] || rm -f "$ERR_FILE"
  ERR_FILE=""
  remove_private_dirs
}

# Prints a duration such as 10m, 1h or 1h30m as seconds. Fails on anything else, including zero. Each
# part is at most five digits, so the arithmetic below cannot wrap around.
duration_seconds() {
  local d="$1" h=0 m=0 s=0
  [[ "$d" =~ ^([0-9]{1,5}h)?([0-9]{1,5}m)?([0-9]{1,5}s)?$ ]] || return 1
  [ -n "$d" ] || return 1
  [ -z "${BASH_REMATCH[1]}" ] || h="${BASH_REMATCH[1]%h}"
  [ -z "${BASH_REMATCH[2]}" ] || m="${BASH_REMATCH[2]%m}"
  [ -z "${BASH_REMATCH[3]}" ] || s="${BASH_REMATCH[3]%s}"
  echo $((10#$h * 3600 + 10#$m * 60 + 10#$s))
}

# Mints a token for the orchestrator ServiceAccount and prints only the token. kubectl's stderr goes
# to ERR_FILE, which cannot hold the token, so a warning never reaches the caller on success and a
# failure is reported in one message. Must run in the current shell for cleanup to see ERR_FILE.
mint_token() {
  local ttl="$1" token
  [ -n "$ERR_FILE" ] || ERR_FILE="$(mktemp "$SCRATCH_HOME/stderr.XXXXXX")"
  if ! token="$("$KUBECTL" -n "$NS" create token "$SERVICE_ACCOUNT" --audience "$AUDIENCE" --duration "$ttl" 2>"$ERR_FILE")" ||
    [ -z "$token" ]; then
    die "could not mint a token for $NS/$SERVICE_ACCOUNT; is the cluster up and the drydock release installed (make profile)? $(head -c 300 "$ERR_FILE")"
  fi
  # A JWT is base64url and dots. Anything else would be broken JSON in the header, or not a token.
  [[ "$token" =~ ^[A-Za-z0-9._~+/=-]+$ ]] || die "kubectl printed something that is not a token for $NS/$SERVICE_ACCOUNT"
  TOKEN="$token"
}

cmd_header() {
  [ "$#" -eq 0 ] || usage
  KUBECTL="$(trusted_tool kubectl)"
  trap cleanup EXIT
  use_cluster_kubeconfig
  mint_token "$HEADER_TTL"
  printf '{"Authorization":"Bearer %s"}\n' "$TOKEN"
}

cmd_token() {
  [ "$#" -le 1 ] || usage
  local ttl="$TOKEN_DEFAULT_TTL" seconds
  [ "$#" -eq 0 ] || ttl="$1"
  seconds="$(duration_seconds "$ttl")" || die "duration '$ttl' is not like 90m, 1h or 1h30m"
  [ "$seconds" -le "$TOKEN_MAX_SECONDS" ] || die "duration $ttl is over the 2h limit; a longer token only lengthens the time a leaked one works"
  [ "$seconds" -ge "$TOKEN_MIN_SECONDS" ] || die "duration $ttl is under 10m, the least the API server issues"
  KUBECTL="$(trusted_tool kubectl)"
  trap cleanup EXIT
  use_cluster_kubeconfig
  mint_token "$ttl"
  printf '%s\n' "$TOKEN"
}

cmd_forward() {
  local address="$LOOPBACK" port="$DEFAULT_PORT" port_set=""
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --address)
        [ "$#" -ge 2 ] || usage
        address="$2"
        shift 2
        ;;
      -*) usage ;;
      *)
        [ -z "$port_set" ] || usage
        port="$1"
        port_set=1
        shift
        ;;
    esac
  done
  [ "$address" = "$LOOPBACK" ] ||
    die "refusing to listen on $address: the forward exposes the whole controller listener, so it binds $LOOPBACK only"
  valid_port "$port" || die "port '$port' is not a number from 1024 to 65535"
  KUBECTL="$(trusted_tool kubectl)"
  trap cleanup EXIT
  trap 'exit 0' INT TERM
  use_cluster_kubeconfig

  "$KUBECTL" -n "$NS" get "$SERVICE" -o name >/dev/null 2>&1 ||
    die "cannot reach $NS/${SERVICE#svc/}; is the cluster up (make up)?"

  log "forwarding http://$LOOPBACK:$port to $NS/${SERVICE#svc/}:$REMOTE_PORT while this runs; the MCP endpoint is http://$LOOPBACK:$port/mcp"
  log "this exposes the whole controller listener on this machine: Ctrl-C when you are done"
  "$KUBECTL" -n "$NS" port-forward --address "$address" "$SERVICE" "$port:$REMOTE_PORT" &
  PF_PID=$!
  # wait returns at once when a trapped signal arrives; when kubectl exits by itself, report why.
  local rc=0
  wait "$PF_PID" || rc=$?
  PF_PID=""
  [ "$rc" -eq 0 ] || die "the port-forward ended with status $rc"
}

# Prints the path ready to sit inside the JSON string of headersHelper, always wrapped in escaped double
# quotes so the shell that runs the helper reads ; & | * ? ( ) < > and spaces as part of the path. A
# character that is special inside double quotes or the single-quoted JSON argument, or any control
# character (a tab breaks the JSON string), is refused.
helper_command() {
  local script="$REAL_HOME/.config/drydock/bin/drydock"
  case "$script" in
    *[\'\"\\\$\`]* | *[[:cntrl:]]*) die "the launcher path $script contains a quote, backslash, dollar sign, backtick or control character, so no helper command can name it; use a home directory without them" ;;
    *) printf '\\"%s\\" header' "$script" ;;
  esac
}

# Prints the Codex config.toml snippet. Codex runs http_headers_helper itself on each connection, so no
# token is in any environment, and the Codex desktop app, which never sees terminal environment
# variables, works too. `codex mcp add` has no flag for it, hence a snippet to paste into
# ~/.codex/config.toml. The command is the script path and the word header; a path with anything but
# letters, digits and _ . / + - may be split by Codex, so then only the fallback below is printed.
codex_snippet() {
  local url="$1" script="$REAL_HOME/.config/drydock/bin/drydock"
  case "$script" in
    *[!A-Za-z0-9_./+-]*)
      printf '# Codex: the launcher path has a character Codex may split a command on, so use the environment fallback below\n'
      return 0
      ;;
  esac
  printf '# Codex (recommended): add this to ~/.codex/config.toml. Codex runs the helper itself and mints a 10 minute\n'
  printf '# token on every connection; no token sits in an environment, and the Codex app, which never sees terminal\n'
  printf '# environment variables, works as well\n'
  printf '[mcp_servers.drydock]\nurl = "%s"\nhttp_headers_helper = "%s header"\n' "$url" "$script"
}

cmd_print_config() {
  [ "$#" -le 1 ] || usage
  local port="${1:-$DEFAULT_PORT}" url helper
  valid_port "$port" || die "port '$port' is not a number from 1024 to 65535"
  url="http://$LOOPBACK:$port/mcp"
  helper="$(helper_command)"
  printf '# The helper is the drydock launcher, which lives outside the checkout: hack/install-launcher.sh <gpg fingerprint> installs it (docs/orchestrator.md)\n'
  printf '# Claude Code: the helper mints a 10 minute token on every connection (recommended)\n'
  printf "claude mcp add-json --scope local drydock '{\"type\":\"http\",\"url\":\"%s\",\"headersHelper\":\"%s\"}'\n" "$url" "$helper"
  codex_snippet "$url"
  # shellcheck disable=SC2016 # the $( is text to print
  printf '# Codex, fallback: reads the token from the environment, so it has to be started from a terminal that has it:\n#   t=$(make -s orchestrator-token) && DRYDOCK_MCP_TOKEN=$t codex\n'
  printf 'codex mcp add drydock --url %s --bearer-token-env-var DRYDOCK_MCP_TOKEN\n' "$url"
}

main() {
  [ "$#" -ge 1 ] || usage
  local cmd="$1"
  shift
  case "$cmd" in
    forward) cmd_forward "$@" ;;
    header) cmd_header "$@" ;;
    token) cmd_token "$@" ;;
    print-config) cmd_print_config "$@" ;;
    *) usage ;;
  esac
}

main "$@"
