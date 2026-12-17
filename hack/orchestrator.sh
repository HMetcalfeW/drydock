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
#                                       .kube/orchestration-ca.pem and prints the registration; Ctrl-C stops it
#   hack/orchestrator.sh header         {"Authorization":"Bearer TOKEN"}: the header helper both harnesses run
#   hack/orchestrator.sh stdio          an MCP server on stdin and stdout for a harness that launches a local command
#                                       (Kiro CLI, the Codex desktop app): forwards each JSON-RPC message to the
#                                       gateway's /mcp with a token minted for that request
# The gateway's filter checks a ServiceAccount token for kagent/drydock-orchestrator, audience
# kagent-invocation, with TokenReview. `header` mints a 10 minute one on every call and prints it on stdout,
# never on a command line, in a file or in a log line. `stdio` mints one for each request and hands it to curl
# in a config on stdin, so the harness never handles a token or the CA; stdout carries only JSON-RPC. Claude
# Code names the server it is connecting to in CLAUDE_CODE_MCP_SERVER_URL; when that is set, `header` refuses
# unless it is an HTTPS origin's /mcp (and DRYDOCK_GATEWAY_URL's, when that is set too), so a stale
# registration of the old plain-HTTP bridge on 127.0.0.1 never receives a token. Nothing here writes ~/.claude,
# ~/.codex or ~/.kiro: print-config prints.
# It mints tokens, so it is on a secret path: it re-executes itself once under env -i (clean_env, keeping
# DRYDOCK_GATEWAY_URL, DRYDOCK_GATEWAY_CA and CLAUDE_CODE_MCP_SERVER_URL), kubectl and jq are the binaries
# make tools verified (trusted_tool), and kubectl reaches the cluster through a kubeconfig written from the
# verified `kind get kubeconfig` (use_cluster_kubeconfig), not .kube/config. curl is the system's.
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_GATEWAY_URL DRYDOCK_GATEWAY_CA CLAUDE_CODE_MCP_SERVER_URL" "$@"
# shellcheck disable=SC1091
. "$ROOT/hack/gateway-client.sh"

KUBECTL=""
JQ=""
HEADER_TTL=10m

usage() {
  log 'usage: orchestrator.sh print-config | forward | header | stdio'
  exit 2
}

FORWARD_PID=""
CURL_PID=""

