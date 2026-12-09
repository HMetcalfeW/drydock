#!/usr/bin/env bash
# Shared by the shell clients of the orchestration gateway (task.sh, orchestrator.sh, pr-review.sh) and the
# scripts that install it (local-gateway.sh, orchestration-kind.sh). Each sources it after clean_env, so
# everything here runs in the cleaned environment.

# The caller every client mints a token for, and the audience the gateway's filter checks with
# TokenReview. A token is a Kubernetes TokenRequest token: short-lived, bound to this audience, minted per
# call and never read from the environment, a file or the keyring.
GATEWAY_NS=kagent
GATEWAY_SERVICE_ACCOUNT=drydock-orchestrator
GATEWAY_AUDIENCE=kagent-invocation

# The private gateway make up installs on kind (hack/local-gateway.sh): its Service, and the loopback
# origin `make orchestrator` forwards it to for Claude Code and Codex. Its CA is the last certificate of
# the gateway's TLS Secret (local_gateway_ca); `make orchestrator` copies it to LOCAL_GATEWAY_CA_FILE for
# the harnesses.
LOCAL_GATEWAY_SERVICE=orchestration
LOCAL_GATEWAY_PORT=18443
# shellcheck disable=SC2034 # read by orchestrator.sh
LOCAL_GATEWAY_ORIGIN="https://localhost:$LOCAL_GATEWAY_PORT"
# shellcheck disable=SC2034 # read by orchestrator.sh
LOCAL_GATEWAY_CA_FILE="$ROOT/.kube/orchestration-ca.pem"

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

# local_gateway_ca FILE: writes the CA of the local gateway's certificate to FILE: the last certificate of
# the tls.crt chain in the TLS Secret its https listener names (local-gateway.sh puts its CA there, after
# the server certificate), read through the verified kubectl. Only tls.crt is printed; the key is not.
local_gateway_ca() {
  local file="$1" secret chain="$SCRATCH_HOME/gateway-chain.pem"
  secret="$("$KUBECTL" -n "$GATEWAY_NS" get gateway "$LOCAL_GATEWAY_SERVICE" \
    -o 'jsonpath={.spec.listeners[?(@.name=="https")].tls.certificateRefs[0].name}' 2>/dev/null)" || secret=""
  [[ "$secret" =~ ^[a-z0-9]([-a-z0-9]{0,251}[a-z0-9])?$ ]] ||
    die "no orchestration gateway on the local kind cluster; run make orchestration (a step of make up), or set DRYDOCK_GATEWAY_URL to a deployed gateway"
  if ! "$KUBECTL" -n "$GATEWAY_NS" get secret "$secret" -o 'go-template={{index .data "tls.crt" | base64decode}}' \
    >"$chain" 2>/dev/null; then
    die "cannot read the certificate of the gateway's TLS Secret $GATEWAY_NS/$secret; rerun make orchestration"
  fi
  awk '/^-----BEGIN CERTIFICATE-----$/ { block = "" ; inside = 1 }
    inside { block = block $0 "\n" }
    /^-----END CERTIFICATE-----$/ { last = block ; inside = 0 }
    END { printf "%s", last }' "$chain" >"$file"
  rm -f "$chain"
  grep -q -- '-----END CERTIFICATE-----' "$file" ||
    die "the gateway's TLS Secret $GATEWAY_NS/$secret holds no certificate; rerun make orchestration"
}

# gateway_ready: the orchestration Gateway and its HTTPRoute are accepted and programmed for the current
# generation, through the verified kubectl and jq.
# shellcheck disable=SC2016 # jq programs, not shell expansions
gateway_ready() {
  "$KUBECTL" -n "$GATEWAY_NS" get gateway orchestration -o json | "$JQ" -e '
    def ready($type; $gen): any(.[]; .type == $type and .status == "True" and .observedGeneration == $gen);
    .metadata.generation as $gen |
    (.status.conditions | ready("Accepted"; $gen) and ready("Programmed"; $gen)) and
    any(.status.listeners[]?; .name == "https" and .attachedRoutes == 1 and
      (.conditions | ready("ResolvedRefs"; $gen)))
  ' >/dev/null &&
    "$KUBECTL" -n "$GATEWAY_NS" get httproute orchestration -o json | "$JQ" -e '
      def ready($type; $gen): any(.[]; .type == $type and .status == "True" and .observedGeneration == $gen);
      .metadata.generation as $gen |
      any(.status.parents[]?; .parentRef.name == "orchestration" and .parentRef.sectionName == "https" and
        (.conditions | ready("Accepted"; $gen) and ready("ResolvedRefs"; $gen)))
    ' >/dev/null
}

# wait_for_gateway: waits for the filter rollout and gateway_ready, then dies unless the gateway's Service
# stays a private ClusterIP on 443.
wait_for_gateway() {
  local deadline=$((SECONDS + 180))
  "$KUBECTL" -n "$GATEWAY_NS" rollout status deployment/orchestration-filter --timeout=180s ||
    die "the orchestration filter did not roll out"
  until gateway_ready; do
    [ "$SECONDS" -lt "$deadline" ] || die "the orchestration Gateway and HTTPRoute were not accepted and programmed"
    sleep 2
  done
  "$KUBECTL" -n "$GATEWAY_NS" get svc orchestration -o json | "$JQ" -e '
    .spec.type == "ClusterIP" and (.spec.externalIPs // [] | length) == 0 and
    any(.spec.ports[]; .port == 443)
  ' >/dev/null || die "the orchestration Gateway must stay private on port 443"
}

# use_local_gateway: with no DRYDOCK_GATEWAY_URL, finds the gateway make up installed on kind: it opens a
# kubectl port-forward on a free loopback port to its Service (stopped by stop_local_gateway) and sets
# DRYDOCK_GATEWAY_URL to https://localhost:PORT and DRYDOCK_GATEWAY_CA to its CA, in a file in the scratch
# home. Needs KUBECTL and use_cluster_kubeconfig. Nothing is exported.
LOCAL_FORWARD_PID=""
use_local_gateway() {
  local log="$SCRATCH_HOME/gateway-forward.log" ca="$SCRATCH_HOME/gateway-ca.pem" line port="" deadline=$((SECONDS + 30))
  local re='^Forwarding from 127\.0\.0\.1:([0-9]{1,5}) -> '
  local_gateway_ca "$ca"
  : >"$log"
  "$KUBECTL" -n "$GATEWAY_NS" port-forward --address 127.0.0.1 "svc/$LOCAL_GATEWAY_SERVICE" :443 >"$log" 2>&1 &
  LOCAL_FORWARD_PID=$!
  while [ -z "$port" ]; do
    while IFS= read -r line; do
      [[ "$line" =~ $re ]] && port="${BASH_REMATCH[1]}" && break
    done <"$log"
    [ -n "$port" ] && break
    kill -0 "$LOCAL_FORWARD_PID" 2>/dev/null && [ "$SECONDS" -lt "$deadline" ] ||
      die "could not forward a loopback port to the local orchestration gateway; is it installed (make orchestration)?"
    sleep 0.2
  done
  DRYDOCK_GATEWAY_URL="https://localhost:$port"
  DRYDOCK_GATEWAY_CA="$ca"
}

stop_local_gateway() {
  [ -n "$LOCAL_FORWARD_PID" ] || return 0
  kill "$LOCAL_FORWARD_PID" 2>/dev/null || true
  wait "$LOCAL_FORWARD_PID" 2>/dev/null || true
  LOCAL_FORWARD_PID=""
}
