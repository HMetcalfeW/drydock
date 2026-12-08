#!/usr/bin/env bash
# Shared by the shell clients of the orchestration gateway (task.sh, orchestrator.sh, pr-review.sh). Each
# sources it after clean_env, so everything here runs in the cleaned environment.

# The caller every client mints a token for, and the audience the gateway's filter checks with
# TokenReview. A token is a Kubernetes TokenRequest token: short-lived, bound to this audience, minted per
# call and never read from the environment, a file or the keyring.
GATEWAY_NS=kagent
GATEWAY_SERVICE_ACCOUNT=drydock-orchestrator
GATEWAY_AUDIENCE=kagent-invocation

valid_ipv6() {
  local addr="$1" tail octet
  local -a octets
  local group='[0-9a-f]{1,4}'
  if [[ "$addr" == *.* ]]; then
    tail="${addr##*:}"
    [[ "$tail" =~ ^(0|[1-9][0-9]{0,2})(\.(0|[1-9][0-9]{0,2})){3}$ ]] || return 1
    IFS=. read -r -a octets <<<"$tail"
    for octet in "${octets[@]}"; do
      [ "$octet" -le 255 ] || return 1
    done
    addr="${addr%:*}:0:0"
  fi
  [[ "$addr" =~ ^$group(:$group){7}$ ]] && return 0
  [[ "$addr" =~ ^($group(:$group){0,6})?::($group(:$group){0,6})?$ ]] || return 1
  local colons="${addr//[!:]/}"
  if [[ "$addr" == ::* || "$addr" == *:: ]]; then
    [ "${#colons}" -le 8 ]
  else
    [ "${#colons}" -le 7 ]
  fi
}

valid_dns_name() {
  local LC_ALL=C name="$1"
  local label='[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?'
  [[ "${#name}" -le 253 && "$name" =~ ^$label(\.$label)*$ ]]
}

normalize_gateway_origin() {
  local LC_ALL=C raw="$1" host port addr
  local origin='^[hH][tT][tT][pP][sS]://([a-zA-Z0-9.-]+|\[[0-9a-fA-F:.]+\])(:([0-9]+))?/?$'
  [[ "${#raw}" -le 512 && "$raw" =~ $origin ]] || return 1
  host="${BASH_REMATCH[1]}"
  port="${BASH_REMATCH[3]:-}"
  host="$(printf '%s' "$host" | tr '[:upper:]' '[:lower:]')"
  if [[ "$host" == \[* ]]; then
    addr="${host:1:${#host}-2}"
    valid_ipv6 "$addr" || return 1
  else
    valid_dns_name "${host%.}" || return 1
  fi
  if [ -n "$port" ]; then
    port="${port#"${port%%[!0]*}"}"
    [[ -n "$port" && "${#port}" -le 5 && "$port" -le 65535 ]] || return 1
    [ "$port" != 443 ] || port=""
  fi
  printf 'https://%s%s\n' "$host" "${port:+:$port}"
}

gateway_origin() {
  require_env DRYDOCK_GATEWAY_URL
  normalize_gateway_origin "$DRYDOCK_GATEWAY_URL" ||
    die "DRYDOCK_GATEWAY_URL must be a bare HTTPS origin, such as https://gateway.example.org"
}

# check_gateway_ca: DRYDOCK_GATEWAY_CA, when set, is the absolute path of the PEM file a client trusts for the
# gateway (curl --cacert); unset, the system's trust store is used. SSL_CERT_FILE and CURL_CA_BUNDLE never
# reach a client: clean_env drops them.
check_gateway_ca() {
  [ -n "${DRYDOCK_GATEWAY_CA-}" ] || return 0
  case "$DRYDOCK_GATEWAY_CA" in
    /*) ;;
    *) die "DRYDOCK_GATEWAY_CA must be an absolute path to a PEM file" ;;
  esac
  [ -f "$DRYDOCK_GATEWAY_CA" ] && [ -r "$DRYDOCK_GATEWAY_CA" ] || die "DRYDOCK_GATEWAY_CA is not a readable file"
}

# mint_gateway_token TTL: mints a token for the gateway caller through the verified kubectl ("$KUBECTL",
# from trusted_tool) and the generated kubeconfig (use_cluster_kubeconfig), and keeps it in the shell
# variable TOKEN only. kubectl's stderr goes to a file in the scratch home, which cannot hold the token, so
# a warning never reaches the caller on success and a failure is one message. Must run in the current
# shell: the token is never printed here.
TOKEN=""
mint_gateway_token() {
  local ttl="$1" token err
  err="$(mktemp "$SCRATCH_HOME/stderr.XXXXXX")"
  if ! token="$("$KUBECTL" -n "$GATEWAY_NS" create token "$GATEWAY_SERVICE_ACCOUNT" --audience "$GATEWAY_AUDIENCE" --duration "$ttl" 2>"$err")" ||
    [ -z "$token" ]; then
    die "could not mint a token for $GATEWAY_NS/$GATEWAY_SERVICE_ACCOUNT; is the cluster up and the drydock release installed (make profile)? $(head -c 300 "$err")"
  fi
  # A JWT is base64url and dots. Anything else would be broken JSON in a header, or not a token.
  [[ "$token" =~ ^[A-Za-z0-9._~+/=-]+$ ]] || die "kubectl printed something that is not a token for $GATEWAY_NS/$GATEWAY_SERVICE_ACCOUNT"
  # shellcheck disable=SC2034 # read by the scripts that source this file
  TOKEN="$token"
}
