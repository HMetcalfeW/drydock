#!/usr/bin/env bash
# Bootstrap and exercise the private HTTPS gateway on a fresh GitHub-hosted kind runner.
set +x
# shellcheck source=hack/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

readonly ns=kagent inference_ns=drydock-inference cluster=drydock
readonly owner=drydock-e2e-owner other=drydock-e2e-other
readonly audience=kagent-invocation image=drydock/orchestration-filter:ci
readonly marker="$ROOT/.kube/orchestration-ci-run"
readonly mock_url=http://mock-llm.drydock-inference.svc.cluster.local:8080/v1
readonly fixture_port=18443

ci_only() {
  [ "${CI:-}" = true ] && [ "${GITHUB_ACTIONS:-}" = true ] &&
    [ "${RUNNER_ENVIRONMENT:-}" = github-hosted ] &&
    [ -n "${GITHUB_WORKSPACE:-}" ] && [ "$(cd "$GITHUB_WORKSPACE" && pwd -P)" = "$(cd "$ROOT" && pwd -P)" ] &&
    [[ "${GITHUB_RUN_ID:-}:${GITHUB_RUN_ATTEMPT:-}:${GITHUB_JOB:-}" =~ ^[0-9]+:[0-9]+:e2e$ ]] &&
    [ -z "${DOCKER_HOST:-}${DOCKER_CONTEXT:-}" ] ||
    die "the orchestration fixture requires a GitHub-hosted e2e runner with local Docker"
  require_cmd docker
  [ "$(docker context show)" = default ] || die "the orchestration fixture requires the default Docker context"
  export KIND_EXPERIMENTAL_PROVIDER=docker
  run_key="$GITHUB_RUN_ID:$GITHUB_RUN_ATTEMPT:$GITHUB_JOB"
}

up() {
  local existing
  [ ! -e "$ROOT/.kube" ] && [ ! -e "$ROOT/terraform/kind/terraform.tfstate" ] ||
    die "the orchestration fixture requires a fresh checkout"
  existing="$(docker ps -aq --filter "label=io.x-k8s.kind.cluster=$cluster")" ||
    die "could not check for an existing kind cluster"
  [ -z "$existing" ] || die "a kind cluster named $cluster already exists"
  printf 'owned=true\n' >>"${GITHUB_OUTPUT:?GitHub step output path required}"
  INFERENCE_PROFILE=mock make up
  printf '%s\n' "$run_key" >"$marker"
}

