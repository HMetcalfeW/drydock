#!/usr/bin/env bash
# Installs the pinned tools (kubectl, helm, kind, kagent, jq, gitleaks, terraform, tflint,
# golangci-lint, shellcheck, tofu, tflint-ruleset-aws) into .bin/, each verified against
# install/checksums.txt. A tool whose .bin/<tool> already reports the pinned version is skipped.
#
#   hack/tools.sh              install for this platform
#   hack/tools.sh --verify-all download and verify all 36 assets without installing (version bumps)
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

TOOLS="kubectl helm kind kagent jq gitleaks terraform tflint golangci-lint shellcheck tofu tflint-ruleset-aws"
PLATFORMS="darwin-arm64 linux-amd64 linux-arm64"
CHECKSUMS="$ROOT/install/checksums.txt"

# Sets ASSET (name in checksums.txt), URL, and MEMBER (path inside the archive, empty for a bare
# binary) for TOOL on PLATFORM.
resolve() {
  local tool="$1" plat="$2" os arch
  os="${plat%-*}"
  arch="${plat#*-}"
  MEMBER=""
  case "$tool" in
    kubectl)
      ASSET="kubectl-$plat"
      URL="https://dl.k8s.io/release/v$KUBECTL_VERSION/bin/$os/$arch/kubectl"
      ;;
    helm)
      ASSET="helm-v$HELM_VERSION-$plat.tar.gz"
      URL="https://get.helm.sh/$ASSET"
      MEMBER="$plat/helm"
      ;;
    kind)
      ASSET="kind-$plat"
      URL="https://github.com/kubernetes-sigs/kind/releases/download/v$KIND_VERSION/$ASSET"
      ;;
    kagent)
      ASSET="kagent-$plat"
      URL="https://github.com/kagent-dev/kagent/releases/download/v$KAGENT_VERSION/$ASSET"
      ;;
    jq)
      [ "$os" = darwin ] && os=macos
      ASSET="jq-$os-$arch"
      URL="https://github.com/jqlang/jq/releases/download/jq-$JQ_VERSION/$ASSET"
      ;;
    gitleaks)
      [ "$arch" = amd64 ] && arch=x64
      ASSET="gitleaks_${GITLEAKS_VERSION}_${os}_${arch}.tar.gz"
      URL="https://github.com/gitleaks/gitleaks/releases/download/v$GITLEAKS_VERSION/$ASSET"
      MEMBER="gitleaks"
      ;;
    terraform)
      ASSET="terraform_${TERRAFORM_VERSION}_${os}_${arch}.zip"
      URL="https://releases.hashicorp.com/terraform/$TERRAFORM_VERSION/$ASSET"
      MEMBER="terraform"
      ;;
    tflint)
      ASSET="tflint_${os}_${arch}.zip"
      URL="https://github.com/terraform-linters/tflint/releases/download/v$TFLINT_VERSION/$ASSET"
      MEMBER="tflint"
      ;;
    golangci-lint)
      ASSET="golangci-lint-$GOLANGCI_LINT_VERSION-$plat.tar.gz"
      URL="https://github.com/golangci/golangci-lint/releases/download/v$GOLANGCI_LINT_VERSION/$ASSET"
      MEMBER="golangci-lint-$GOLANGCI_LINT_VERSION-$plat/golangci-lint"
      ;;
    shellcheck)
      case "$arch" in
        arm64) arch=aarch64 ;;
        amd64) arch=x86_64 ;;
      esac
      ASSET="shellcheck-v$SHELLCHECK_VERSION.$os.$arch.tar.gz"
      URL="https://github.com/koalaman/shellcheck/releases/download/v$SHELLCHECK_VERSION/$ASSET"
      MEMBER="shellcheck-v$SHELLCHECK_VERSION/shellcheck"
      ;;
    tofu)
      ASSET="tofu_${OPENTOFU_VERSION}_${os}_${arch}.zip"
      URL="https://github.com/opentofu/opentofu/releases/download/v$OPENTOFU_VERSION/$ASSET"
      MEMBER="tofu"
      ;;
    tflint-ruleset-aws)
      ASSET="tflint-ruleset-aws_${os}_${arch}.zip"
      URL="https://github.com/terraform-linters/tflint-ruleset-aws/releases/download/v$TFLINT_AWS_RULESET_VERSION/$ASSET"
      MEMBER="tflint-ruleset-aws"
      ;;
    *) die "unknown tool: $tool" ;;
  esac
}

checksum_for() {
  local asset="$1" want
  [ -f "$CHECKSUMS" ] || die "missing $CHECKSUMS"
  want="$(awk -v a="$asset" '$1 !~ /^#/ && $2 == a { print $1 }' "$CHECKSUMS")"
  [ -n "$want" ] || die "no checksum for $asset in install/checksums.txt"
  printf '%s\n' "$want"
}

# Downloads ASSET into .cache/ unless a file with the pinned digest is already there.
fetch_cached() {
  local asset="$1" url="$2" want="$3" dest="$ROOT/.cache/$1"
  if [ -f "$dest" ] && [ "$(sha256_of "$dest")" = "$want" ]; then
    log "cached $asset"
    return 0
  fi
  log "downloading $asset"
  fetch_verified "$url" "$dest" "$want"
}

