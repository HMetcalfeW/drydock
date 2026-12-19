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

# is_loopback_origin ORIGIN: succeeds only for a normalized local loopback origin with explicit port
# (https://localhost:<port> or https://127.0.0.1:<port>).
is_loopback_origin() {
  local LC_ALL=C origin="${1-}"
  [[ "$origin" =~ ^https://(localhost|127\.0\.0\.1):([1-9][0-9]{0,4})$ ]] || return 1
  [ "${BASH_REMATCH[2]}" -le 65535 ]
}

# validate_acceptance_id ID: optional; when non-empty must match the gateway's acceptance-ID pattern.
validate_acceptance_id() {
  local LC_ALL=C id="${1-}"
  [ -n "$id" ] || return 0
  if [[ ! "$id" =~ ^drydock-acceptance-[0-9a-f]{32}$ ]]; then
    log "error: DRYDOCK_GATEWAY_ACCEPTANCE_ID must match ^drydock-acceptance-[0-9a-f]{32}$"
    exit 2
  fi
}

# Resolved route state populated by resolve_gateway_route.
# shellcheck disable=SC2034 # read by scripts that source this file
GATEWAY_ROUTE=""
# shellcheck disable=SC2034
GATEWAY_ORIGIN=""
# shellcheck disable=SC2034
GATEWAY_GENERATION=""
# shellcheck disable=SC2034
GATEWAY_TOKEN_HELPER=""
# shellcheck disable=SC2034
GATEWAY_CA_PATH=""
# shellcheck disable=SC2034
GATEWAY_CA_SHA256=""
# shellcheck disable=SC2034
GATEWAY_HELPER_SHA256=""

# resolve_gateway_route [RAW_ORIGIN] [copy-ca]: exhaustive 3-way origin routing:
#   (1) Local kind: DRYDOCK_PLATFORM=kind AND (origin unset OR loopback https://localhost|127.0.0.1:<port>)
#       AND DRYDOCK_TOKEN_HELPER unset (fails closed exit 2 if DRYDOCK_TOKEN_HELPER is set).
#   (2) Enrolled remote / disposable: exact canonical origin match in remote-trust.json (kind|existing) or
#       verified DRYDOCK_DISPOSABLE_TRUST_FILE (disposable) with !disabled. Short-circuits kubectl /
#       use_cluster_kubeconfig; when copy-ca is given, copies verified CA bytes once into
#       $SCRATCH_HOME/remote-ca.pem (0600) and sets DRYDOCK_GATEWAY_CA.
#   (3) Everything else fails closed with exit 2 before invoking kubectl or DRYDOCK_TOKEN_HELPER.
resolve_gateway_route() {
  local raw_origin="${1-}" copy_ca="${2-}" platform="${DRYDOCK_PLATFORM:-kind}" origin=""
  local resolved line key val
  local -a args

  GATEWAY_ROUTE=""
  GATEWAY_ORIGIN=""
  GATEWAY_GENERATION=""
  GATEWAY_TOKEN_HELPER=""
  GATEWAY_CA_PATH=""
  GATEWAY_CA_SHA256=""
  GATEWAY_HELPER_SHA256=""

  if [ -n "$raw_origin" ]; then
    origin="$(normalize_gateway_origin "$raw_origin")" ||
      die "DRYDOCK_GATEWAY_URL must be a bare HTTPS origin, such as https://gateway.example.org"
  fi

  if [ "$platform" = kind ] && { [ -z "$origin" ] || is_loopback_origin "$origin"; }; then
    if [ -n "${DRYDOCK_TOKEN_HELPER-}" ]; then
      log "error: DRYDOCK_TOKEN_HELPER is not allowed on local kind origins"
      exit 2
    fi
    GATEWAY_ROUTE="local-kind"
    GATEWAY_ORIGIN="$origin"
    return 0
  fi

  if [ -z "$origin" ]; then
    log "error: DRYDOCK_GATEWAY_URL is required when DRYDOCK_PLATFORM=$platform"
    exit 2
  fi

  args=(
    resolve-trust
    --platform "$platform"
    --root "$ROOT"
    --real-home "$REAL_HOME"
    --origin "$origin"
  )
  if [ "$platform" = disposable ]; then
    args+=(
      --disposable-trust-file "${DRYDOCK_DISPOSABLE_TRUST_FILE-}"
      --disposable-trust-sha256 "${DRYDOCK_DISPOSABLE_TRUST_SHA256-}"
    )
  fi
  [ -z "${DRYDOCK_TOKEN_HELPER-}" ] || args+=(--env-token-helper "$DRYDOCK_TOKEN_HELPER")
  [ -z "${DRYDOCK_GATEWAY_CA-}" ] || args+=(--env-gateway-ca "$DRYDOCK_GATEWAY_CA")
  if [ "$copy_ca" = copy-ca ]; then
    args+=(--copy-ca-to "$SCRATCH_HOME/remote-ca.pem")
  fi

  if ! resolved="$(/usr/bin/python3 -I -B "$ROOT/hack/orchestrator-bridge.py" "${args[@]}")"; then
    exit 2
  fi

  while IFS= read -r line; do
    [ -n "$line" ] || continue
    key="${line%%=*}"
    val="${line#*=}"
    case "$key" in
      origin) GATEWAY_ORIGIN="$val" ;;
      generation) GATEWAY_GENERATION="$val" ;;
      ca_path) GATEWAY_CA_PATH="$val" ;;
      ca_sha256) GATEWAY_CA_SHA256="$val" ;;
      token_helper_path) GATEWAY_TOKEN_HELPER="$val" ;;
      token_helper_sha256) GATEWAY_HELPER_SHA256="$val" ;;
    esac
  done <<<"$resolved"

  [ -n "$GATEWAY_ORIGIN" ] && [ -n "$GATEWAY_GENERATION" ] &&
    [ -n "$GATEWAY_TOKEN_HELPER" ] && [ -n "$GATEWAY_CA_SHA256" ] && [ -n "$GATEWAY_HELPER_SHA256" ] || {
      log "error: incomplete trust resolution for $origin"
      exit 2
    }

  GATEWAY_ROUTE="remote"
  if [ "$copy_ca" = copy-ca ]; then
    DRYDOCK_GATEWAY_CA="$GATEWAY_CA_PATH"
  fi
}

