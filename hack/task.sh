#!/bin/bash -p
# Runs one task on a kagent agent through the orchestration gateway over A2A (JSON-RPC SendMessage, then
# GetTask until the task ends) and prints the agent's reply.
#   hack/task.sh [--agent NAME] "TASK"     (agent defaults to "sample")
# With no DRYDOCK_GATEWAY_URL it uses the private gateway make up installs on kind: a kubectl port-forward on
# a free loopback port for this run, and the CA from the gateway's TLS Secret (use_local_gateway).
# DRYDOCK_GATEWAY_URL, to reach a deployed gateway instead, is its bare HTTPS origin; DRYDOCK_GATEWAY_CA,
# when set, the absolute path of the PEM file curl trusts for it (--cacert), else the system's trust
# store. KAGENT_TASK_TIMEOUT
# (seconds, default 600, at most 7200) bounds submission and polling.
# The bearer is a ServiceAccount token for kagent/drydock-orchestrator (audience kagent-invocation, which
# the gateway's filter checks with TokenReview), minted for this run for the length of the timeout and kept
# in a shell variable only: never in a file, an argument list or a log line; curl reads it from a config on
# stdin, and it is redacted from anything the gateway sends back.
# The script re-executes itself once under env -i (clean_env), keeping only the three variables above.
# kubectl (which mints the token) and jq are the binaries make tools verified (trusted_tool), and kubectl
# reaches the cluster through a kubeconfig of its own (use_cluster_kubeconfig); curl, which receives the
# token, and everything else come from the system directories, never from .bin.
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "KAGENT_TASK_TIMEOUT DRYDOCK_GATEWAY_URL DRYDOCK_GATEWAY_CA" "$@"
# shellcheck disable=SC1091
. "$ROOT/hack/gateway-client.sh"

TIMEOUT="${KAGENT_TASK_TIMEOUT:-600}"
TIMEOUT_MAX=7200
REQUEST_TIMEOUT=85
KUBECTL=""
JQ=""

usage() {
  log 'usage: task.sh [--agent NAME] "TASK"'
  exit 2
}

cleanup() {
  TOKEN=""
  stop_local_gateway
  remove_private_dirs
}

# jq is the verified binary resolved in main.
jq() {
  "$JQ" "$@"
}

send_request() {
  local url="$1" request="$2" timeout="$3"
  local tls=()
  [ -z "${DRYDOCK_GATEWAY_CA-}" ] || tls=(--cacert "$DRYDOCK_GATEWAY_CA")
  # The authorization header travels in a curl config on stdin (printf is a builtin, so the token is in no
  # argument list). -q first: no .curlrc is read. No proxy, no redirect, HTTPS only.
  printf 'header = "Authorization: Bearer %s"\n' "$TOKEN" |
    curl -q --silent --include --config - --noproxy '*' --proto '=https' \
      --max-redirs 0 --max-time "$timeout" ${tls[@]+"${tls[@]}"} \
      -H 'Content-Type: application/json' -H 'A2A-Version: 1.0' \
      --data-binary "$request" --write-out '\n%{http_code}' "$url" 2>/dev/null
}

