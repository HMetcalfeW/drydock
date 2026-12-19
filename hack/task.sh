#!/bin/bash -p
# Runs one task on a kagent agent through the orchestration gateway over A2A (JSON-RPC SendMessage, then
# GetTask until the task ends) and prints the agent's reply.
#   hack/task.sh [--agent NAME] [--message-id ID] "TASK"     (agent defaults to "sample")
# With no DRYDOCK_GATEWAY_URL it uses the private gateway make up installs on kind: a kubectl port-forward on
# a free loopback port for this run, and the CA from the gateway's TLS Secret (use_local_gateway).
# DRYDOCK_GATEWAY_URL, to reach a deployed gateway instead, is its bare HTTPS origin; DRYDOCK_GATEWAY_CA,
# when set, the absolute path of the PEM file curl trusts for it (--cacert), else the system's trust
# store. KAGENT_TASK_TIMEOUT
# (seconds, default 600, at most 7200) bounds submission and polling.
# The task goes out as one SendMessage with a message ID that binds itself to the nonce, the gateway, the agent
# and the task text (task-<epoch>-<nonce>-<bind>). kagent treats a repeat of the same message ID as the same
# run: sending the same request again returns the accepted task. So when the answer is lost (no response, a
# 502, 503 or 504) the same bytes are sent again, at most twice more, after 2 and 5 seconds; the script never
# sends a different ID by itself. Whenever a run may exist and the script ends without a task result (the
# outcome stayed unknown, or this is a resume) it prints a hint, and --message-id ID picks the same run up later
# (same agent, task text and gateway, at most a day old). A different task is a new run.
# The bearer is a ServiceAccount token for kagent/drydock-orchestrator (audience kagent-invocation, which
# the gateway's filter checks with TokenReview), minted for this run for the length of the timeout and kept
# in a shell variable only: never in a file, an argument list or a log line; curl reads it from a config on
# stdin, and it is redacted from anything the gateway sends back.
# The script re-executes itself once under env -i (clean_env), keeping only its documented variables.
# kubectl (which mints the token) and jq are the binaries make tools verified (trusted_tool), and kubectl
# reaches the cluster through a kubeconfig of its own (use_cluster_kubeconfig); curl, which receives the
# token, and everything else come from the system directories, never from .bin.
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM DRYDOCK_DISPOSABLE_TRUST_FILE DRYDOCK_DISPOSABLE_TRUST_SHA256 KAGENT_TASK_TIMEOUT DRYDOCK_GATEWAY_URL DRYDOCK_GATEWAY_CA DRYDOCK_TOKEN_HELPER DRYDOCK_GATEWAY_ACCEPTANCE_ID" "$@"
# shellcheck disable=SC1091
. "$ROOT/hack/gateway-client.sh"

TIMEOUT="${KAGENT_TASK_TIMEOUT:-600}"
TIMEOUT_MAX=7200
REQUEST_TIMEOUT=85
MESSAGE_ID_MAX_AGE=86400
MESSAGE_ID_MAX_AHEAD=300
# What the resume hint names; main sets them.
AGENT=""
MESSAGE_ID=""
GATEWAY_LABEL=""
# Set when --message-id was given: a run may already exist, whatever this invocation's first send answers.
RESUMED=""
SEND_ACCEPTANCE_ID=""
POLL_ACCEPTANCE_ID=""
KUBECTL=""
JQ=""

