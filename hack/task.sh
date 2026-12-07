#!/bin/bash -p
# Runs one task over A2A. KAGENT_TASK_TIMEOUT bounds submission and polling in
# seconds (default 600).
# Ignore inherited SHELLOPTS and BASH_ENV so the credential cannot be traced.
export -n DRYDOCK_GATEWAY_TOKEN
export -n SHELLOPTS
unset BASH_ENV ENV

# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
# shellcheck disable=SC1091
. "$ROOT/hack/gateway-client.sh"

TIMEOUT="${KAGENT_TASK_TIMEOUT:-600}"
REQUEST_TIMEOUT=85

usage() {
  log 'usage: task.sh [--agent NAME] "TASK"'
  exit 2
}

send_request() {
  local url="$1" request="$2" timeout="$3"
  # Read the authorization header over a pipe. Disable curl's user config and
  # proxies so they cannot alter where the request or credential goes.
  printf 'header = "Authorization: Bearer %s"\n' "$DRYDOCK_GATEWAY_TOKEN" |
    curl --disable --silent --include --config - --noproxy '*' --proto '=https' \
      --max-redirs 0 --max-time "$timeout" \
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
  printf '%s' "${1//"$DRYDOCK_GATEWAY_TOKEN"/[redacted]}"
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
    401 | 403) die "the gateway rejected this caller (HTTP $code); check the credential and agent access" ;;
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
  local agent="sample" task="" base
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
  [[ "$TIMEOUT" =~ ^[1-9][0-9]{0,8}$ ]] || die "KAGENT_TASK_TIMEOUT must be a positive integer number of seconds"

  base="$(gateway_origin)"
  require_gateway_token
  require_cmd curl "install curl"
  require_cmd jq "run hack/tools.sh"
  log "sending the task to agent $agent"
  submit_task "$base/agents/kagent/$agent" "$task"
}

main "$@"
