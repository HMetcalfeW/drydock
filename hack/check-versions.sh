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

check_go_mod
check_dockerfile
check_terraform
[ "$failures" -eq 0 ] || die "$failures version mismatch(es)"
log "versions consistent"
