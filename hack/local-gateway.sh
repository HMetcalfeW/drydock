#!/bin/bash -p
# -p: bash ignores SHELLOPTS, BASHOPTS and BASH_ENV from the environment.
# Installs the private orchestration gateway on the local kind cluster (make orchestration, a step of
# make up), so make task, make e2e and make orchestrator work with nothing exported:
#   - builds images/orchestration-filter and images/snapshot-store and loads them into kind, tagged by their
#     image IDs, so a changed image rolls its Deployment and an unchanged one does not;
#   - owns one line of ConfigMap kube-system/coredns, without which no sandbox resolves the snapshot store
#     (SNAPSHOT_DNS_LINE in lib.sh): it adds the line when it is not there, and stops, changing nothing, on a
#     Corefile it does not expect. CoreDNS is not restarted: its reload plugin takes the change;
#   - keeps a TLS Secret, drydock-orchestration-tls in kagent: a server certificate for localhost and
#     127.0.0.1 followed by the certificate of a local CA that signed it. The CA's key is thrown away after
#     signing and the server key exists only in the scratch home until the Secret holds it; nothing is
#     written to the repository. The Secret is replaced only when it is missing or ends within 30 days, so
#     a CA a harness already trusts (make orchestrator) stays valid across runs of make up;
#   - upgrades the drydock release with the chart's orchestration values (--reset-then-reuse-values keeps
#     the profile): hostname localhost, public port 18443 (the port make orchestrator forwards), the one
#     caller kagent/drydock-orchestrator, and, only when the release holds no allowedAgents yet, the agents
#     sample, review, triage, security-review, security-verify, security-audit, security-audit-max,
#     general-fast, general-deep, test-gaps, docs-check, finding-check, threat-model and the e2e suite's
#     two. A list the release already holds is the operator's (a deployment file, or an earlier run of this
#     script) and is left as it is: profile.sh carries it from one apply to the next. A name in the list only
#     admits a task: the agent must also be installed (its overlay under charts/drydock/personas, or an
#     agents entry of the deployment file), and a name not on the list is refused.
# The gateway's Service stays a ClusterIP: clients reach it through their own kubectl port-forward
# (task.sh, the e2e suite) or make orchestrator.
# helm writes the release Secret with the cluster's credentials, so the script is on a secret path like
# profile.sh: it re-executes itself once under env -i (clean_env), keeping only DRYDOCK_PLATFORM (it refuses
# any platform but kind). kubectl, helm, kind and jq are the binaries make tools verified (trusted_tool) and
# reach the cluster through a kubeconfig of their own (use_cluster_kubeconfig), the chart and the two images'
# sources must hold only tracked files (check_chart_files, check_filter_files, check_snapshot_files), and
# docker and openssl come from the system directories and DOCKER_DIRS, never from .bin.
set -uo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM" "$@"
require_kind_platform
# shellcheck disable=SC1091
. "$ROOT/hack/gateway-client.sh"
use_docker_path

readonly INFERENCE_NS=drydock-inference CLUSTER=drydock
readonly TLS_SECRET=drydock-orchestration-tls
# Seconds a certificate in the Secret must still be valid for to be kept.
readonly RENEW_WITHIN=2592000
readonly AGENTS="sample review triage security-review security-verify security-audit security-audit-max general-fast general-deep test-gaps docs-check finding-check threat-model e2e-claude-sonnet-5-5 e2e-claude-haiku-5-5"

KUBECTL=""
HELM=""
KIND=""
JQ=""

kind() { env "PATH=$SYSTEM_PATH:$DOCKER_DIRS" "$KIND" "$@"; }

# build_image NAME WHAT: builds images/NAME and loads it into kind; prints the reference the chart gets. It
# runs in a subshell ($(...)) that withholds the kubeconfig from docker and kind: they need none of it.
build_image() {
  local image="drydock/$1" id tag
  export -n KUBECONFIG
  docker build --provenance=false --sbom=false -q -t "$image:dev" \
    -f "$ROOT/images/$1/Dockerfile" "$ROOT" >/dev/null ||
    die "docker build of the $2 failed"
  id="$(docker image inspect --format '{{.Id}}' "$image:dev")" || die "docker cannot inspect $image:dev"
  [[ "$id" =~ ^sha256:([a-f0-9]{64})$ ]] || die "docker printed no image ID for $image:dev"
  tag="$image:dev-${BASH_REMATCH[1]:0:12}"
  docker tag "$image:dev" "$tag" || die "docker tag failed"
  kind load docker-image "$tag" --name "$CLUSTER" >&2 || die "kind load of the $2 failed"
  printf '%s' "$tag"
}