cleanup() {
  TOKEN=""
  if [ -n "$CURL_PID" ]; then
    kill "$CURL_PID" 2>/dev/null || true
    wait "$CURL_PID" 2>/dev/null || true
    CURL_PID=""
  fi
  stop_local_gateway
  if [ -n "$FORWARD_PID" ]; then
    kill "$FORWARD_PID" 2>/dev/null || true
    wait "$FORWARD_PID" 2>/dev/null || true
    FORWARD_PID=""
  fi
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

# --- stdio -----------------------------------------------------------------------------------------------
# An MCP server on stdin and stdout, for a harness that starts a local command (Kiro CLI, the Codex desktop
# app). The gateway's MCP is stateless, JSON-only and POST-only (internal/orchestration/mcp.go), so a message
# is one POST of the line and its reply one line back: no session id, no event stream. One token is minted for
# each message and lives in TOKEN only while its request runs (a reused one would add expiry and retry logic
# for a saving of one kubectl call), so nothing holds a credential between messages and the harness never
# sees one. File descriptors: 3 is the harness's stdin, 4 its stdout; fd 0 is /dev/null and fd 1 is stderr
# for everything else, so no child of the script can read the harness's messages or write to its stdout.
STDIO_REQUEST_TIMEOUT=300
STDIO_URL=""
STDIO_TLS=()
STDIO_VERSION=""
STDIO_CODE=""

# jq programs, run with --slurp over one input line. STDIO_CLASSIFY prints "KIND INIT VERSION ID": the kind
# (request, notification, response or invalid), "init" for an initialize request, the protocol version in the
# message's _meta (or -), and the id as JSON (null when there is none to answer).
# shellcheck disable=SC2016 # jq programs, not shell expansions
STDIO_CLASSIFY='
  def okid: type == "string" or type == "number";
  def okversion: type == "string" and test("^[0-9]{4}-[0-9]{2}-[0-9]{2}$");
  if length != 1 then "invalid - - null"
  else .[0] |
    if type == "object" and .jsonrpc == "2.0" and (.method | type) == "string" then
      ((.params | objects | ._meta | objects | .["io.modelcontextprotocol/protocolVersion"] | select(okversion)) // "-") as $version |
      (if .method == "initialize" then "init" else "-" end) as $init |
      if has("id") then
        if (.id | okid) then "request \($init) \($version) \(.id | tojson)" else "invalid - - null" end
      else "notification \($init) \($version) null" end
    elif type == "object" and .jsonrpc == "2.0" and (has("result") or has("error")) then "response - - null"
    else "invalid - - \(if type == "object" and (.id | okid) then .id else null end | tojson)" end
  end'
# shellcheck disable=SC2016 # jq programs, not shell expansions
STDIO_REPLY='
  select(length == 1) | .[0] |
  select(type == "object" and .jsonrpc == "2.0" and .id == $id and (has("result") != has("error")) and
    (if has("error") then (.error | type == "object") else true end))'

# stdio_error ID CODE MESSAGE: answers a request with a JSON-RPC error, as one line on the harness's stdout.
# shellcheck disable=SC2016 # a jq program, not a shell expansion
stdio_error() {
  "$JQ" -nc --argjson id "$1" --argjson code "$2" --arg message "$3" \
    '{jsonrpc: "2.0", id: $id, error: {code: $code, message: $message}}' >&4
}

# stdio_mint: TOKEN for one request. mint_gateway_token runs in a command substitution, so its die is a
# failed mint for this request, not the end of the bridge; its message is on stderr.
stdio_mint() {
  TOKEN=""
  if ! TOKEN="$(mint_gateway_token "$HEADER_TTL" && printf '%s' "$TOKEN")"; then
    TOKEN=""
    return 1
  fi
  rm -f "$SCRATCH_HOME"/stderr.*
}

# stdio_header_version INIT VERSION: the MCP-Protocol-Version a request carries in HEADER_VERSION: the version
# in its own _meta, else the one the last initialize negotiated (an initialize itself carries none).
HEADER_VERSION=""
stdio_header_version() {
  HEADER_VERSION=""
  if [ "$2" != - ]; then
    HEADER_VERSION="$2"
  elif [ "$1" != init ]; then
    HEADER_VERSION="$STDIO_VERSION"
  fi
}

# stdio_post LINE VERSION: one POST of LINE to the gateway's /mcp. The token goes to curl in a config on
# stdin (printf is a builtin, so it is in no argument list); -q first, so no .curlrc is read; no proxy, no
# redirect, HTTPS only. The message travels in a file of the private directory because a request can be too
# long for an argument. Leaves the status in STDIO_CODE (000 when curl failed) and the body in response.json.
# curl runs in the background and is waited for, so SIGTERM ends the bridge at once instead of after it.
stdio_post() {
  local request="$SCRATCH_HOME/request.json" response="$SCRATCH_HOME/response.json" status="$SCRATCH_HOME/status"
  local -a extra=()
  [ -z "$2" ] || extra=(-H "MCP-Protocol-Version: $2")
  printf '%s' "$1" >"$request"
  : >"$response"
  : >"$status"
  printf 'header = "Authorization: Bearer %s"\n' "$TOKEN" |
    curl -q --silent --config - --noproxy '*' --proto '=https' --max-redirs 0 --max-time "$STDIO_REQUEST_TIMEOUT" \
      ${STDIO_TLS[@]+"${STDIO_TLS[@]}"} -H 'Content-Type: application/json' \
      -H 'Accept: application/json, text/event-stream' ${extra[@]+"${extra[@]}"} \
      --data-binary "@$request" --output "$response" --write-out '%{http_code}' "$STDIO_URL" >"$status" 2>/dev/null &
  CURL_PID=$!
  wait "$CURL_PID" || true
  CURL_PID=""
  STDIO_CODE=""
  read -r STDIO_CODE <"$status" || true
  [[ "$STDIO_CODE" =~ ^[0-9]{3}$ ]] || STDIO_CODE=000
}

# stdio_failure ID: the JSON-RPC error for the request whose POST did not return a reply.
stdio_failure() {
  case "$STDIO_CODE" in
    000) stdio_error "$1" -32000 "could not reach the orchestration gateway; check DRYDOCK_GATEWAY_URL and its TLS trust" ;;
    401 | 403) stdio_error "$1" -32001 "the gateway rejected this caller (HTTP $STDIO_CODE); is $GATEWAY_NS/$GATEWAY_SERVICE_ACCOUNT among its allowed subjects?" ;;
    2??) stdio_error "$1" -32603 "the gateway answered HTTP $STDIO_CODE without a valid JSON-RPC reply" ;;
    *) stdio_error "$1" -32000 "the gateway answered HTTP $STDIO_CODE" ;;
  esac
}

