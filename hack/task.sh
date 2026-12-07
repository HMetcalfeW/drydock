#!/bin/bash -p
# Runs one task on a kagent agent over A2A (JSON-RPC SendMessage) and prints the agent's reply.
#   hack/task.sh [--agent NAME] "TASK"     (agent defaults to "sample")
# The controller requires authentication, and the kagent CLI cannot send a bearer token, so this
# script talks to the controller itself:
#   1. mints a 10 minute ServiceAccount token (audience kagent-invocation) and keeps it in a shell
#      variable only: it is never written to a file or placed on a command line, and curl reads it
#      from a config on stdin so it is not visible in `ps`;
#   2. opens a kubectl port-forward on an ephemeral local port it owns, and kills it on exit;
#   3. POSTs SendMessage to /agents/kagent/NAME and exits 0 only if the task state is COMPLETED.
# KAGENT_TASK_TIMEOUT (seconds, default 600) bounds the request.
# The script re-executes itself once under env -i (clean_env), keeping only KAGENT_TASK_TIMEOUT.
# kubectl (which mints the token) and jq are the binaries make tools verified (trusted_tool), and
# kubectl reaches the cluster through a kubeconfig of its own (use_cluster_kubeconfig); curl, which
# receives the token, and everything else come from the system directories, never from .bin.
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "KAGENT_TASK_TIMEOUT" "$@"
require_committed_tree

NS=kagent
SERVICE_ACCOUNT=drydock-orchestrator
AUDIENCE=kagent-invocation
TIMEOUT="${KAGENT_TASK_TIMEOUT:-600}"
PF_PID=""
PF_LOG=""
PF_PORT=""
TOKEN=""
KUBECTL=""
JQ=""

usage() {
  log 'usage: task.sh [--agent NAME] "TASK"'
  exit 2
}

cleanup() {
  TOKEN=""
  if [ -n "$PF_PID" ]; then
    kill "$PF_PID" 2>/dev/null || true
    wait "$PF_PID" 2>/dev/null || true
  fi
  [ -z "$PF_LOG" ] || rm -f "$PF_LOG"
  remove_private_dirs
}

# jq is the verified binary resolved in main.
jq() {
  "$JQ" "$@"
}

# Prints the token and nothing else; kubectl's own error text goes to the caller's stderr.
mint_token() {
  "$KUBECTL" -n "$NS" create token "$SERVICE_ACCOUNT" --audience "$AUDIENCE" --duration 10m
}

# Starts the port-forward on a port chosen by kubectl (":8083") and sets PF_PORT. It must not run in
# a subshell: cleanup needs PF_PID.
start_port_forward() {
  PF_LOG="$(mktemp "$SCRATCH_HOME/port-forward.XXXXXX")"
  "$KUBECTL" -n "$NS" port-forward --address 127.0.0.1 svc/kagent-controller :8083 >"$PF_LOG" 2>&1 &
  PF_PID=$!
  # 300 polls of 0.1 s is the 30 s budget.
  for _ in $(seq 1 300); do
    PF_PORT="$(sed -n '/^Forwarding from 127\.0\.0\.1:[0-9]/{s/^Forwarding from 127\.0\.0\.1:\([0-9]*\) .*/\1/;p;q;}' "$PF_LOG")"
    [ -z "$PF_PORT" ] || return 0
    kill -0 "$PF_PID" 2>/dev/null || die "port-forward exited early: $(cat "$PF_LOG")"
    sleep 0.1
  done
  die "port-forward not ready after 30 s: $(cat "$PF_LOG")"
}

# POSTs the SendMessage request. The bearer header travels in a curl config on stdin (printf is a
# builtin, so the token is never in an argument list). Prints the body, a newline, then the HTTP code.
send_message() {
  local url="$1" request="$2"
  printf 'header = "Authorization: Bearer %s"\n' "$TOKEN" |
    curl -q -sS -K - --max-time "$TIMEOUT" -X POST \
      -H 'Content-Type: application/json' -H 'A2A-Version: 1.0' \
      --data-binary "$request" -w '\n%{http_code}' "$url"
}

# Reports the JSON-RPC response in $1. Exit 0 only for a completed task.
report() {
  local response="$1" state text detail
  printf '%s' "$response" | jq -e . >/dev/null 2>&1 ||
    die "the controller answered 200 with a body that is not JSON: $(printf '%s' "$response" | head -c 200)"
  if printf '%s' "$response" | jq -e '.error' >/dev/null 2>&1; then
    log "error: $(printf '%s' "$response" | jq -r '.error.message // "unknown JSON-RPC error"')"
    return 1
  fi
  state="$(printf '%s' "$response" |
    jq -r '.result.task.status.state // (if .result.message then "TASK_STATE_COMPLETED" else "" end)')"
  text="$(printf '%s' "$response" |
    jq -r '(.result.task // .result.message // {}) | [.artifacts[]?.parts[]?.text, .parts[]?.text] | map(select(. != null)) | join("\n")')"
  if [ "$state" = TASK_STATE_COMPLETED ]; then
    printf '%s\n' "$text"
    return 0
  fi
  detail="$(printf '%s' "$response" | jq -r '[.result.task.status.message.parts[]?.text] | join(" ")')"
  [ -z "$text" ] || printf '%s\n' "$text"
  log "task ended in ${state:-no task state}${detail:+: $detail}"
  return 1
}

main() {
  local agent="sample" task="" request out code body base
  # A number of seconds and nothing else: it goes to curl --max-time.
  [[ "$TIMEOUT" =~ ^[0-9]{1,5}$ ]] || {
    log "error: KAGENT_TASK_TIMEOUT must be a number of seconds (1 to 5 digits), not '$TIMEOUT'"
    exit 2
  }
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --agent)
        [ "$#" -ge 2 ] || usage
        agent="$2"
        shift 2
        ;;
      -h | --help) usage ;;
      *)
        [ -z "$task" ] || usage
        task="$1"
        shift
        ;;
    esac
  done
  [ -n "$task" ] || usage

  KUBECTL="$(trusted_tool kubectl)"
  require_cmd curl "install curl"
  JQ="$(trusted_tool jq)"
  trap cleanup EXIT
  use_cluster_kubeconfig

  TOKEN="$(mint_token)" ||
    die "could not mint a token for $NS/$SERVICE_ACCOUNT; is the cluster up and drydock release installed (make profile)?"
  [ -n "$TOKEN" ] || die "kubectl returned an empty token for $NS/$SERVICE_ACCOUNT"

  start_port_forward
  base="http://127.0.0.1:$PF_PORT"
  request="$(jq -nc --arg task "$task" --arg id "task-$(date +%s)-$$-$RANDOM" \
    '{jsonrpc: "2.0", id: "1", method: "SendMessage",
      params: {message: {messageId: $id, role: "ROLE_USER", parts: [{text: $task}]}}}')"
  log "sending the task to agent $agent"
  out="$(send_message "$base/agents/$NS/$agent" "$request")" || die "request to the controller failed"
  code="${out##*$'\n'}"
  body="${out%$'\n'*}"
  case "$code" in
    200) ;;
    401 | 403) die "the controller rejected the token (HTTP $code); is mode trusted-proxy with serviceAccount.authority installed?" ;;
    *) die "the controller answered HTTP $code: $(printf '%s' "$body" | head -c 300)" ;;
  esac
  report "$body"
}

main "$@"