# ensure_snapshot_dns: adds SNAPSHOT_DNS_LINE to kube-system/coredns on the kind cluster, unless it is there.
# The write carries the resourceVersion of the read, so a ConfigMap changed in between is left alone.
ensure_snapshot_dns() {
  local answer="$SCRATCH_HOME/coredns-next.json" state why rc=0
  read_snapshot_dns "$answer" || rc=$?
  [ "$rc" -ne 2 ] || die "ConfigMap kube-system/coredns is over $COREDNS_MAX_BYTES bytes; nothing was changed"
  [ "$rc" -eq 0 ] || die "could not read ConfigMap kube-system/coredns; nothing was changed"
  state="$("$JQ" -r .state "$answer")" || die "could not read ConfigMap kube-system/coredns; nothing was changed"
  case "$state" in
    present)
      log "kube-system/coredns already has the snapshot store's DNS line"
      return 0
      ;;
    insert) ;;
    other) why="another line of the Corefile already names $SNAPSHOT_DNS_NAME" ;;
    blocks) why="the Corefile does not have exactly one '.:53 {' block" ;;
    ready) why="the .:53 block does not have exactly one 'ready' line" ;;
    reload) why="the .:53 block has no 'reload', so CoreDNS would not take a change" ;;
    braces) why="the braces of the Corefile do not balance" ;;
    *) why="the ConfigMap has no Corefile" ;;
  esac
  [ "$state" = insert ] || die "cannot add the snapshot store's DNS line to kube-system/coredns: $why; nothing was changed"
  "$JQ" -c .object "$answer" | "$KUBECTL" -n kube-system replace -f - >/dev/null ||
    die "could not write kube-system/coredns (it may have changed since it was read); run make orchestration again"
  log "added to kube-system/coredns: $SNAPSHOT_DNS_LINE (CoreDNS's reload plugin takes it within about a minute; no restart)"
}

# certificate_current: the Secret exists, holds a chain check_local_chain accepts (so a Secret from before
# the CA was name-constrained is reissued), and its server certificate is valid for RENEW_WITHIN more seconds.
certificate_current() {
  local crt="$SCRATCH_HOME/current.pem"
  "$KUBECTL" -n "$GATEWAY_NS" get secret "$TLS_SECRET" -o 'go-template={{index .data "tls.crt" | base64decode}}' \
    >"$crt" 2>/dev/null || return 1
  check_local_chain "$crt" "$SCRATCH_HOME/current-ca.pem" >/dev/null || return 1
  openssl x509 -in "$crt" -noout -checkend "$RENEW_WITHIN" >/dev/null 2>&1
}

# issue_certificate: a CA and a localhost server certificate it signs, as the Secret TLS_SECRET. The CA can
# sign server certificates for localhost and 127.0.0.1 only (a critical name constraint) and no CA
# (pathlen 0), so a harness that trusts it trusts nothing else; check_local_chain checks the result.
issue_certificate() {
  local dir="$SCRATCH_HOME/tls" serial
  (umask 077 && mkdir "$dir") || die "cannot create a private directory for the certificate"
  cat >"$dir/openssl.cnf" <<'CONFIG'
[req]
distinguished_name = dn
[dn]
[ca]
basicConstraints = critical,CA:TRUE,pathlen:0
keyUsage = critical,keyCertSign,cRLSign
nameConstraints = critical,permitted;DNS:localhost,permitted;IP:127.0.0.1/255.255.255.255
subjectKeyIdentifier = hash
[server]
basicConstraints = critical,CA:FALSE
keyUsage = critical,digitalSignature,keyEncipherment
extendedKeyUsage = serverAuth
subjectAltName = DNS:localhost,IP:127.0.0.1
subjectKeyIdentifier = hash
authorityKeyIdentifier = keyid
CONFIG
  serial="0x$(openssl rand -hex 16)" || die "openssl rand failed"
  if ! openssl req -x509 -newkey rsa:2048 -nodes -days 825 -subj "/CN=drydock local orchestration CA" \
    -config "$dir/openssl.cnf" -extensions ca -keyout "$dir/ca.key" -out "$dir/ca.crt" 2>"$dir/openssl.log" ||
    ! openssl req -new -newkey rsa:2048 -nodes -subj /CN=localhost -config "$dir/openssl.cnf" \
      -keyout "$dir/tls.key" -out "$dir/tls.csr" 2>>"$dir/openssl.log" ||
    ! openssl x509 -req -in "$dir/tls.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -set_serial "$serial" \
      -days 397 -extfile "$dir/openssl.cnf" -extensions server -out "$dir/server.crt" 2>>"$dir/openssl.log"; then
    die "could not issue the local gateway certificate: $(head -c 300 "$dir/openssl.log")"
  fi
  rm -f "$dir/ca.key"
  cat "$dir/server.crt" "$dir/ca.crt" >"$dir/tls.crt"
  local problem
  problem="$(check_local_chain "$dir/tls.crt" "$dir/check-ca.pem")" ||
    die "the issued local gateway certificate is not the constrained one clients accept: $problem"
  if ! "$KUBECTL" -n "$GATEWAY_NS" delete secret "$TLS_SECRET" --ignore-not-found >/dev/null ||
    ! "$KUBECTL" -n "$GATEWAY_NS" create secret tls "$TLS_SECRET" --cert "$dir/tls.crt" --key "$dir/tls.key" >/dev/null; then
    die "could not store the gateway certificate in $GATEWAY_NS/$TLS_SECRET"
  fi
  rm -rf "$dir"
  log "issued a new certificate for the local gateway; rerun make orchestrator for Claude Code and Codex"
}