# recheck_gateway_generation: re-validates live trust (!disabled, generation, CA digest, helper mode/uid/sha256)
# for enrolled remote/disposable origins. No-op on local-kind; exits 2 on any drift or disabling.
recheck_gateway_generation() {
  [ "$GATEWAY_ROUTE" = remote ] || return 0
  local platform="${DRYDOCK_PLATFORM:-kind}"
  local -a args=(
    verify-trust
    --platform "$platform"
    --root "$ROOT"
    --real-home "$REAL_HOME"
    --origin "$GATEWAY_ORIGIN"
    --expected-generation "$GATEWAY_GENERATION"
    --expected-ca-sha256 "$GATEWAY_CA_SHA256"
    --expected-helper-path "$GATEWAY_TOKEN_HELPER"
    --expected-helper-sha256 "$GATEWAY_HELPER_SHA256"
  )
  if [ "$platform" = disposable ]; then
    args+=(
      --disposable-trust-file "${DRYDOCK_DISPOSABLE_TRUST_FILE-}"
      --disposable-trust-sha256 "${DRYDOCK_DISPOSABLE_TRUST_SHA256-}"
    )
  fi
  [ -z "${DRYDOCK_TOKEN_HELPER-}" ] || args+=(--env-token-helper "$DRYDOCK_TOKEN_HELPER")
  /usr/bin/python3 -I -B "$ROOT/hack/orchestrator-bridge.py" "${args[@]}" || exit 2
}

