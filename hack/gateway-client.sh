#!/usr/bin/env bash
# Shared by the shell clients of the orchestration gateway.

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

require_gateway_token() {
  require_env DRYDOCK_GATEWAY_TOKEN
  [[ "$DRYDOCK_GATEWAY_TOKEN" =~ ^[A-Za-z0-9._~+/=-]+$ ]] ||
    die "DRYDOCK_GATEWAY_TOKEN has invalid bearer characters"
}