# release_has_agents: succeeds when the release's own user values (helm get values, which holds what profile.sh
# applied, the carry included) already list allowedAgents, and fails when they hold none. The values can hold
# a region and model IDs: they stay in a shell variable and go to jq on its standard input, and Helm's stderr
# goes to a file in the private directory, which nothing prints. Any other failure ends the run.
release_has_agents() {
  local out err="$SCRATCH_HOME/helm-get-values.err" rc=0
  out="$("$HELM" get values drydock -n "$INFERENCE_NS" -o json 2>"$err")" ||
    die "could not read the values of the drydock release in $INFERENCE_NS"
  [ -n "$out" ] || die "could not read the values of the drydock release in $INFERENCE_NS (an empty answer)"
  printf '%s' "$out" | "$JQ" -e '.orchestration | objects | .allowedAgents | arrays | length > 0' >/dev/null 2>&1 || rc=$?
  case "$rc" in
    0) return 0 ;;
    1 | 4) return 1 ;;
    *) die "could not read allowedAgents from the values of the drydock release in $INFERENCE_NS" ;;
  esac
}

# write_overlay FILE FILTER_IMAGE SNAPSHOT_IMAGE SEED: the chart values that turn the gateway on for local use. The list of agents is
# written only when SEED is 1 (the release held none); with SEED 0 the release's own list is kept.
write_overlay() {
  local agent
  {
    printf 'orchestration:\n  enabled: true\n  hostname: localhost\n  tlsSecretRef: %s\n' "$TLS_SECRET"
    printf '  publicPort: %s\n  filterImage: %s\n  snapshotImage: %s\n  allowedSubjects:\n' "$LOCAL_GATEWAY_PORT" "$2" "$3"
    printf '    - system:serviceaccount:%s:%s\n' "$GATEWAY_NS" "$GATEWAY_SERVICE_ACCOUNT"
    if [ "$4" = 1 ]; then
      printf '  allowedAgents:\n'
      for agent in $AGENTS; do
        printf '    - %s\n' "$agent"
      done
    fi
  } >"$1"
}

main() {
  [ "$#" -eq 0 ] || {
    log "usage: local-gateway.sh"
    exit 2
  }
  local image snapshot_image seed=1 overlay="$SCRATCH_HOME/orchestration.yaml"
  require_cmd docker "install Docker"
  require_cmd openssl "install openssl"
  KUBECTL="$(trusted_tool kubectl)"
  HELM="$(trusted_tool helm)"
  KIND="$(trusted_tool kind)"
  # shellcheck disable=SC2034 # read by wait_for_gateway in gateway-client.sh
  JQ="$(trusted_tool jq)"
  use_docker_host
  use_docker_buildx
  check_chart_files
  check_filter_files
  check_snapshot_files

  use_cluster_kubeconfig
  "$HELM" -n "$INFERENCE_NS" status drydock >/dev/null 2>&1 ||
    die "the drydock release is not installed; run make up (or make profile) first"
  if release_has_agents; then
    seed=0
    log "the release already lists the agents the gateway admits; leaving that list as it is"
  fi
  ensure_snapshot_dns
  log "building the orchestration filter"
  image="$(build_image orchestration-filter "orchestration filter")" || exit 1
  log "building the snapshot store"
  snapshot_image="$(build_image snapshot-store "snapshot store")" || exit 1
  certificate_current || issue_certificate
  write_overlay "$overlay" "$image" "$snapshot_image" "$seed"
  log "installing the orchestration gateway on https://localhost:$LOCAL_GATEWAY_PORT (make orchestrator forwards it)"
  # No --install: the stack must already be up. --reset-then-reuse-values keeps the profile and
  # subscription mode, which profile.sh and subscription-image.sh own.
  "$HELM" upgrade drydock "$ROOT/charts/drydock" --namespace "$INFERENCE_NS" \
    --server-side=true --force-conflicts --reset-then-reuse-values -f "$overlay" >/dev/null ||
    die "helm upgrade failed"
  wait_for_gateway
  log "the orchestration gateway is ready: make task and make e2e use it; make orchestrator connects Claude Code and Codex"
}

cd "$ROOT" || exit 1
main "$@"