# mint_gateway_token TTL [CALLER]: mints a token for the gateway caller and keeps it in the shell
# variable TOKEN only. On local-kind it uses verified kubectl ("$KUBECTL") and the generated kubeconfig
# (use_cluster_kubeconfig). On remote/disposable origins it re-verifies live trust and invokes the enrolled
# token helper with stdin=/dev/null under a minimal environment, never invoking kubectl. Must run in the
# current shell: the token is never printed here.
TOKEN=""
mint_gateway_token() {
  local ttl="$1" caller="${2:-}" token err ttl_secs duration
  local -a helper_env
  if [ "$GATEWAY_ROUTE" = remote ]; then
    case "$caller" in
      orchestrator | task | pr-review) ;;
      *)
        die "mint_gateway_token requires caller orchestrator, task, or pr-review on remote origins"
        ;;
    esac
    if [[ "$ttl" =~ ^([1-9][0-9]*)m$ ]]; then
      ttl_secs=$((BASH_REMATCH[1] * 60))
    elif [[ "$ttl" =~ ^([1-9][0-9]*)s?$ ]]; then
      ttl_secs="${BASH_REMATCH[1]}"
    else
      die "invalid token TTL '$ttl'"
    fi
    if [ "$ttl_secs" -lt 600 ] || [ "$ttl_secs" -gt 3600 ]; then
      die "remote token TTL must be in 600..3600 seconds (got $ttl_secs)"
    fi
    recheck_gateway_generation
    helper_env=(
      "PATH=$SYSTEM_PATH"
      "HOME=$SCRATCH_HOME"
      "DRYDOCK_REAL_HOME=$REAL_HOME"
      "DRYDOCK_GATEWAY_URL=$GATEWAY_ORIGIN"
      "LANG=C"
      "LC_ALL=C"
    )
    [ -z "${TMPDIR-}" ] || helper_env+=("TMPDIR=$TMPDIR")
    if [ "${DRYDOCK_PLATFORM-}" = disposable ]; then
      helper_env+=(
        "DRYDOCK_PLATFORM=disposable"
        "DRYDOCK_DISPOSABLE_TRUST_FILE=$DRYDOCK_DISPOSABLE_TRUST_FILE"
        "DRYDOCK_DISPOSABLE_TRUST_SHA256=$DRYDOCK_DISPOSABLE_TRUST_SHA256"
      )
    fi
    if ! token="$(env -i "${helper_env[@]}" "$GATEWAY_TOKEN_HELPER" --ttl "$ttl_secs" --caller "$caller" </dev/null 2>/dev/null)" ||
      [ -z "$token" ]; then
      die "token helper failed to mint a token for $GATEWAY_ORIGIN"
    fi
    [[ "$token" =~ ^[A-Za-z0-9._~+/=-]+$ ]] ||
      die "token helper printed something that is not a token for $GATEWAY_ORIGIN"
    # shellcheck disable=SC2034 # read by the scripts that source this file
    TOKEN="$token"
    return 0
  fi

  err="$(mktemp "$SCRATCH_HOME/stderr.XXXXXX")"
  duration="$ttl"
  if [[ "$duration" =~ ^[1-9][0-9]*$ ]]; then
    duration="${duration}s"
  fi
  if ! token="$("$KUBECTL" -n "$GATEWAY_NS" create token "$GATEWAY_SERVICE_ACCOUNT" --audience "$GATEWAY_AUDIENCE" --duration "$duration" 2>"$err")" ||
    [ -z "$token" ]; then
    die "could not mint a token for $GATEWAY_NS/$GATEWAY_SERVICE_ACCOUNT; is the cluster up and the drydock release installed (make profile)? $(head -c 300 "$err")"
  fi
  rm -f "$err"
  # A JWT is base64url and dots. Anything else would be broken JSON in a header, or not a token.
  [[ "$token" =~ ^[A-Za-z0-9._~+/=-]+$ ]] || die "kubectl printed something that is not a token for $GATEWAY_NS/$GATEWAY_SERVICE_ACCOUNT"
  # shellcheck disable=SC2034 # read by the scripts that source this file
  TOKEN="$token"
}