# stdio_forward_request LINE INIT VERSION ID: forwards a request and answers it: the gateway's reply when it
# is a JSON-RPC response to this id (the SDK also sends its JSON-RPC errors with a 4xx status), else an error.
stdio_forward_request() {
  local line="$1" init="$2" version="$3" id="$4" reply negotiated
  if ! stdio_mint; then
    stdio_error "$id" -32000 "could not mint a token for $GATEWAY_NS/$GATEWAY_SERVICE_ACCOUNT; is the cluster up?"
    return 0
  fi
  stdio_header_version "$init" "$version"
  [ "$init" != init ] || STDIO_VERSION=""
  stdio_post "$line" "$HEADER_VERSION"
  if reply="$("$JQ" -ces --argjson id "$id" "$STDIO_REPLY" <"$SCRATCH_HOME/response.json" 2>/dev/null)" &&
    [[ "$reply" != *"$TOKEN"* ]]; then
    printf '%s\n' "$reply" >&4
    if [ "$init" = init ] && negotiated="$(printf '%s' "$reply" |
      "$JQ" -er '.result.protocolVersion? | select(type == "string" and test("^[0-9]{4}-[0-9]{2}-[0-9]{2}$"))' 2>/dev/null)"; then
      STDIO_VERSION="$negotiated"
    fi
  else
    stdio_failure "$id"
  fi
  TOKEN=""
}

# stdio_forward_notification LINE VERSION: a notification gets no reply; a failure is only logged.
stdio_forward_notification() {
  stdio_header_version - "$2"
  if ! stdio_mint; then
    log "could not mint a token; a notification was dropped"
    return 0
  fi
  stdio_post "$1" "$HEADER_VERSION"
  case "$STDIO_CODE" in 2??) ;; *) log "the gateway did not accept a notification (HTTP $STDIO_CODE)" ;; esac
  TOKEN=""
}

# stdio_message LINE: one line from the harness.
stdio_message() {
  local line="$1" fields kind init version id
  if ! fields="$(printf '%s' "$line" | "$JQ" -rs "$STDIO_CLASSIFY" 2>/dev/null)"; then
    stdio_error null -32700 "Parse error"
    return 0
  fi
  read -r kind init version id <<<"$fields"
  case "$kind" in
    request) stdio_forward_request "$line" "$init" "$version" "$id" ;;
    notification) stdio_forward_notification "$line" "$version" ;;
    response) ;; # the gateway sends no request a harness could answer
    *) stdio_error "$id" -32600 "Invalid Request" ;;
  esac
  # A port-forward that died takes the bridge with it: the harness restarts a stopped server.
  if [ -n "$LOCAL_FORWARD_PID" ] && ! kill -0 "$LOCAL_FORWARD_PID" 2>/dev/null; then
    die "the port-forward to the local orchestration gateway stopped"
  fi
}

cmd_stdio() {
  [ "$#" -eq 0 ] || usage
  exec 3<&0 0</dev/null 4>&1 1>&2
  local base="" line=""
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
  trap 'exit 141' PIPE
  use_cluster_kubeconfig
  if [ -z "$base" ]; then
    use_local_gateway
    base="$(gateway_origin)"
  fi
  STDIO_URL="$base/mcp"
  [ -z "${DRYDOCK_GATEWAY_CA-}" ] || STDIO_TLS=(--cacert "$DRYDOCK_GATEWAY_CA")
  log "bridging MCP on stdin and stdout to $STDIO_URL"
  while IFS= read -r line <&3 || [ -n "$line" ]; do
    line="${line%$'\r'}"
    [[ "$line" =~ ^[[:space:]]*$ ]] || stdio_message "$line"
    line=""
  done
  exit 0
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
}

