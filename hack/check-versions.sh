#!/usr/bin/env bash
# Fails unless every file that restates a pin from install/versions.env agrees with it.
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

# Pinned in terraform/kind/versions.tf and .terraform.lock.hcl, not in versions.env.
KIND_PROVIDER_VERSION=0.13.0
# Pinned in infra/aws/bedrock/versions.tf and .terraform.lock.hcl, not in versions.env.
AWS_PROVIDER_VERSION=6.75.0

failures=0

fail() {
  log "mismatch: $*"
  failures=$((failures + 1))
}

check_go_mod() {
  local file="$ROOT/go.mod" got
  [ -f "$file" ] || {
    fail "go.mod is missing"
    return 0
  }
  got="$(awk '$1 == "go" { print $2; exit }' "$file")"
  [ "$got" = "$GO_VERSION" ] || fail "go.mod has go '${got:-<none>}', versions.env GO_VERSION is '$GO_VERSION'"
}

check_dockerfile() {
  local file="$ROOT/Dockerfile"
  [ -f "$file" ] || {
    fail "Dockerfile is missing"
    return 0
  }
  # The tag must end at the version: golang:1.27.4 matches, golang:1.27.40 and golang:1.27 do not.
  grep -Eq "^FROM[[:space:]]+(--[^[:space:]]+[[:space:]]+)*golang:$GO_VERSION([@[:space:]]|\$)" "$file" ||
    fail "Dockerfile has no 'FROM golang:$GO_VERSION' builder stage (GO_VERSION in versions.env)"
}

check_terraform() {
  local file="$ROOT/terraform/kind/versions.tf"
  [ -f "$file" ] || {
    fail "terraform/kind/versions.tf is missing"
    return 0
  }
  grep -Fq "~> $TERRAFORM_VERSION" "$file" ||
    fail "terraform/kind/versions.tf lacks '~> $TERRAFORM_VERSION' (TERRAFORM_VERSION in versions.env)"
  grep -Fq "$KIND_PROVIDER_VERSION" "$file" ||
    fail "terraform/kind/versions.tf lacks kind provider version $KIND_PROVIDER_VERSION"
}

check_opentofu() {
  local file="$ROOT/infra/aws/bedrock/versions.tf"
  [ -f "$file" ] || {
    fail "infra/aws/bedrock/versions.tf is missing"
    return 0
  }
  grep -Fq "~> $OPENTOFU_VERSION" "$file" ||
    fail "infra/aws/bedrock/versions.tf lacks '~> $OPENTOFU_VERSION' (OPENTOFU_VERSION in versions.env)"
  grep -Fq "\"$AWS_PROVIDER_VERSION\"" "$file" ||
    fail "infra/aws/bedrock/versions.tf lacks AWS provider version $AWS_PROVIDER_VERSION"
}

check_kagent_config() {
  local file="$ROOT/install/kagent-config.yaml" got
  [ -f "$file" ] || {
    fail "install/kagent-config.yaml is missing"
    return 0
  }
  # The version: key inside the two-space-indented install.substrate block.
  got="$(awk '
    /^  substrate:/ { ins = 1; next }
    ins && /^  [^ ]/ { ins = 0 }
    ins && $1 == "version:" { gsub(/"/, "", $2); print $2; exit }
  ' "$file")"
  [ "$got" = "$SUBSTRATE_VERSION" ] ||
    fail "install/kagent-config.yaml has install.substrate.version '${got:-<none>}', versions.env SUBSTRATE_VERSION is '$SUBSTRATE_VERSION'"
}

# KUBERNETES_VERSION selects the core schemas hack/lint-chart.sh validates against, so it must be the
# Kubernetes version the kind node image runs: the tag vX.Y.Z of KIND_NODE_IMAGE.
check_kubernetes_version() {
  local tag
  tag="$(printf '%s\n' "${KIND_NODE_IMAGE:-}" | sed -n 's/^[^@]*:v\([0-9][0-9.]*\)\(@.*\)\{0,1\}$/\1/p')"
  [ -n "$tag" ] || {
    fail "KIND_NODE_IMAGE '${KIND_NODE_IMAGE:-<unset>}' has no tag vX.Y.Z, so KUBERNETES_VERSION cannot be checked"
    return 0
  }
  [ "${KUBERNETES_VERSION:-}" = "$tag" ] ||
    fail "KUBERNETES_VERSION '${KUBERNETES_VERSION:-<unset>}' differs from the version '$tag' in KIND_NODE_IMAGE (versions.env)"
}

# The lint tools come from .bin/ (hack/tools.sh, verified by checksum). A .bin/ left over from an
# older pin would lint with the wrong version, so a present but stale tool fails here; an absent one
# is reported by `make lint-prereqs`.
bin_version() {
  local bin="$ROOT/.bin/$1"
  case "$1" in
    terraform) CHECKPOINT_DISABLE=1 "$bin" version 2>/dev/null | awk 'NR == 1 { sub(/^Terraform v/, ""); print; exit }' ;;
    tofu) "$bin" version 2>/dev/null | awk 'NR == 1 { sub(/^OpenTofu v/, ""); print; exit }' ;;
    tflint) "$bin" --version 2>/dev/null | awk 'NR == 1 { print $3; exit }' ;;
    golangci-lint) "$bin" --version 2>/dev/null | awk 'NR == 1 { print $4; exit }' ;;
    shellcheck) "$bin" --version 2>/dev/null | awk '$1 == "version:" { print $2; exit }' ;;
  esac
}

check_bin_tool() {
  local tool="$1" var="$2" want="$3" got
  [ -x "$ROOT/.bin/$tool" ] || return 0
  got="$(bin_version "$tool" || true)"
  [ "$got" = "$want" ] ||
    fail ".bin/$tool is '${got:-<unreadable>}', need $want ($var in versions.env); run: make tools"
}

check_go_mod
check_dockerfile
check_terraform
check_opentofu
check_kagent_config
check_kubernetes_version
check_bin_tool terraform TERRAFORM_VERSION "$TERRAFORM_VERSION"
check_bin_tool tofu OPENTOFU_VERSION "$OPENTOFU_VERSION"
check_bin_tool tflint TFLINT_VERSION "$TFLINT_VERSION"
check_bin_tool golangci-lint GOLANGCI_LINT_VERSION "$GOLANGCI_LINT_VERSION"
check_bin_tool shellcheck SHELLCHECK_VERSION "$SHELLCHECK_VERSION"
[ "$failures" -eq 0 ] || die "$failures version mismatch(es)"
log "versions consistent"
