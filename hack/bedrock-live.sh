#!/bin/bash -p
# Usage: DRYDOCK_LIVE=bedrock bedrock-live.sh
# The bounded live check of the bedrock profile. It is the only script that spends money on purpose:
# it sends exactly two requests to the gateway, both to claude-haiku-5-5 with max_tokens 16 (so at
# most 32 output tokens), one non-streaming over /v1/chat/completions and one streaming over
# /v1/messages. No retries, and the counts and the limit are constants: no flag or variable raises
# them. It refuses to run unless DRYDOCK_LIVE=bedrock is set, claude-haiku-5-5 is a Bedrock model, and
# that model has no baseURL (a baseURL means the mock, or somewhere else, not AWS).
# A 200 is not a pass by itself: Bedrock can fail after the status line is sent. The chat reply must hold
# text, and the stream must hold text, carry no error event and end with message_stop. A failure says
# which, never what the model wrote.
# The gateway is reached through `kubectl proxy` on a Unix socket in the private 0700 directory (curl
# --unix-socket), so no other local process can use the cluster-admin identity the proxy carries. Nothing here reads an AWS
# credential: the gateway already holds the Secret that make profile or make bedrock-credentials wrote.
# The script re-executes itself once under env -i (clean_env), keeping only DRYDOCK_LIVE. kubectl and jq
# are the binaries make tools verified (trusted_tool), kubectl reaches the cluster through a kubeconfig of
# its own (use_cluster_kubeconfig), and everything else comes from the system directories, never from .bin:
# kubectl holds the cluster credentials.
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM DRYDOCK_LIVE" "$@"
require_kind_platform

NS=drydock-inference
MODEL=claude-haiku-5-5
readonly MAX_TOKENS=16
PROXY_PID=""
PROXY_LOG=""
PROXY_SOCK=""
KUBECTL=""
JQ=""

# Each filter prints "ok" or what is wrong with a reply, never a word of the reply.
# shellcheck disable=SC2016
readonly CHAT_CHECK='
  if (try (.choices[0].message.content | type == "string" and test("\\S")) catch false) then "ok"
  else "no text in the reply" end'
# Reads the raw stream (jq -Rs). An event that is not a whole JSON object was cut off.
# shellcheck disable=SC2016
readonly STREAM_CHECK='
  [split("\n")[] | select(startswith("data:")) | ltrimstr("data:") | (try fromjson catch null) | objects // {}] |
  if any(.[]; .type == "error") then "an error event in the stream"
  elif (last | .type?) != "message_stop" then "the stream did not end with message_stop"
  elif ([.[] | select(.type == "content_block_delta") | .delta | objects | select(.type == "text_delta") | .text | strings]
    | add // "" | test("\\S") | not) then "no text in the reply"
  else "ok" end'

cleanup() {
  if [ -n "$PROXY_PID" ]; then
    kill "$PROXY_PID" 2>/dev/null || true
    wait "$PROXY_PID" 2>/dev/null || true
  fi
  [ -z "$PROXY_LOG" ] || rm -f "$PROXY_LOG"
  remove_private_dirs
}

# Fails unless the model is a Bedrock model with no baseURL.
check_model() {
  local provider base
  provider="$("$KUBECTL" -n "$NS" get agentgatewaymodel "$MODEL" -o jsonpath='{.spec.provider}' 2>/dev/null)" ||
    die "agentgatewaymodel/$MODEL not found in $NS; run make profile INFERENCE_PROFILE=bedrock first"
  [ "$provider" = Bedrock ] || die "agentgatewaymodel/$MODEL has provider '${provider:-none}', not Bedrock; refusing to run"
  base="$("$KUBECTL" -n "$NS" get agentgatewaymodel "$MODEL" -o jsonpath='{.spec.baseURL}' 2>/dev/null)" ||
    die "cannot read agentgatewaymodel/$MODEL"
  [ -z "$base" ] || die "agentgatewaymodel/$MODEL has a baseURL, so it does not reach AWS; refusing to run"
}

# Starts `kubectl proxy` on a Unix socket inside the private scratch directory (mode 0700), not on a TCP
# port: the proxy carries the cluster-admin identity and answers every client, and no other local
# process or user can reach a socket in a directory only this user can enter. Sets PROXY_SOCK. Not in
# a subshell: cleanup needs the pid.
start_proxy() {
  PROXY_LOG="$(mktemp "$SCRATCH_HOME/proxy-log.XXXXXX")"
  PROXY_SOCK="$SCRATCH_HOME/proxy.sock"
  # A Unix socket path is limited (104 bytes on macOS, 108 on Linux): say so instead of failing in kubectl.
  [ "${#PROXY_SOCK}" -le 100 ] || die "the proxy socket path $PROXY_SOCK is too long for a Unix socket; set a shorter absolute TMPDIR"
  "$KUBECTL" proxy --unix-socket="$PROXY_SOCK" >"$PROXY_LOG" 2>&1 &
  PROXY_PID=$!
  for _ in $(seq 1 300); do
    if [ -S "$PROXY_SOCK" ]; then
      return 0
    fi
    kill -0 "$PROXY_PID" 2>/dev/null || die "kubectl proxy exited early: $(cat "$PROXY_LOG")"
    sleep 0.1
  done
  die "kubectl proxy was not ready after 30 s"
}

# send_request PATH BODY [HEADER]: POSTs once, prints the body, a newline, then the HTTP code.
send_request() {
  local path="$1" body="$2" header="${3:-}" url
  url="http://localhost/api/v1/namespaces/$NS/services/http:inference-gateway:8080/proxy$path"
  if [ -n "$header" ]; then
    curl -q -sS --unix-socket "$PROXY_SOCK" --max-time 120 -X POST -H 'Content-Type: application/json' -H "$header" \
      --data-binary "$body" -w '\n%{http_code}' "$url"
  else
    curl -q -sS --unix-socket "$PROXY_SOCK" --max-time 120 -X POST -H 'Content-Type: application/json' \
      --data-binary "$body" -w '\n%{http_code}' "$url"
  fi
}

# reply_problem KIND BODY: prints "ok", or what is wrong with a chat or stream reply.
reply_problem() {
  local verdict=""
  case "$1" in
    chat) verdict="$(printf '%s' "$2" | "$JQ" -r "$CHAT_CHECK" 2>/dev/null)" || verdict="" ;;
    stream) verdict="$(printf '%s' "$2" | "$JQ" -Rrs "$STREAM_CHECK" 2>/dev/null)" || verdict="" ;;
  esac
  printf '%s' "${verdict:-the reply is not readable JSON}"
}