usage() {
  log 'usage: task.sh [--agent NAME] [--message-id ID] "TASK"'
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
  local url="$1" request="$2" timeout="$3" acceptance_id="${4-}"
  local tls=() acc=()
  [ -z "${DRYDOCK_GATEWAY_CA-}" ] || tls=(--cacert "$DRYDOCK_GATEWAY_CA")
  [ -z "$acceptance_id" ] || acc=(-H "X-Drydock-Acceptance-ID: $acceptance_id")
  # The authorization header travels in a curl config on stdin (printf is a builtin, so the token is in no
  # argument list). -q first: no .curlrc is read. No proxy, no redirect, HTTPS only.
  printf 'header = "Authorization: Bearer %s"\n' "$TOKEN" |
    curl -q --silent --include --config - --noproxy '*' --proto '=https' --tlsv1.2 \
      --max-redirs 0 --max-time "$timeout" ${tls[@]+"${tls[@]}"} \
      ${acc[@]+"${acc[@]}"} \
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

# call_rpc reports its class by exit status (it runs in a command substitution): 0 with the JSON result on
# stdout; 75 when the outcome of the request is unknown (no answer, or 502, 503, 504), with a short reason on
# stdout; 76 for a valid JSON-RPC error; 77 for HTTP 409 Conflict (uncorrelated or ambiguous reply; not
# retried); 1 for everything else (the script's own die). No line names a body.
call_rpc() {
  local url="$1" request="$2" id="$3" acceptance_id="${4-}" out code body envelope detail rc=0
  local remaining=$((TIMEOUT - SECONDS))
  [ "$remaining" -gt 0 ] || die "the task exceeded KAGENT_TASK_TIMEOUT"
  if [ "$remaining" -gt "$REQUEST_TIMEOUT" ]; then
    remaining="$REQUEST_TIMEOUT"
  fi
  out="$(send_request "$url" "$request" "$remaining" "$acceptance_id")" || rc=$?
  code="${out##*$'\n'}"
  if [ "$code" = 409 ]; then
    log "the gateway answered HTTP 409; the reply did not correlate with this request and the outcome is not known"
    return 77
  fi
  if [ "$rc" -ne 0 ]; then
    case "$rc" in
      7 | 16 | 18 | 28 | 52 | 55 | 56 | 92)
        log "no answer from the gateway (exit $rc from curl)"
        printf 'exit %s from curl' "$rc"
        return 75
        ;;
    esac
    die "request to the orchestration gateway failed; check the URL and TLS trust"
  fi
  case "$code" in
    200) body="$(gateway_body "${out%$'\n'*}")" || return 1 ;;
    502 | 503 | 504)
      log "the gateway answered HTTP $code; the outcome of this request is not known"
      printf 'HTTP %s' "$code"
      return 75
      ;;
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
    log "error: JSON-RPC error: $(redact_token "$detail")"
    return 76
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

# resume_hint prints, as the last line, how to pick the run up again: same agent, same ID, same text. The task
# text is not echoed.
resume_hint() {
  log "to pick this run up (reusing --message-id may start and bill a second run if the earlier send stalled past kagent's 2-minute setup window): hack/task.sh --agent $AGENT --message-id $MESSAGE_ID \"<the same task text>\""
}

# fail_with_hint is die for a failure after the message may have started a run.
fail_with_hint() {
  log "error: $*"
  resume_hint
  exit 1
}

poll_task() {
  local url="$1" task="$2" fields task_id context_id state request next_id next_context
  fields="$(task_fields "$task")" || fail_with_hint "SendMessage did not confirm a task ID, context ID and state"
  IFS=$'\t' read -r task_id context_id state <<<"$fields"
  request="$(jq -nc --arg task "$task_id" '{jsonrpc: "2.0", id: "2", method: "GetTask", params: {id: $task}}')"
  while [[ "$state" = TASK_STATE_SUBMITTED || "$state" = TASK_STATE_WORKING ]]; do
    sleep 1
    if ! task="$(call_rpc "$url" "$request" 2 "$POLL_ACCEPTANCE_ID")" || ! fields="$(task_fields "$task")"; then
      fail_with_hint "GetTask did not confirm the outcome of task $(redact_token "$task_id") in context $(redact_token "$context_id")"
    fi
    IFS=$'\t' read -r next_id next_context state <<<"$fields"
    [ "$next_id" = "$task_id" ] && [ "$next_context" = "$context_id" ] ||
      fail_with_hint "GetTask returned a different task or context for task $(redact_token "$task_id") in context $(redact_token "$context_id")"
  done
  report_reply "$task" "$state"
}

