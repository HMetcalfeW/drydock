# shellcheck shell=bash
# Shared read-only mock-safety guard sourced by hack/verify-mock-models.sh and
# hack/orchestration-kind.sh after clean_env and verified tool resolution (KUBECTL, HELM, JQ).

MOCK_GUARD_DEFAULT_URL="http://mock-llm.drydock-inference.svc.cluster.local:8080/v1"

# _check_gateway_if_present NS NAME: when gateway NS/NAME exists, requires current-generation
# Accepted=True, Programmed=True, and listener ResolvedRefs=True.
# shellcheck disable=SC2016 # jq program, not shell expansion
_check_gateway_if_present() {
  local ns="$1" name="$2" raw
  raw="$("$KUBECTL" -n "$ns" get gateway "$name" --ignore-not-found -o json)" ||
    die "could not inspect gateway $ns/$name"
  [ -n "$raw" ] || return 0
  printf '%s\n' "$raw" | "$JQ" -e '
    def ready($type; $gen): any(.[]; .type == $type and .status == "True" and .observedGeneration == $gen);
    type == "object" and
    (.metadata.generation | type == "number" and . >= 1) and
    (.metadata.generation as $gen |
      (.status.conditions | type == "array") and
      (.status.conditions | ready("Accepted"; $gen) and ready("Programmed"; $gen)) and
      (.status.listeners | type == "array") and
      (.status.listeners | length) >= 1 and
      all(.status.listeners[];
        (.conditions | type == "array") and
        (.conditions | ready("ResolvedRefs"; $gen))
      )
    )
  ' >/dev/null || die "gateway $ns/$name must report current-generation Accepted=True, Programmed=True, and ResolvedRefs=True"
}

# _check_httproute_if_present NS NAME: when httproute NS/NAME exists, requires current-generation
# Accepted=True and ResolvedRefs=True on all parents.
# shellcheck disable=SC2016 # jq program, not shell expansion
_check_httproute_if_present() {
  local ns="$1" name="$2" raw
  raw="$("$KUBECTL" -n "$ns" get httproute "$name" --ignore-not-found -o json)" ||
    die "could not inspect httproute $ns/$name"
  [ -n "$raw" ] || return 0
  printf '%s\n' "$raw" | "$JQ" -e '
    def ready($type; $gen): any(.[]; .type == $type and .status == "True" and .observedGeneration == $gen);
    type == "object" and
    (.metadata.generation | type == "number" and . >= 1) and
    (.metadata.generation as $gen |
      (.status.parents | type == "array") and
      (.status.parents | length) >= 1 and
      all(.status.parents[];
        (.conditions | type == "array") and
        (.conditions | ready("Accepted"; $gen) and ready("ResolvedRefs"; $gen))
      )
    )
  ' >/dev/null || die "httproute $ns/$name must report current-generation Accepted=True and ResolvedRefs=True"
}

# require_mock_models: read-only verification that all active models point exclusively to mock-llm
# at current generation, zero paid credential Secrets exist, subscription mode is disabled, and any
# present gateways/routes report current-generation Accepted=True and ResolvedRefs=True.
# The rule is by provider, never by name: at least one model must exist; a model with provider Custom is safe
# only by a rule internal/e2eguard applies too, in one of two shapes. A decision model: spec.custom holds
# formats and nothing else (backendRef or providerOverride could route somewhere other than baseURL), the
# formats are exactly Decisions, and baseURL is the mock's own root with /v1 or /api/v1. The chart's mock model
# while build.enabled is on: spec.custom is the formats Completions and Messages, in that order, and nothing
# else, baseURL is exactly the mock URL, and it sets no other spec block and no policy but headers. Any other
# model must be provider OpenAI at exactly the mock URL. internal/e2eguard also takes a Custom model whose one
# format is Completions at the mock's /v1 (a self-hosted model that stands on the mock). This script refuses
# that one on purpose: it checks a cluster before the suite installs any such model, so one that is there
# already was not put there by the suite. Both guards run internal/e2eguard/testdata/mock_pair.json.
# shellcheck disable=SC2016 # jq programs, not shell expansions
require_mock_models() {
  local inference_ns="${INFERENCE_NS:-drydock-inference}"
  local kagent_ns="${NS:-kagent}"
  local mock_url="${MOCK_URL:-$MOCK_GUARD_DEFAULT_URL}"
  local models_json vals_json harness paid_secret found_secret

  models_json="$("$KUBECTL" -n "$inference_ns" get agentgatewaymodel -o json)" ||
    die "could not list AgentgatewayModels in $inference_ns"
  printf '%s\n' "$models_json" | "$JQ" -e --arg url "$mock_url" '
    def ready($type; $gen): any(.[]; .type == $type and .status == "True" and .observedGeneration == $gen);
    ($url | sub("/v1$"; "")) as $root |
    def decisions_only:
      (.spec.custom | type == "object" and (keys == ["formats"]) and
        (.formats | type == "array" and (map(.type) == ["Decisions"]))) and
      (.spec.baseURL == $root + "/v1" or .spec.baseURL == $root + "/api/v1");
    def mock_pair:
      .spec.custom == {"formats": [{"type": "Completions"}, {"type": "Messages"}]} and
      .spec.baseURL == $url and
      (.spec | keys - ["baseURL", "custom", "match", "parentRefs", "policies", "provider", "visibility"]) == [] and
      (.spec.policies // {} | keys - ["headers"]) == [];
    type == "object" and
    (.items | type == "array") and
    (.items | length) >= 1 and
    all(.items[];
      (.metadata.generation | type == "number" and . >= 1) and
      (.metadata.generation as $gen |
        (if .spec.provider == "Custom"
         then decisions_only or mock_pair
         else .spec.provider == "OpenAI" and .spec.baseURL == $url end) and
        (.spec.policies.auth == null) and
        (.status.parents | type == "array") and
        (.status.parents | length) >= 1 and
        all(.status.parents[];
          (.conditions | type == "array") and
          (.conditions | ready("Accepted"; $gen) and ready("ResolvedRefs"; $gen))
        )
      )
    )
  ' >/dev/null ||
    die "at least one model must exist, and every model must point to the exact mock endpoint (a Custom model only as a decision model on the mock's decisions path or as the chart's Completions and Messages model) with current-generation Accepted=True and ResolvedRefs=True"

  for paid_secret in \
    "$inference_ns/anthropic-api-key" \
    "$inference_ns/bedrock-credentials" \
    "$inference_ns/openrouter-api-key" \
    "$kagent_ns/claude-oauth-token"; do
    found_secret="$("$KUBECTL" -n "${paid_secret%%/*}" get secret "${paid_secret#*/}" --ignore-not-found -o name)" ||
      die "could not check Secret $paid_secret"
    [ -z "$found_secret" ] ||
      die "paid credential Secret $paid_secret must be absent before running against the mock"
  done

  harness="$("$KUBECTL" -n "$kagent_ns" get harness.api.kagent.dev/claude-subscription --ignore-not-found -o name)" ||
    die "could not check the subscription harness"
  [ -z "$harness" ] || die "the subscription harness must be absent"

  vals_json="$("$HELM" -n "$inference_ns" get values drydock --all -o json)" ||
    die "could not read Helm values for release drydock in $inference_ns"
  printf '%s\n' "$vals_json" | "$JQ" -e '
    type == "object" and (.subscription | type == "object") and .subscription.enabled == false
  ' >/dev/null || die "subscription must be disabled in the release"

  _check_gateway_if_present "$inference_ns" inference-gateway
  _check_gateway_if_present "$kagent_ns" orchestration
  _check_httproute_if_present "$kagent_ns" orchestration
}