# live_request KIND LABEL PATH BODY [HEADER]: sends one request, dies on anything but a 200 with a whole
# reply of KIND (chat or stream), and logs the status and the output token count (never the reply text).
live_request() {
  local kind="$1" label="$2" out code body tokens problem
  shift 2
  out="$(send_request "$@")" || die "$label: the request failed before the whole reply arrived (exit $? from curl)"
  code="${out##*$'\n'}"
  body="${out%$'\n'*}"
  [ "$code" = 200 ] || die "$label: HTTP $code: $(printf '%s' "$body" | head -c 400)"
  tokens="$(printf '%s' "$body" | grep -Eo '"(output|completion)_tokens": *[0-9]+' | tail -n 1 | tr -dc '0-9')" || true
  problem="$(reply_problem "$kind" "$body")"
  [ "$problem" = ok ] || die "$label: HTTP $code, but $problem (output tokens: ${tokens:-unknown})"
  # A billed whole reply with no usage field is still a pass; only the count is unknown.
  log "$label: HTTP $code, output tokens: ${tokens:-unknown}"
}

main() {
  local chat messages
  if [ "${DRYDOCK_LIVE:-}" != bedrock ]; then
    log "refusing to run: this check calls AWS and is billed; set DRYDOCK_LIVE=bedrock to run it"
    exit 2
  fi
  KUBECTL="$(trusted_tool kubectl)"
  JQ="$(trusted_tool jq)"
  require_cmd curl "install curl"
  trap cleanup EXIT
  use_cluster_kubeconfig

  check_model
  start_proxy

  chat="{\"model\":\"$MODEL\",\"max_tokens\":$MAX_TOKENS,\"messages\":[{\"role\":\"user\",\"content\":\"Reply with one word.\"}]}"
  messages="{\"model\":\"$MODEL\",\"max_tokens\":$MAX_TOKENS,\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"Reply with one word.\"}]}"
  log "sending request 1 of 2: chat completions, not streaming, max_tokens $MAX_TOKENS"
  live_request chat "chat completions" /v1/chat/completions "$chat"
  log "sending request 2 of 2: messages, streaming, max_tokens $MAX_TOKENS"
  live_request stream "messages (streaming)" /v1/messages "$messages" 'anthropic-version: 2023-06-01'
  log "live check passed: two requests, at most $((2 * MAX_TOKENS)) output tokens"
}

main "$@"