# The only CA a client takes from the cluster: a CA that may sign server certificates for localhost and
# 127.0.0.1 and nothing else (a critical name constraint) and no other CA (pathlen 0). Claude Code and
# Codex trust the CA file for every connection they make (NODE_EXTRA_CA_CERTS, CODEX_CA_CERTIFICATE), so a
# CA that someone with write access to the Secret put there must not be able to vouch for any other host.
#
# Each certificate's extensions, compared as DER and never as openssl's -text rendering (a comment or an
# unknown extension can print any text): "OID CRITICAL VALUE", the OID and the value in hex, CRITICAL 1 or 0.
# These are exactly the ones local-gateway.sh issues, the same with LibreSSL and OpenSSL 3; besides them, a
# certificate may carry only key identifiers (2.5.29.14 and 2.5.29.35, keyid form), each extension once.
# CA: basicConstraints CA:TRUE pathlen:0, keyUsage keyCertSign and cRLSign, nameConstraints permitting
# DNS:localhost and IP:127.0.0.1/32, all critical.
LOCAL_CA_BASIC="551d13 1 30060101ff020100"
LOCAL_CA_USAGE="551d0f 1 03020106"
LOCAL_CA_NAMES="551d1e 1 301ba019300b82096c6f63616c686f7374300a87087f000001ffffffff"
# Server: basicConstraints CA:FALSE and keyUsage digitalSignature and keyEncipherment (critical),
# extendedKeyUsage serverAuth, subjectAltName DNS:localhost and IP:127.0.0.1.
LOCAL_SERVER_EXTENSIONS="551d13 1 3000
551d0f 1 030205a0
551d25 0 300a06082b06010505070301
551d11 0 301182096c6f63616c686f737487047f000001"

# cert_extensions FILE: prints the extensions of the PEM certificate in FILE, one "OID CRITICAL VALUE" line
# each, from a walk of its DER (openssl only converts the PEM); prints "bad" for DER it cannot walk.
cert_extensions() {
  openssl x509 -in "$1" -outform DER 2>/dev/null | der_extensions
}

# der_extensions: cert_extensions for the DER certificate on stdin. Only definite DER lengths of up to three
# bytes, a critical flag only when TRUE, and nothing after the certificate or inside an extension after its
# value are walked; anything else is "bad".
der_extensions() {
  od -An -v -tx1 | awk '
    BEGIN { for (i = 0; i < 256; i++) hex[sprintf("%02x", i)] = i; n = 0; bad = 0 }
    { for (i = 1; i <= NF; i++) { if (!($i in hex)) bad = 1; b[n++] = hex[$i] } }
    # tlv P END: reads the header at P into T, HL and L; fails unless the element ends by END.
    function tlv(p, end,   l, k, j) {
      if (p + 2 > end) return 0
      T = b[p]; l = b[p + 1]
      if (l < 128) { HL = 2; L = l }
      else {
        k = l - 128
        if (k < 1 || k > 3 || p + 2 + k > end) return 0
        L = 0
        for (j = 0; j < k; j++) L = L * 256 + b[p + 2 + j]
        HL = 2 + k
      }
      return p + HL + L <= end
    }
    function hexof(p, len,   s, i) { s = ""; for (i = 0; i < len; i++) s = s sprintf("%02x", b[p + i]); return s }
    # Certificate SEQUENCE { tbsCertificate SEQUENCE { ..., [3] { SEQUENCE OF Extension } }, ... };
    # Extension SEQUENCE { OID, BOOLEAN critical (DER: only TRUE, present), OCTET STRING value }.
    function walk(   p, te, ext, ee, xe, q, oid, crit, out) {
      if (bad || !tlv(0, n) || T != 48 || HL + L != n) return "bad\n"
      p = HL
      if (!tlv(p, n) || T != 48) return "bad\n"
      te = p + HL + L; p += HL; ext = -1
      while (p < te) {
        if (!tlv(p, te)) return "bad\n"
        if (T == 163) { if (ext >= 0) return "bad\n"; ext = p + HL; ee = p + HL + L }
        p += HL + L
      }
      if (ext < 0) return ""
      if (!tlv(ext, ee) || T != 48 || ext + HL + L != ee) return "bad\n"
      p = ext + HL; out = ""
      while (p < ee) {
        if (!tlv(p, ee) || T != 48) return "bad\n"
        xe = p + HL + L; q = p + HL
        if (!tlv(q, xe) || T != 6) return "bad\n"
        oid = hexof(q + HL, L); q += HL + L
        crit = 0
        if (q < xe && b[q] == 1) {
          if (!tlv(q, xe) || L != 1 || b[q + 2] != 255) return "bad\n"
          crit = 1; q += HL + L
        }
        if (!tlv(q, xe) || T != 4) return "bad\n"
        out = out oid " " crit " " hexof(q + HL, L) "\n"
        q += HL + L
        if (q != xe) return "bad\n"
        p = xe
      }
      return out
    }
    END { printf "%s", walk() }'
}

