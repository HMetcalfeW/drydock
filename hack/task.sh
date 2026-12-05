#!/usr/bin/env bash
# Runs one task on a kagent agent: creates a session, then invokes it.
#   hack/task.sh [--agent NAME] "TASK"     (agent defaults to "sample")
# Starts a port-forward to the kagent controller when nothing listens on the API port, and stops it
# on exit. KAGENT_API_PORT overrides the port (default 8083, which is also the CLI's default).
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

PORT="${KAGENT_API_PORT:-8083}"
PF_PID=""
PF_LOG=""

usage() {
  log 'usage: task.sh [--agent NAME] "TASK"'
  exit 2
}

cleanup() {
  if [ -n "$PF_PID" ]; then
    kill "$PF_PID" 2>/dev/null || true
    wait "$PF_PID" 2>/dev/null || true
  fi
  [ -z "$PF_LOG" ] || rm -f "$PF_LOG"
}

port_open() {
  (exec 3<>"/dev/tcp/127.0.0.1/$PORT") 2>/dev/null
}

start_port_forward() {
  PF_LOG="$(mktemp)"
  kubectl -n kagent port-forward svc/kagent-controller "$PORT:8083" >"$PF_LOG" 2>&1 &
  PF_PID=$!
  # 60 half-second polls is the 30 s budget.
  for _ in $(seq 1 60); do
    port_open && return 0
    kill -0 "$PF_PID" 2>/dev/null || die "port-forward exited early: $(cat "$PF_LOG")"
    sleep 0.5
  done
  die "port $PORT not open after 30 s: $(cat "$PF_LOG")"
}

main() {
  local agent="sample" task="" session rc=0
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

  require_cmd kubectl "run hack/tools.sh"
  require_cmd kagent "run hack/tools.sh"
  require_cmd jq "run hack/tools.sh"
  trap cleanup EXIT

  if port_open; then
    log "port $PORT already open, reusing it"
  else
    start_port_forward
  fi

  local api="http://127.0.0.1:$PORT"
  session="$(kagent --api-url "$api" agent session create --agent "$agent" -o json | jq -er '.session.id')" ||
    die "could not create a session for agent $agent"
  log "session $session on agent $agent"
  kagent --api-url "$api" agent invoke --session "$session" --task "$task" || rc=$?
  return "$rc"
}

main "$@"