gateway_body() (
  local response="$1" headers line status edge="" separator=$'\r\n\r\n'
  while [[ "$response" == HTTP/* && "$response" == *"$separator"* ]]; do
    headers="${response%%"$separator"*}"
    response="${response#*"$separator"}"
    status="${headers%%$'\r\n'*}"
    if [[ "$status " == HTTP/*" 1"[0-9][0-9]" "* ]]; then
      continue
    fi
    shopt -s nocasematch
    while IFS= read -r line; do
      line="${line%$'\r'}"
      if [[ "${line%%:*}" == x-drydock-edge ]]; then
        [ -z "$edge" ] || die "the gateway returned multiple X-Drydock-Edge headers"
        edge="${line#*:}"
        edge="${edge#"${edge%%[![:blank:]]*}"}"
        edge="${edge%"${edge##*[![:blank:]]}"}"
        [ "$edge" = agentgateway ] || die "the response has an invalid X-Drydock-Edge header"
      fi
    done < <(printf '%s\n' "$headers")
    [ "$edge" = agentgateway ] || break
    printf '%s' "$response"
    return 0
  done
  die "the response is missing X-Drydock-Edge: agentgateway"
)

redact_token() {
  printf '%s' "${1//"$TOKEN"/[redacted]}"
}

call_rpc() {
  local url="$1" request="$2" id="$3" out code body envelope detail
  local remaining=$((TIMEOUT - SECONDS))
  [ "$remaining" -gt 0 ] || die "the task exceeded KAGENT_TASK_TIMEOUT"
  if [ "$remaining" -gt "$REQUEST_TIMEOUT" ]; then
    remaining="$REQUEST_TIMEOUT"
  fi
  out="$(send_request "$url" "$request" "$remaining")" ||
    die "request to the orchestration gateway failed; check the URL and TLS trust"
  code="${out##*$'\n'}"
  case "$code" in
    200) body="$(gateway_body "${out%$'\n'*}")" || return 1 ;;
    3[0-9][0-9]) die "the gateway returned a redirect (HTTP $code)" ;;
    401 | 403) die "the gateway rejected this caller (HTTP $code); is $GATEWAY_NS/$GATEWAY_SERVICE_ACCOUNT among the gateway's allowed subjects, and the agent among its allowed agents?" ;;
    [0-9][0-9][0-9]) die "the gateway answered HTTP $code" ;;
    *) die "invalid HTTP status from the gateway" ;;
  esac
  envelope="$(printf '%s' "$body" | jq -ces --arg id "$id" '
    select(length == 1) | .[0] |
    select(type == "object" and .jsonrpc == "2.0" and .id == $id) |
    select((has("error") and (.error | type == "object") and (has("result") | not)) or
      (has("result") and (.result | type == "object") and (has("error") | not)))' 2>/dev/null)" ||
    die "the gateway answered 200 without a valid JSON-RPC response"
  if detail="$(printf '%s' "$envelope" | jq -er 'select(has("error")) | .error.message // "unknown JSON-RPC error"' 2>/dev/null)"; then
    die "JSON-RPC error: $(redact_token "$detail")"
  fi
  printf '%s' "$envelope" | jq -c '.result'
}

task_fields() {
  printf '%s' "$1" | jq -er '
    [.id, .contextId, .status.state] |
    select(all(.[]; type == "string" and test("\\A[A-Za-z0-9._:-]{1,128}\\z"))) |
    @tsv' 2>/dev/null
}

report_reply() {
  local reply="$1" state="$2" text detail
  text="$(printf '%s' "$reply" |
    jq -r '[.artifacts[]?.parts[]?.text, .parts[]?.text] | map(select(. != null)) | join("\n")' 2>/dev/null)"
  if [ "$state" = TASK_STATE_COMPLETED ]; then
    printf '%s\n' "$(redact_token "$text")"
    return 0
  fi
  detail="$(printf '%s' "$reply" | jq -r '[.status.message.parts[]?.text] | join(" ")' 2>/dev/null)"
  [ -z "$text" ] || printf '%s\n' "$(redact_token "$text")"
  log "task ended in $(redact_token "$state${detail:+: $detail}")"
  return 1
}

poll_task() {
  local url="$1" task="$2" fields task_id context_id state request next_id next_context
  fields="$(task_fields "$task")" || die "SendMessage did not confirm a task ID, context ID and state"
  IFS=$'\t' read -r task_id context_id state <<<"$fields"
  request="$(jq -nc --arg task "$task_id" '{jsonrpc: "2.0", id: "2", method: "GetTask", params: {id: $task}}')"
  while [[ "$state" = TASK_STATE_SUBMITTED || "$state" = TASK_STATE_WORKING ]]; do
    sleep 1
    if ! task="$(call_rpc "$url" "$request" 2)" || ! fields="$(task_fields "$task")"; then
      die "GetTask did not confirm the outcome of task $(redact_token "$task_id") in context $(redact_token "$context_id")"
    fi
    IFS=$'\t' read -r next_id next_context state <<<"$fields"
    [ "$next_id" = "$task_id" ] && [ "$next_context" = "$context_id" ] ||
      die "GetTask returned a different task or context for task $(redact_token "$task_id") in context $(redact_token "$context_id")"
  done
  report_reply "$task" "$state"
}

submit_task() {
  local url="$1" prompt="$2" message_id request result reply
  message_id="task-$(date +%s)-$$-$RANDOM"
  request="$(jq -nc --arg task "$prompt" --arg id "$message_id" \
    '{jsonrpc: "2.0", id: "1", method: "SendMessage",
      params: {message: {messageId: $id, role: "ROLE_USER", parts: [{text: $task}]},
        configuration: {returnImmediately: true}}}')"
  SECONDS=0
  result="$(call_rpc "$url" "$request" 1)" ||
    die "SendMessage did not confirm message $(redact_token "$message_id"); check the gateway before sending it again"
  if reply="$(printf '%s' "$result" | jq -ce 'select(.message == null) | .task | objects' 2>/dev/null)"; then
    poll_task "$url" "$reply"
  elif reply="$(printf '%s' "$result" | jq -ce 'select(.task == null) | .message | select(.role == "ROLE_AGENT")' 2>/dev/null)"; then
    report_reply "$reply" TASK_STATE_COMPLETED
  else
    die "SendMessage did not return a task or an agent reply"
  fi
}

main() {
  local agent="sample" task="" base=""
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
  valid_dns_name "$agent" || die "invalid agent name"
  # A usage error, as on main: exit 2.
  [[ "$TIMEOUT" =~ ^[1-9][0-9]{0,3}$ ]] && [ "$TIMEOUT" -le "$TIMEOUT_MAX" ] || {
    log "error: KAGENT_TASK_TIMEOUT must be a positive number of seconds, at most $TIMEOUT_MAX"
    exit 2
  }
  if [ -n "${DRYDOCK_GATEWAY_URL-}" ]; then
    base="$(gateway_origin)"
    check_gateway_ca
  fi

  KUBECTL="$(trusted_tool kubectl)"
  JQ="$(trusted_tool jq)"
  require_cmd curl "install curl"
  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  use_cluster_kubeconfig
  if [ -z "$base" ]; then
    use_local_gateway
    base="$(gateway_origin)"
  fi
  # The token outlives the whole task: the API server issues at least 10 minutes.
  mint_gateway_token "$((TIMEOUT < 540 ? 600 : TIMEOUT + 60))s"
  log "sending the task to agent $agent"
  submit_task "$base/agents/kagent/$agent" "$task"
}

main "$@"