require_owned_cluster() {
  local endpoint
  [ -f "$marker" ] && [ "$(<"$marker")" = "$run_key" ] ||
    die "the fresh kind cluster was not created by this CI job"
  endpoint="$(docker port drydock-control-plane 6443/tcp)" || die "the local kind API endpoint was not found"
  [[ "$endpoint" =~ ^127\.0\.0\.1:[0-9]+$ ]] || die "the local kind API endpoint is not on loopback"
  kubectl config view --minify -o json | jq -e --arg server "https://$endpoint" '
    .["current-context"] == "kind-drydock" and
    (.clusters | length) == 1 and .clusters[0].cluster.server == $server and
    (.clusters[0].cluster["insecure-skip-tls-verify"] // false) == false
  ' >/dev/null || die "the repository kubeconfig must identify the local CI kind cluster"
}

require_mock_models() {
  kubectl -n "$inference_ns" get agentgatewaymodel -o json | jq -e --arg url "$mock_url" '
    ([.items[].metadata.name] | sort) == ["claude-haiku-5-5", "claude-opus-5-5", "claude-sonnet-5-5"] and
    all(.items[]; .spec.provider == "OpenAI" and .spec.baseURL == $url and (.spec.policies.auth == null))
  ' >/dev/null || die "the three active models must all point to the exact mock endpoint"
  local harness
  harness="$(kubectl -n "$ns" get harness.api.kagent.dev/claude-subscription --ignore-not-found -o name)" ||
    die "could not check the subscription harness"
  [ -z "$harness" ] || die "the subscription harness must be absent"
  helm -n "$inference_ns" get values drydock --all -o json |
    jq -e '.subscription.enabled == false' >/dev/null || die "subscription must be disabled in the release"
}

install_fixture() {
  docker build -f images/orchestration-filter/Dockerfile -t "$image" .
  kind load docker-image "$image" --name "$cluster"
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=localhost -addext subjectAltName=DNS:localhost \
    -keyout "$scratch/tls.key" -out "$scratch/tls.crt" 2>"$scratch/openssl.log" ||
    die "could not generate the ephemeral gateway certificate"
  kubectl -n "$ns" create secret tls drydock-e2e-orchestration-tls --cert "$scratch/tls.crt" --key "$scratch/tls.key"
  rm -f "$scratch/tls.key"
  kubectl -n "$ns" create serviceaccount "$owner"
  kubectl -n "$ns" create serviceaccount "$other"

  overlay="$scratch/orchestration.yaml"
  {
    printf 'orchestration:\n  enabled: true\n  hostname: localhost\n  tlsSecretRef: drydock-e2e-orchestration-tls\n'
    printf '  publicPort: %s\n  filterImage: %s\n  allowedSubjects:\n' "$fixture_port" "$image"
    printf '    - system:serviceaccount:kagent:%s\n' "$owner" "$other"
    printf '  allowedAgents:\n'
    printf '    - %s\n' review triage sample e2e-claude-sonnet-5-5 e2e-claude-haiku-5-5
  } >"$overlay"
  helm -n "$inference_ns" upgrade drydock charts/drydock --reset-then-reuse-values -f "$overlay" \
    -f charts/drydock/personas/review.yaml -f charts/drydock/personas/triage.yaml \
    --server-side=true --force-conflicts
}

gateway_ready() {
  kubectl -n "$ns" get gateway orchestration -o json | jq -e '
    def ready($type; $gen): any(.[]; .type == $type and .status == "True" and .observedGeneration == $gen);
    .metadata.generation as $gen |
    (.status.conditions | ready("Accepted"; $gen) and ready("Programmed"; $gen)) and
    any(.status.listeners[]?; .name == "https" and .attachedRoutes == 1 and
      (.conditions | ready("ResolvedRefs"; $gen)))
  ' >/dev/null &&
    kubectl -n "$ns" get httproute orchestration -o json | jq -e '
      def ready($type; $gen): any(.[]; .type == $type and .status == "True" and .observedGeneration == $gen);
      .metadata.generation as $gen |
      any(.status.parents[]?; .parentRef.name == "orchestration" and .parentRef.sectionName == "https" and
        (.conditions | ready("Accepted"; $gen) and ready("ResolvedRefs"; $gen)))
    ' >/dev/null
}

wait_for_gateway() {
  local deadline=$((SECONDS + 180))
  kubectl -n "$ns" rollout status deployment/orchestration-filter --timeout=180s
  until gateway_ready; do
    [ "$SECONDS" -lt "$deadline" ] || die "the orchestration Gateway and HTTPRoute were not accepted and programmed"
    sleep 2
  done
  kubectl -n "$ns" get svc orchestration -o json | jq -e '
    .spec.type == "ClusterIP" and (.spec.externalIPs // [] | length) == 0 and
    any(.spec.ports[]; .port == 443)
  ' >/dev/null || die "the orchestration Gateway must stay private on port 443"
}

require_denied() {
  local account="$1" verdict rc=0
  shift
  verdict="$(kubectl -n "$ns" auth can-i --as="system:serviceaccount:$ns:$account" \
    --as-group=system:authenticated --as-group=system:serviceaccounts --as-group="system:serviceaccounts:$ns" "$@" 2>/dev/null)" ||
    rc=$?
  [ "$rc" -eq 1 ] && [ "$verdict" = no ] || die "expected ordinary ServiceAccount denial for $*"
}

require_scoped_callers() {
  local account
  for account in "$owner" "$other"; do
    require_denied "$account" get pods --subresource=portforward
    require_denied "$account" create pods --subresource=portforward
    require_denied "$account" create pods
    require_denied "$account" create serviceaccounts --subresource=token
    require_denied "$account" get services/kagent-controller --subresource=proxy
    require_denied "$account" create services/kagent-controller --subresource=proxy
    require_denied "$account" get pods --subresource=proxy
    require_denied "$account" create pods --subresource=proxy
  done
}

open_gateway() {
  local deadline=$((SECONDS + 30))
  kubectl -n "$ns" port-forward --address 127.0.0.1 svc/orchestration "$fixture_port:443" >"$scratch/forward.log" 2>&1 &
  forward_pid=$!
  until grep -Fxq "Forwarding from 127.0.0.1:$fixture_port -> 443" "$scratch/forward.log"; do
    kill -0 "$forward_pid" 2>/dev/null && [ "$SECONDS" -lt "$deadline" ] ||
      die "the loopback orchestration Gateway tunnel did not become ready"
    sleep 1
  done
  DRYDOCK_GATEWAY_URL="https://localhost:$fixture_port"
}

seed_other_review() {
  local result="$scratch/control.json" task context
  DRYDOCK_GATEWAY_REVIEW=mock DRYDOCK_GATEWAY_OTHER_TOKEN="$other_token" DRYDOCK_GATEWAY_CI_SEED_PATH="$result" \
    go test -count=1 -v -run '^TestGatewayReviewSeedControl$' ./test/gatewayreview | tee "$scratch/seed.log"
  task="$(jq -er '.id' "$result")" || die "the MCP control review did not return a task"
  context="$(jq -er '.contextId' "$result")" || die "the MCP control review did not return a context"
  export DRYDOCK_GATEWAY_OTHER_TASK_ID="$task" DRYDOCK_GATEWAY_OTHER_CONTEXT_ID="$context"
  verify_access_logs "$scratch/seed.log" '["/mcp"]' "the MCP control invocation"
}

verify_access_logs() {
  local log_file="$1" paths="$2" operation="$3" id deadline=$((SECONDS + 30))
  id="$(awk '/Gateway access-log correlation ID drydock-acceptance-/ {print $NF}' "$log_file")"
  [[ "$id" =~ ^drydock-acceptance-[a-f0-9]{32}$ ]] || die "the verifier did not report one valid correlation ID"
  until kubectl -n "$ns" logs -l gateway.networking.k8s.io/gateway-name=orchestration --tail=-1 |
    jq -Ren --arg id "$id" --argjson paths "$paths" '
      [inputs | fromjson? | (.fields // .) | select(.drydock_acceptance_id == $id and .["http.status"] == 200)
       | .drydock_path] | ($paths - . | length) == 0
    ' >/dev/null; do
    [ "$SECONDS" -lt "$deadline" ] || die "Gateway access logs did not show $operation for $id"
    sleep 1
  done
  log "confirmed $operation in Gateway access logs for $id"
}

cleanup() {
  if [ -n "$forward_pid" ]; then
    kill "$forward_pid" 2>/dev/null || true
    wait "$forward_pid" 2>/dev/null || true
  fi
  rm -rf "$scratch"
}

test_fixture() {
  local cmd owner_token other_token
  for cmd in kubectl kind helm jq openssl curl; do
    require_cmd "$cmd" "run the orchestration fixture up step first"
  done
  require_owned_cluster
  require_mock_models
  helm -n "$inference_ns" status drydock -o json |
    jq -e '.version == 1 and .info.status == "deployed"' >/dev/null ||
    die "the orchestration fixture requires the freshly deployed drydock release"
  umask 077
  scratch="$(mktemp -d "${RUNNER_TEMP:-/tmp}/drydock-orchestration.XXXXXX")"
  forward_pid=
  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM

  install_fixture
  wait_for_gateway
  kubectl -n "$ns" wait --for=condition=Ready agent/review --timeout=10m ||
    die "the review agent did not become ready"
  kubectl -n "$ns" wait --for=condition=Ready agent/triage --timeout=10m ||
    die "the triage agent did not become ready"
  require_scoped_callers
  require_mock_models
  open_gateway
  export DRYDOCK_GATEWAY_URL SSL_CERT_FILE="$scratch/tls.crt" CURL_CA_BUNDLE="$scratch/tls.crt"
  owner_token="$(kubectl -n "$ns" create token "$owner" --audience="$audience" --duration=45m)"
  other_token="$(kubectl -n "$ns" create token "$other" --audience="$audience" --duration=15m)"
  local token_re='^[[:alnum:]_.-]+$'
  [[ "$owner_token" =~ $token_re && "$other_token" =~ $token_re && "$owner_token" != "$other_token" ]] ||
    die "expected two distinct ServiceAccount tokens"
  seed_other_review
  DRYDOCK_GATEWAY_REVIEW=mock DRYDOCK_GATEWAY_CI_MOCK=true DRYDOCK_GATEWAY_TOKEN="$owner_token" DRYDOCK_GATEWAY_OTHER_TOKEN="$other_token" \
    go test -count=1 -v -run '^TestGatewayReviewAcceptance$' ./test/gatewayreview | tee "$scratch/acceptance.log"
  verify_access_logs "$scratch/acceptance.log" '["/mcp","/agents/kagent/review"]' "successful A2A and MCP requests"
  unset DRYDOCK_GATEWAY_OTHER_TOKEN DRYDOCK_GATEWAY_OTHER_TASK_ID DRYDOCK_GATEWAY_OTHER_CONTEXT_ID other_token
  DRYDOCK_GATEWAY_TOKEN="$owner_token" DRYDOCK_E2E_ORCHESTRATION_VALUES="$overlay" make e2e
}

cd "$ROOT"
ci_only
case "${1:-}" in
  up) up ;;
  test) test_fixture ;;
  *) die "usage: orchestration-kind.sh up|test" ;;
esac