# has_line TEXT LINE: TEXT holds LINE as a whole line.
has_line() { [[ $'\n'"$1"$'\n' == *$'\n'"$2"$'\n'* ]]; }

# only_extensions EXTENSIONS REQUIRED: EXTENSIONS (cert_extensions) is exactly the lines of REQUIRED and at
# most one subject and one authority key identifier, each OID once.
only_extensions() {
  local oid crit value seen=" " line
  while read -r oid crit value; do
    [ -n "$oid" ] || continue
    case "$seen" in *" $oid "*) return 1 ;; esac
    seen="$seen$oid "
    has_line "$2" "$oid $crit $value" && continue
    case "$oid $crit" in
      "551d0e 0") [[ "$value" =~ ^0414[0-9a-f]{40}$ ]] || return 1 ;;
      "551d23 0") [[ "$value" =~ ^30168014[0-9a-f]{40}$ ]] || return 1 ;;
      *) return 1 ;;
    esac
  done <<<"$1"
  while read -r line; do
    case "$seen" in *" ${line%% *} "*) ;; *) return 1 ;; esac
  done <<<"$2"
}

# check_local_chain CHAIN CA: checks that the PEM file CHAIN is what local-gateway.sh issues: exactly a
# server certificate for localhost and 127.0.0.1 and then the constrained CA that signed it, by their
# extensions (cert_extensions) and openssl verify, which enforces the name constraint. It writes the CA, as
# openssl re-emits it, to the file CA, or prints why not and returns 1. openssl is the system's (SYSTEM_PATH).
check_local_chain() {
  local chain="$1" out="$2" dir count
  dir="$(mktemp -d "$SCRATCH_HOME/chain.XXXXXX")" || {
    printf 'cannot create a private directory'
    return 1
  }
  # Plain PEM only: exact BEGIN and END CERTIFICATE lines, base64 lines between them, empty lines outside.
  # openssl's reader is laxer (trailing spaces, CR, other labels), so a laxer split here could hide a
  # second CA in what it takes for one block. Each block is then re-emitted by openssl as exactly one
  # certificate, and only the re-emitted files are checked and written.
  count="$(awk -v dir="$dir" '
    /^-----BEGIN CERTIFICATE-----$/ { if (inside) bad = 1; n++; inside = 1; print > (dir "/block." n); next }
    /^-----END CERTIFICATE-----$/ { if (!inside) bad = 1; else { print > (dir "/block." n); close(dir "/block." n) }; inside = 0; next }
    inside && /^[A-Za-z0-9+\/=]+$/ { print > (dir "/block." n); next }
    !inside && /^$/ { next }
    { bad = 1 }
    END { if (inside || bad) print "bad"; else print n + 0 }' "$chain")"
  local problem="" ca_ext="" server_ext="" i
  if [ "$count" = 2 ]; then
    for i in 1 2; do
      openssl x509 -in "$dir/block.$i" -out "$dir/cert.$i" 2>/dev/null || count="unreadable"
    done
  fi
  if [ "$count" = 2 ]; then
    ca_ext="$(cert_extensions "$dir/cert.2")"
    server_ext="$(cert_extensions "$dir/cert.1")"
  fi
  if [ "$count" = bad ]; then
    problem="it is not plain PEM (exact CERTIFICATE BEGIN and END lines, base64 between them, empty lines outside)"
  elif [ "$count" = unreadable ]; then
    problem="openssl cannot read one of its certificates"
  elif [ "$count" != 2 ]; then
    problem="it holds $count certificates, not a server certificate and its CA"
  elif ! has_line "$ca_ext" "$LOCAL_CA_BASIC"; then
    problem="its CA is not a CA limited to pathlen 0"
  elif ! has_line "$ca_ext" "$LOCAL_CA_USAGE"; then
    problem="its CA's key usage is not certificate and CRL signing"
  elif ! has_line "$ca_ext" "$LOCAL_CA_NAMES"; then
    problem="its CA is not limited to localhost and 127.0.0.1 by a critical name constraint"
  elif ! only_extensions "$ca_ext" "$LOCAL_CA_BASIC"$'\n'"$LOCAL_CA_USAGE"$'\n'"$LOCAL_CA_NAMES"; then
    problem="its CA carries an extension other than its constraints and key identifiers, or one of them twice"
  elif ! only_extensions "$server_ext" "$LOCAL_SERVER_EXTENSIONS"; then
    problem="its server certificate is not one for localhost and 127.0.0.1 only"
  elif ! openssl verify -purpose sslserver -CAfile "$dir/cert.2" "$dir/cert.1" >/dev/null 2>&1; then
    problem="its CA did not sign its server certificate"
  elif ! cp "$dir/cert.2" "$out"; then
    problem="cannot write the CA file"
  fi
  rm -rf "$dir"
  [ -z "$problem" ] && return 0
  printf '%s' "$problem"
  return 1
}