# True when .bin/TOOL reports the pinned version.
at_pinned_version() {
  local tool="$1" bin="$ROOT/.bin/$1" out needle
  [ -x "$bin" ] || return 1
  case "$tool" in
    kubectl)
      needle="v$KUBECTL_VERSION"
      out="$("$bin" version --client 2>&1)" || return 1
      ;;
    helm)
      needle="v$HELM_VERSION"
      out="$("$bin" version --short 2>&1)" || return 1
      ;;
    kind)
      needle="v$KIND_VERSION"
      out="$("$bin" version 2>&1)" || return 1
      ;;
    kagent)
      needle="\"kagent_version\":\"$KAGENT_VERSION\""
      out="$("$bin" version 2>&1)" || return 1
      ;;
    jq)
      needle="jq-$JQ_VERSION"
      out="$("$bin" --version 2>&1)" || return 1
      ;;
    gitleaks)
      needle="$GITLEAKS_VERSION"
      out="$("$bin" version 2>&1)" || return 1
      ;;
    terraform)
      needle="Terraform v$TERRAFORM_VERSION"
      out="$(CHECKPOINT_DISABLE=1 "$bin" version 2>&1)" || return 1
      ;;
    tflint)
      needle="version $TFLINT_VERSION"
      out="$("$bin" --version 2>&1)" || return 1
      ;;
    golangci-lint)
      needle="has version $GOLANGCI_LINT_VERSION "
      out="$("$bin" --version 2>&1)" || return 1
      ;;
    shellcheck)
      needle="version: $SHELLCHECK_VERSION"
      out="$("$bin" --version 2>&1)" || return 1
      ;;
    tofu)
      needle="OpenTofu v$OPENTOFU_VERSION"
      out="$("$bin" version 2>&1)" || return 1
      ;;
    tflint-ruleset-aws)
      # A tflint plugin cannot report its version, so the install leaves a stamp beside it.
      needle="tflint-ruleset-aws $TFLINT_AWS_RULESET_VERSION"
      out="$(cat "$ROOT/.bin/.tflint-ruleset-aws.version" 2>&1)" || return 1
      ;;
  esac
  case "$out" in
    *"$needle"*) return 0 ;;
    *) return 1 ;;
  esac
}

# Extracts MEMBER of the archive ARCHIVE (.zip or .tar.gz) into DEST.
extract() {
  local archive="$1" dest="$2" member="$3"
  case "$archive" in
    *.zip)
      require_cmd unzip "install unzip (apt install unzip)"
      unzip -q -o "$archive" "$member" -d "$dest"
      ;;
    *) tar -xzf "$archive" -C "$dest" "$member" ;;
  esac
}

# Installs the verified download CACHED as .bin/TOOL, extracting MEMBER from an archive.
install_binary() {
  local tool="$1" cached="$2" member="$3" scratch src
  mkdir -p "$ROOT/.bin"
  scratch="$(mktemp -d "$ROOT/.cache/extract.XXXXXX")"
  src="$cached"
  if [ -n "$member" ]; then
    extract "$cached" "$scratch" "$member" || {
      rm -rf "$scratch"
      die "could not extract $member from $cached"
    }
    src="$scratch/$member"
  fi
  install -m 0755 "$src" "$ROOT/.bin/.$tool.new"
  mv -f "$ROOT/.bin/.$tool.new" "$ROOT/.bin/$tool"
  rm -rf "$scratch"
}

check_prerequisites() {
  require_cmd docker "install Docker Desktop (brew install --cask docker) or docker.io (apt install docker.io)"
  require_cmd go "brew install go, or apt install golang-go"
}

install_all() {
  local plat tool
  check_prerequisites
  plat="$(platform)"
  mkdir -p "$ROOT/.cache"
  for tool in $TOOLS; do
    if at_pinned_version "$tool"; then
      log "$tool already at the pinned version"
      continue
    fi
    resolve "$tool" "$plat"
    fetch_cached "$ASSET" "$URL" "$(checksum_for "$ASSET")"
    install_binary "$tool" "$ROOT/.cache/$ASSET" "$MEMBER"
    if [ "$tool" = tflint-ruleset-aws ]; then
      printf 'tflint-ruleset-aws %s\n' "$TFLINT_AWS_RULESET_VERSION" >"$ROOT/.bin/.tflint-ruleset-aws.version"
    fi
    log "installed $tool -> .bin/$tool"
  done
}

verify_all() {
  local plat tool count=0
  mkdir -p "$ROOT/.cache"
  for plat in $PLATFORMS; do
    for tool in $TOOLS; do
      resolve "$tool" "$plat"
      fetch_cached "$ASSET" "$URL" "$(checksum_for "$ASSET")"
      count=$((count + 1))
    done
  done
  log "verified $count assets"
}

case "${1:-}" in
  "") install_all ;;
  --verify-all) verify_all ;;
  *)
    log "usage: tools.sh [--verify-all]"
    exit 2
    ;;
esac
