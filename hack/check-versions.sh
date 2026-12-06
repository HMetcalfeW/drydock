#!/usr/bin/env bash
# Fails unless every file that restates a pin from install/versions.env agrees with it.
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

# Pinned in terraform/kind/versions.tf and .terraform.lock.hcl, not in versions.env.
KIND_PROVIDER_VERSION=0.13.0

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

# terraform and tflint are host tools, not downloaded into .bin/. A missing one is reported by
# `make lint-prereqs`; here only a version that does not satisfy the pin fails, with the fix named.
HOST_FIX="brew upgrade hashicorp/tap/terraform tflint"

check_host_terraform() {
  command -v terraform >/dev/null 2>&1 || return 0
  local got want_minor want_patch
  got="$(terraform version 2>/dev/null | awk 'NR == 1 { sub(/^Terraform v/, ""); print; exit }' || true)"
  want_minor="${TERRAFORM_VERSION%.*}"
  want_patch="${TERRAFORM_VERSION##*.}"
  # Same constraint as versions.tf, "~> X.Y.Z": the same X.Y with a patch of at least Z.
  case "$got" in
    "$want_minor".*)
      case "${got##*.}" in
        '' | *[!0-9]*) ;;
        *) [ "${got##*.}" -ge "$want_patch" ] && return 0 ;;
      esac
      ;;
  esac
  fail "host terraform is '${got:-<unreadable>}', need ~> $TERRAFORM_VERSION (TERRAFORM_VERSION in versions.env); run: $HOST_FIX"
}

check_host_tflint() {
  command -v tflint >/dev/null 2>&1 || return 0
  local got
  got="$(tflint --version 2>/dev/null | awk 'NR == 1 { print $3; exit }' || true)"
  [ "$got" = "$TFLINT_VERSION" ] ||
    fail "host tflint is '${got:-<unreadable>}', need $TFLINT_VERSION (TFLINT_VERSION in versions.env); run: $HOST_FIX"
}

check_go_mod
check_dockerfile
check_terraform
check_kagent_config
check_host_terraform
check_host_tflint
[ "$failures" -eq 0 ] || die "$failures version mismatch(es)"
log "versions consistent"
