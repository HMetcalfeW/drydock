#!/bin/bash -p
# -p: bash ignores SHELLOPTS, BASHOPTS and BASH_ENV from the environment, so an inherited
# `SHELLOPTS=xtrace` cannot trace the token onto stderr.
# Connects a local Claude Code or Codex session to drydock's orchestration gateway, which serves MCP at
# DRYDOCK_GATEWAY_URL/mcp. See docs/orchestrator.md.
#   hack/orchestrator.sh print-config   the exact `claude mcp add-json` line and the Codex config.toml snippet
#                                       (http_headers_helper) for DRYDOCK_GATEWAY_URL, or with none for the
#                                       local gateway `forward` serves; runs neither
#   hack/orchestrator.sh forward        (make orchestrator) forwards https://localhost:18443 to the private
#                                       gateway make up installed on kind, writes its CA to
#                                       .kube/orchestration-ca.pem and prints the registration; Ctrl-C stops it.
#                                       A port-forward binds one gateway pod, so when that pod is replaced it ends:
#                                       forward starts it again (see run_forward) and gives up when it keeps failing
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
clean_env "DRYDOCK_PLATFORM DRYDOCK_GATEWAY_URL CLAUDE_CODE_MCP_SERVER_URL" "$@"
require_kind_platform
# shellcheck disable=SC1091
. "$ROOT/hack/gateway-client.sh"

KUBECTL=""
HEADER_TTL=10m
# How `forward` restarts a port-forward that ended by itself: wait START seconds, doubling up to MAX, between
# restarts; a forward that stayed up STABLE seconds starts the count and the wait over; after MAX_QUICK
# forwards in a row that each ended sooner, forward gives up. Plain assignments, not read from the
# environment: the tests rewrite them in a copy of the script.
FORWARD_BACKOFF_START=1
FORWARD_BACKOFF_MAX=8
FORWARD_STABLE_SECONDS=30
FORWARD_MAX_QUICK=5

usage() {
  log 'usage: orchestrator.sh print-config | forward | header'
  exit 2
}

FORWARD_PID=""

# cleanup stops every background job of this script, not only the one FORWARD_PID names: a signal can land
# between the fork of the port-forward and the assignment of FORWARD_PID.
cleanup() {
  local pids
  TOKEN=""
  pids="$(jobs -p)"
  if [ -n "$pids" ]; then
    # shellcheck disable=SC2086 # a list of pids
    kill $pids 2>/dev/null || true
    wait 2>/dev/null || true
  fi
  FORWARD_PID=""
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

# Prints the registration for DRYDOCK_GATEWAY_URL, or with none for the local gateway: its loopback origin,
# which `forward` serves, and how each harness trusts the CA `forward` writes (Claude Code reads
# NODE_EXTRA_CA_CERTS, Codex CODEX_CA_CERTIFICATE).
cmd_print_config() {
  [ "$#" -eq 0 ] || usage
  local url helper ca=""
  helper="$(helper_command)"
  if [ -n "${DRYDOCK_GATEWAY_URL-}" ]; then
    url="$(gateway_origin)/mcp"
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

# local_port_busy PORT: succeeds when something accepts a connection on 127.0.0.1:PORT. It runs only after the
# port-forward child was reaped, so a listener is another process, never ours.
local_port_busy() {
  (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null
}

# backoff_sleep SECONDS: sleeps in the background and waits, so the INT and TERM traps run at once; cleanup
# stops the sleep through FORWARD_PID.
backoff_sleep() {
  sleep "$1" &
  FORWARD_PID=$!
  wait "$FORWARD_PID" || true
  FORWARD_PID=""
}

# run_forward: runs the port-forward on 127.0.0.1 only and starts it again, on the same local port, whenever
# it ends by itself, which is what happens when the gateway pod it is bound to is replaced (a helm upgrade
# of the Gateway). Ctrl-C and SIGTERM end the script in their traps, never a restart. It gives up when the
# forward keeps ending quickly (the Service is gone, the cluster is down) and when another process took
# the local port in the meantime. Nothing here touches a token: the log lines carry only exit statuses.
run_forward() {
  local quick=0 delay="$FORWARD_BACKOFF_START" started up rc restarted=0 stable
  while :; do
    if [ "$restarted" = 1 ] && local_port_busy "$LOCAL_GATEWAY_PORT"; then
      die "port $LOCAL_GATEWAY_PORT on 127.0.0.1 is in use by another process, so the port-forward cannot restart; stop that process and rerun make orchestrator"
    fi
    restarted=1
    started=$SECONDS
    "$KUBECTL" -n "$GATEWAY_NS" port-forward --address 127.0.0.1 "svc/$LOCAL_GATEWAY_SERVICE" "$LOCAL_GATEWAY_PORT:443" >&2 &
    FORWARD_PID=$!
    rc=0
    wait "$FORWARD_PID" || rc=$?
    FORWARD_PID=""
    up=$((SECONDS - started))
    if [ "$up" -ge "$FORWARD_STABLE_SECONDS" ]; then
      stable=1
      quick=0
      delay="$FORWARD_BACKOFF_START"
    else
      stable=0
      quick=$((quick + 1))
    fi
    if [ "$quick" -ge "$FORWARD_MAX_QUICK" ]; then
      die "the port-forward to the local orchestration gateway stopped $quick times in a row, each within ${FORWARD_STABLE_SECONDS}s (last exit status $rc); is the cluster up (make up) and the gateway installed (make orchestration)?"
    fi
    log "the port-forward to the local orchestration gateway ended (exit status $rc) after ${up}s; restarting in ${delay}s (quick failures in a row: $quick of $FORWARD_MAX_QUICK)"
    backoff_sleep "$delay"
    # The wait grows only while the forward keeps failing quickly.
    if [ "$stable" = 0 ]; then
      delay=$((delay * 2))
      [ "$delay" -le "$FORWARD_BACKOFF_MAX" ] || delay="$FORWARD_BACKOFF_MAX"
    fi
  done
}

# forward: serves the local gateway on LOCAL_GATEWAY_ORIGIN until Ctrl-C, for Claude Code and Codex. The CA
# goes to LOCAL_GATEWAY_CA_FILE through a file of its own in .kube, renamed into place. A link at that name
# is removed first, never followed, and anything else that is not a regular file (a directory) is refused,
# so mv never writes through a link or into a directory. A certificate is not a secret.
cmd_forward() {
  [ "$#" -eq 0 ] || usage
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
  log "forwarding $LOCAL_GATEWAY_ORIGIN to the local orchestration gateway, and again after a gateway pod is replaced; Ctrl-C stops it"
  run_forward
}

main() {
  [ "$#" -ge 1 ] || usage
  local cmd="$1"
  shift
  case "$cmd" in
    header) cmd_header "$@" ;;
    print-config) cmd_print_config "$@" ;;
    token) die "orchestrator.sh token was removed: Claude Code and Codex run hack/orchestrator.sh header, which mints a token on every connection; run make orchestrator-config" ;;
    forward) cmd_forward "$@" ;;
    *) usage ;;
  esac
}

main "$@"