# send_message sends the one SendMessage request, and up to two more byte-identical copies when the answer is
# lost (exit 75 of call_rpc), after 2 and 5 seconds. A copy carries the same message ID, which kagent treats
# as the same run. It prints the JSON result on stdout.
send_message() {
  local url="$1" request="$2" attempt=0 rc reason result delay
  local delays=(2 5)
  while :; do
    recheck_gateway_generation
    rc=0
    result="$(call_rpc "$url" "$request" 1 "$SEND_ACCEPTANCE_ID")" || rc=$?
    case "$rc" in
      0)
        printf '%s' "$result"
        return 0
        ;;
      75) reason="$result" ;;
      76) reason="JSON-RPC error" ;;
      77)
        resume_hint
        exit 1
        ;;
      *)
        # A run may exist when an earlier send had an unknown outcome or this is a resume.
        if [ "$attempt" -gt 0 ] || [ -n "$RESUMED" ]; then
          resume_hint
        fi
        exit 1
        ;;
    esac
    # Nothing is running when a first send is refused with a JSON-RPC error, unless this is a resume: kagent
    # answers a repeat with one while an earlier dispatch is still live.
    [ "$attempt" -gt 0 ] || [ "$rc" -eq 75 ] || [ -n "$RESUMED" ] || exit 1
    [ "$attempt" -lt "${#delays[@]}" ] ||
      fail_with_hint "no answer to message $MESSAGE_ID after $((attempt + 1)) sends"
    delay="${delays[$attempt]}"
    [ "$((TIMEOUT - SECONDS))" -gt "$delay" ] ||
      fail_with_hint "the task exceeded KAGENT_TASK_TIMEOUT before message $MESSAGE_ID could be sent again"
    attempt=$((attempt + 1))
    log "the answer to message $MESSAGE_ID was lost ($reason); sending the same message again under the same ID ($attempt of ${#delays[@]})"
    sleep "$delay"
  done
}

submit_task() {
  local url="$1" prompt="$2" request result reply
  request="$(jq -nc --arg task "$prompt" --arg id "$MESSAGE_ID" \
    '{jsonrpc: "2.0", id: "1", method: "SendMessage",
      params: {message: {messageId: $id, role: "ROLE_USER", parts: [{text: $task}]},
        configuration: {returnImmediately: true}}}')"
  SECONDS=0
  result="$(send_message "$url" "$request")"
  if reply="$(printf '%s' "$result" | jq -ce 'select(.message == null) | .task | objects' 2>/dev/null)"; then
    poll_task "$url" "$reply"
  elif reply="$(printf '%s' "$result" | jq -ce 'select(.task == null) | .message | select(.role == "ROLE_AGENT")' 2>/dev/null)"; then
    report_reply "$reply" TASK_STATE_COMPLETED
  else
    fail_with_hint "SendMessage did not return a task or an agent reply"
  fi
}

# message_bind is the first 16 hex characters of the SHA-256 of nonce, gateway label, agent and task text, each
# on a line of its own. It ties an ID to what it was made for, so a repeat with other text is refused here:
# kagent compares no content and would return the old task for it.
message_bind() {
  local digest
  digest="$(printf '%s\n%s\n%s\n%s' "$1" "$GATEWAY_LABEL" "$2" "$3" | sha256_of -)" ||
    die "could not compute the message ID"
  [[ "$digest" =~ ^[0-9a-f]{64}$ ]] || die "could not compute the message ID"
  printf '%s' "${digest:0:16}"
}

# new_message_id checks every step: a failed command substitution inside one printf would be swallowed and an ID
# with an empty part sent.
new_message_id() {
  local agent="$1" prompt="$2" nonce epoch bind id
  nonce="$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')" || die "could not read random bytes for the message ID"
  [[ "$nonce" =~ ^[0-9a-f]{32}$ ]] || die "could not read random bytes for the message ID"
  epoch="$(date +%s)" || die "could not read the time for the message ID"
  bind="$(message_bind "$nonce" "$agent" "$prompt")" || exit 1
  id="task-$epoch-$nonce-$bind"
  [[ "$id" =~ ^task-[0-9]{10}-[0-9a-f]{32}-[0-9a-f]{16}$ ]] || die "could not build the message ID"
  printf '%s' "$id"
}