# local_gateway_ca FILE: writes the CA of the local gateway's certificate to FILE: the last certificate of
# the tls.crt chain in the TLS Secret its https listener names (local-gateway.sh puts its CA there, after
# the server certificate), read through the verified kubectl, and only when check_local_chain accepts the
# chain. Only tls.crt is printed; the key is not.
local_gateway_ca() {
  local file="$1" secret chain="$SCRATCH_HOME/gateway-chain.pem" problem
  require_cmd openssl "install openssl"
  secret="$("$KUBECTL" -n "$GATEWAY_NS" get gateway "$LOCAL_GATEWAY_SERVICE" \
    -o 'jsonpath={.spec.listeners[?(@.name=="https")].tls.certificateRefs[0].name}' 2>/dev/null)" || secret=""
  [[ "$secret" =~ ^[a-z0-9]([-a-z0-9]{0,251}[a-z0-9])?$ ]] ||
    die "no orchestration gateway on the local kind cluster; run make orchestration (a step of make up), or set DRYDOCK_GATEWAY_URL to a deployed gateway"
  if ! "$KUBECTL" -n "$GATEWAY_NS" get secret "$secret" -o 'go-template={{index .data "tls.crt" | base64decode}}' \
    >"$chain" 2>/dev/null; then
    die "cannot read the certificate of the gateway's TLS Secret $GATEWAY_NS/$secret; rerun make orchestration"
  fi
  if ! problem="$(check_local_chain "$chain" "$file")"; then
    rm -f "$chain" "$file"
    die "refusing the CA in the gateway's TLS Secret $GATEWAY_NS/$secret: $problem; harnesses trust that CA for every connection, so only the constrained one make orchestration issues is used; run make orchestration to reissue it"
  fi
  rm -f "$chain"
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
