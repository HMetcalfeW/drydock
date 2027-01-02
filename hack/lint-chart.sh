#!/usr/bin/env bash
# Lints the drydock Helm chart: `helm lint --strict`, then a render of the same value set piped into
# kubeconform, for the chart's defaults, each charts/drydock/profiles/*.yaml overlay and subscription
# mode. A profile that needs values it does not carry (bedrock: the private region and model IDs)
# has synthetic fixtures under charts/testdata/overlay, named <profile>.yaml or <profile>-*.yaml; it
# is linted as `-f profile -f fixture`, once per fixture, and never alone. The openrouter profile is wiring
# only (a provider and its Secret, no host and no model), so it is linted with the example deployment
# (examples/openrouter-deployment.yaml): once with it, then once with each fixture after it. This is the one
# script that names examples/: nothing a user runs may default to it (TestNothingDefaultsToExamples).
# A selfhosted provider has no profile file, so its fixture is linted once, over the mock profile.
# Custom resources are validated against install/crd-schemas and core Kubernetes ones against
# install/core-schemas, so a kind with no schema fails instead of being skipped. charts/testdata/golden and
# test/e2e/testdata get the same check. hack/crd-schemas.sh regenerates both directories; this script needs
# no network. It fails when install/core-schemas/SOURCE records another KUBERNETES_VERSION or
# KUBERNETES_JSON_SCHEMA_REF than install/versions.env pins.
#
# Overrides, for the tests: LINT_CHART_DIR (chart directory) and KUBECONFORM (kubeconform command; the
# default is the pinned `go tool kubeconform`).
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

CHART="${LINT_CHART_DIR:-$ROOT/charts/drydock}"
SCHEMAS="$ROOT/install/crd-schemas"
CORE_SCHEMAS="$ROOT/install/core-schemas"
FIXTURES="$ROOT/charts/testdata/overlay"
GOLDEN="$ROOT/charts/testdata/golden"
OPENROUTER_EXAMPLE="$ROOT/examples/openrouter-deployment.yaml"
E2E_DATA="$ROOT/test/e2e/testdata"
# Any digest-pinned reference satisfies the schema; nothing pulls it.
SUBSCRIPTION_IMAGE="registry.test:5000/drydock/claude-subscription@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

kubeconform() {
  local args=(
    -strict -summary -kubernetes-version "$KUBERNETES_VERSION"
    -schema-location "$SCHEMAS/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json"
    -schema-location "$CORE_SCHEMAS/{{.ResourceKind}}{{.KindSuffix}}.json"
  )
  "$KUBECONFORM" "${args[@]}" "$@"
}

# lint_set LABEL [HELM_ARG...]: lints and renders the chart with one set of values. Both calls name the
# namespace the release is installed in: the baseURL of an openrouter provider, or of a bedrock provider that
# points at the mock, must contain it, and helm lint would otherwise check it against its default namespace.
lint_set() {
  local label="$1"
  shift
  log "helm lint --strict: $label"
  helm lint --strict "$CHART" --namespace drydock-inference ${1+"$@"} || die "helm lint failed for $label"
  log "helm template | kubeconform: $label"
  helm template drydock "$CHART" --namespace drydock-inference ${1+"$@"} | kubeconform - ||
    die "rendered manifests are invalid for $label"
}

# lint_profile NAME FILE: lints a profile alone, or once with each of its fixtures. The openrouter profile
# declares no host and no model, so it never goes alone: it is linted with the example deployment, and again
# with each fixture laid after that.
lint_profile() {
  local name="$1" file="$2" fixture found="" deployment=() with=""
  if [ "$name" = openrouter ]; then
    [ -f "$OPENROUTER_EXAMPLE" ] || die "$OPENROUTER_EXAMPLE is missing; the openrouter profile is linted with it"
    deployment=(-f "$OPENROUTER_EXAMPLE")
    with="$(basename "$OPENROUTER_EXAMPLE" .yaml) and "
    found=1
    lint_set "profile $name with $(basename "$OPENROUTER_EXAMPLE" .yaml)" -f "$file" "${deployment[@]}"
  fi
  for fixture in "$FIXTURES/$name.yaml" "$FIXTURES/$name"-*.yaml; do
    [ -f "$fixture" ] || continue
    found=1
    lint_set "profile $name with $with$(basename "$fixture" .yaml)" -f "$file" ${deployment[@]+"${deployment[@]}"} -f "$fixture"
  done
  [ -n "$found" ] || lint_set "profile $name" -f "$file"
}

main() {
  local overlay name
  require_cmd helm "run hack/tools.sh"
  if [ -z "${KUBECONFORM:-}" ]; then
    require_cmd go "install Go $GO_VERSION"
  fi
  [ -d "$SCHEMAS" ] || die "$SCHEMAS is missing; run hack/crd-schemas.sh --update"
  [ -n "${KUBERNETES_VERSION:-}" ] || die "KUBERNETES_VERSION is not set in install/versions.env"
  [ -n "${KUBERNETES_JSON_SCHEMA_REF:-}" ] || die "KUBERNETES_JSON_SCHEMA_REF is not set in install/versions.env"
  [ -f "$CORE_SCHEMAS/SOURCE" ] || die "$CORE_SCHEMAS/SOURCE is missing; run hack/crd-schemas.sh --update"
  [ "$(<"$CORE_SCHEMAS/SOURCE")" = "KUBERNETES_VERSION=$KUBERNETES_VERSION"$'\n'"KUBERNETES_JSON_SCHEMA_REF=$KUBERNETES_JSON_SCHEMA_REF" ] ||
    die "install/core-schemas were not made from KUBERNETES_VERSION $KUBERNETES_VERSION at KUBERNETES_JSON_SCHEMA_REF $KUBERNETES_JSON_SCHEMA_REF, which install/versions.env pins; run hack/crd-schemas.sh --update"
  if [ -z "${KUBECONFORM:-}" ]; then
    KUBECONFORM="$(cd "$ROOT" && go tool -n kubeconform)" || die "could not locate go tool kubeconform"
    [ -n "$KUBECONFORM" ] || die "could not locate go tool kubeconform"
  fi

  lint_set "defaults"
  for overlay in "$CHART"/profiles/*.yaml; do
    [ -f "$overlay" ] || die "no profile overlays in $CHART/profiles"
    name="$(basename "$overlay" .yaml)"
    lint_profile "$name" "$overlay"
  done
  [ ! -f "$CHART/profiles/mock.yaml" ] || lint_set "selfhosted" -f "$CHART/profiles/mock.yaml" -f "$FIXTURES/selfhosted.yaml"
  lint_set "subscription" --set subscription.enabled=true --set-string "subscription.image=$SUBSCRIPTION_IMAGE"

  log "kubeconform: charts/testdata/golden"
  kubeconform "$GOLDEN" || die "charts/testdata/golden is invalid"
  log "kubeconform: test/e2e/testdata"
  kubeconform "$E2E_DATA" || die "test/e2e/testdata is invalid"
  log "chart and test data are valid"
}

main "$@"