# Prints the Kiro CLI and Codex desktop app registrations of the stdio bridge. The harness launches the script
# itself, so with the local gateway there is nothing to keep running and no CA to configure; for a deployed
# one the origin goes in the server's environment. command and args are separate fields, so a path with
# spaces needs no quoting; helper_command already refused a path with a quote or a backslash.
stdio_snippets() {
  local script="$ROOT/hack/orchestrator.sh" url="${1-}" kiro_env="" codex_env=""
  if [ -n "$url" ]; then
    kiro_env=$',\n      "env": {"DRYDOCK_GATEWAY_URL": "'"$url"$'"}'
    codex_env=$'\nenv = { DRYDOCK_GATEWAY_URL = "'"$url"$'" }'
  fi
  printf '# Kiro CLI: merge this server into "mcpServers" in ~/.kiro/settings/mcp.json. Kiro starts the bridge, which\n'
  printf '# forwards each message to the gateway with a token minted for that request, so Kiro holds no token or CA.\n'
  printf '# Use Kiro interactively: headless mode (--no-interactive --trust-all-tools) would approve invoke_agent itself\n'
  [ -z "$url" ] || printf '# For a private CA also set DRYDOCK_GATEWAY_CA in env, to the absolute path of its PEM file (Codex: the same)\n'
  printf '{\n  "mcpServers": {\n    "drydock": {\n      "command": "%s",\n      "args": ["stdio"]%s\n    }\n  }\n}\n' "$script" "$kiro_env"
  printf '# Codex desktop app: add this to ~/.codex/config.toml instead of the [mcp_servers.drydock] block above (one\n'
  printf '# drydock server, not both). Codex starts the bridge, so the app needs no CA variable\n'
  printf '[mcp_servers.drydock]\ncommand = "%s"\nargs = ["stdio"]%s\n' "$script" "$codex_env"
}

# Prints the registration for DRYDOCK_GATEWAY_URL, or with none for the local gateway: its loopback origin,
# which `forward` serves, and how each harness trusts the CA `forward` writes (Claude Code reads
# NODE_EXTRA_CA_CERTS, Codex CODEX_CA_CERTIFICATE); then the stdio bridge's registrations.
cmd_print_config() {
  [ "$#" -eq 0 ] || usage
  local url helper origin="" ca=""
  helper="$(helper_command)"
  if [ -n "${DRYDOCK_GATEWAY_URL-}" ]; then
    origin="$(gateway_origin)"
    url="$origin/mcp"
  else
    url="$LOCAL_GATEWAY_ORIGIN/mcp"
    ca="$LOCAL_GATEWAY_CA_FILE"
    printf '# The local gateway on kind: keep make orchestrator running while a harness is connected. It forwards\n'
    printf '# %s and writes the gateway'"'"'s CA to %s\n' "$LOCAL_GATEWAY_ORIGIN" "$ca"
  fi
  printf '# Claude Code: the helper mints a 10 minute token on every connection\n'
  [ -z "$ca" ] || printf "# start Claude Code with NODE_EXTRA_CA_CERTS='%s' claude\n" "$ca"
  printf "claude mcp add-json --scope local drydock '{\"type\":\"http\",\"url\":\"%s\",\"headersHelper\":\"%s\"}'\n" "$url" "$helper"
  codex_snippet "$url" "$ca"
  stdio_snippets "$origin"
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
    stdio) cmd_stdio "$@" ;;
    print-config) cmd_print_config "$@" ;;
    token) die "orchestrator.sh token was removed: Claude Code and Codex run hack/orchestrator.sh header, which mints a token on every connection; run make orchestrator-config" ;;
    forward) cmd_forward "$@" ;;
    *) usage ;;
  esac
}

main "$@"