# check_message_id refuses, with exit 2 and before anything is looked up or sent, an ID that is not ours, was
# made for another agent, task text or gateway, or is too old or from the future.
check_message_id() {
  local id="$1" agent="$2" prompt="$3" nonce epoch age want_bind
  [[ "$id" =~ ^task-([0-9]{10})-([0-9a-f]{32})-([0-9a-f]{16})$ ]] || {
    log "error: --message-id is not a message ID this script made (task-<epoch>-<nonce>-<bind>); nothing was sent"
    exit 2
  }
  epoch="${BASH_REMATCH[1]}"
  nonce="${BASH_REMATCH[2]}"
  want_bind="$(message_bind "$nonce" "$agent" "$prompt")" || exit 1
  [ "${BASH_REMATCH[3]}" = "$want_bind" ] || {
    log "error: --message-id was made for another agent, task text or gateway; nothing was sent"
    exit 2
  }
  age=$(($(date +%s) - 10#$epoch))
  [ "$age" -le "$MESSAGE_ID_MAX_AGE" ] || {
    log "error: --message-id is more than a day old; start the task again without it; nothing was sent"
    exit 2
  }
  [ "$age" -ge "-$MESSAGE_ID_MAX_AHEAD" ] || {
    log "error: --message-id is dated in the future; nothing was sent"
    exit 2
  }
}

main() {
  local agent="sample" task="" base="" message_id="" have_id="" poll_hash="" remote_ttl
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --agent)
        [ "$#" -ge 2 ] || usage
        agent="$2"
        shift 2
        ;;
      --message-id)
        [ "$#" -ge 2 ] && [ -z "$have_id" ] || {
          log "error: --message-id takes one ID and may be given once; nothing was sent"
          usage
        }
        message_id="$2"
        have_id=1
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
  if [ -n "${DRYDOCK_GATEWAY_ACCEPTANCE_ID-}" ]; then
    validate_acceptance_id "$DRYDOCK_GATEWAY_ACCEPTANCE_ID"
    SEND_ACCEPTANCE_ID="$DRYDOCK_GATEWAY_ACCEPTANCE_ID"
    poll_hash="$(printf '%s:GetTask' "$DRYDOCK_GATEWAY_ACCEPTANCE_ID" | sha256_of -)" ||
      die "could not derive GetTask acceptance ID"
    [[ "$poll_hash" =~ ^[0-9a-f]{64}$ ]] || die "could not derive GetTask acceptance ID"
    POLL_ACCEPTANCE_ID="drydock-acceptance-${poll_hash:0:32}"
  fi
  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM

  # Exhaustive 3-way origin routing BEFORE TIMEOUT_MAX so remote/disposable caps apply accurately.
  resolve_gateway_route "${DRYDOCK_GATEWAY_URL-}" copy-ca
  if [ "$GATEWAY_ROUTE" = remote ]; then
    TIMEOUT_MAX=3540
    base="$GATEWAY_ORIGIN"
    GATEWAY_LABEL="${base}#gen=${GATEWAY_GENERATION}"
  else
    TIMEOUT_MAX=7200
    if [ -n "$GATEWAY_ORIGIN" ]; then
      base="$GATEWAY_ORIGIN"
      check_gateway_ca
    fi
    # The local gateway's port changes per run, so its ID binds to a fixed label.
    GATEWAY_LABEL="${base:-local-kind}"
  fi

  # A usage error, as on main: exit 2.
  [[ "$TIMEOUT" =~ ^[1-9][0-9]{0,3}$ ]] && [ "$TIMEOUT" -le "$TIMEOUT_MAX" ] || {
    log "error: KAGENT_TASK_TIMEOUT must be a positive number of seconds, at most $TIMEOUT_MAX"
    exit 2
  }
  AGENT="$agent"
  [ -z "$have_id" ] || check_message_id "$message_id" "$agent" "$task"
  RESUMED="$have_id"

  JQ="$(trusted_tool jq)"
  require_cmd curl "install curl"
  if [ "$GATEWAY_ROUTE" = local-kind ]; then
    KUBECTL="$(trusted_tool kubectl)"
  fi
  if [ -z "$have_id" ]; then
    message_id="$(new_message_id "$agent" "$task")" || exit 1
  fi
  MESSAGE_ID="$message_id"
  if [ "$GATEWAY_ROUTE" = local-kind ]; then
    use_cluster_kubeconfig
    if [ -z "$base" ]; then
      use_local_gateway
      base="$(gateway_origin)"
    fi
    # The token outlives the whole task: the API server issues at least 10 minutes.
    mint_gateway_token "$((TIMEOUT < 540 ? 600 : TIMEOUT + 60))s" task
  else
    recheck_gateway_generation
    remote_ttl=$((TIMEOUT + 60))
    [ "$remote_ttl" -ge 600 ] || remote_ttl=600
    [ "$remote_ttl" -le 3600 ] || remote_ttl=3600
    mint_gateway_token "$remote_ttl" task
  fi
  log "sending the task to agent $agent as message $MESSAGE_ID"
  submit_task "$base/agents/kagent/$agent" "$task"
}

main "$@"
