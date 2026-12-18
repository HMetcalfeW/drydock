#!/usr/bin/env bash
# Installs the pinned tools (kubectl, helm, kind, kagent, jq, gitleaks, terraform, tflint,
# golangci-lint, shellcheck, tofu, tflint-ruleset-aws) into .bin/, each verified against
# install/checksums.txt. A tool whose .bin/<tool> already reports the pinned version is skipped.
#
#   hack/tools.sh              install for this platform
#   hack/tools.sh --verify-all download and verify all 36 assets without installing (version bumps)
#   hack/tools.sh --update-binaries   write install/binaries.sha256 from the verified assets (version bumps)
#   hack/tools.sh --check-binaries    offline: install/binaries.sha256 is complete and matches checksums.txt
#   hack/tools.sh --verify-binaries   compare the binaries inside all 36 assets (every platform) with the file (make drift)
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

TOOLS="kubectl helm kind kagent jq gitleaks terraform tflint golangci-lint shellcheck tofu tflint-ruleset-aws"
PLATFORMS="darwin-arm64 linux-amd64 linux-arm64"
CHECKSUMS="$ROOT/install/checksums.txt"
BINARIES="$ROOT/install/binaries.sha256"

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

# Downloads ASSET into .cache/ unless a regular file with the pinned digest is already there.
fetch_cached() {
  local asset="$1" url="$2" want="$3" dest="$ROOT/.cache/$1"
  if [ -d "$dest" ]; then
    die "refusing directory destination: $dest"
  fi
  if [ -f "$dest" ] && [ ! -L "$dest" ] && [ "$(sha256_of "$dest")" = "$want" ]; then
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

# Prints the sha256 of the binary of TOOL on PLAT: the verified asset itself for a bare binary, else
# the member extracted from the verified archive. These are the digests scripts that hand a secret to a
# tool check .bin/TOOL against (trusted_tool in lib.sh): .bin is ignored by git and can hold anything.
binary_digest() {
  local tool="$1" plat="$2" scratch digest
  resolve "$tool" "$plat"
  fetch_cached "$ASSET" "$URL" "$(checksum_for "$ASSET")"
  if [ -z "$MEMBER" ]; then
    sha256_of "$ROOT/.cache/$ASSET"
    return 0
  fi
  scratch="$(mktemp -d "$ROOT/.cache/extract.XXXXXX")"
  if ! extract "$ROOT/.cache/$ASSET" "$scratch" "$MEMBER"; then
    rm -rf "$scratch"
    die "could not extract $MEMBER from $ASSET"
  fi
  digest="$(sha256_of "$scratch/$MEMBER")"
  rm -rf "$scratch"
  printf '%s\n' "$digest"
}

# Rewrites install/binaries.sha256: "<binary sha256>  <platform>/<tool>  <sha256 of the asset it came from>".
update_binaries() {
  local plat tool tmp
  mkdir -p "$ROOT/.cache"
  tmp="$(mktemp "$ROOT/.cache/binaries.XXXXXX")"
  {
    printf '%s\n' '# sha256 of the binary of every pinned tool on every platform, from the verified release assets of' \
      '# install/checksums.txt (the third column is that asset'"'"'s digest). Generated by hack/tools.sh' \
      '# --update-binaries; hack/tools.sh --check-binaries (make lint) and --verify-binaries (make drift) fail' \
      '# when it is stale. trusted_tool in hack/lib.sh runs .bin/<tool> only when it matches this file.'
    for plat in $PLATFORMS; do
      for tool in $TOOLS; do
        resolve "$tool" "$plat"
        printf '%s  %s/%s  %s\n' "$(binary_digest "$tool" "$plat")" "$plat" "$tool" "$(checksum_for "$ASSET")"
      done
    done
  } >"$tmp"
  mv "$tmp" "$BINARIES"
  log "wrote $BINARIES"
}

# Fails when install/binaries.sha256 lacks a platform/tool, repeats or adds one, or was made from an
# asset other than the one install/checksums.txt pins now. A bare binary's digest is its asset's.
check_binaries() {
  local plat tool line want failures=0 count
  [ -f "$BINARIES" ] || die "missing $BINARIES; run hack/tools.sh --update-binaries"
  for plat in $PLATFORMS; do
    for tool in $TOOLS; do
      resolve "$tool" "$plat"
      want="$(checksum_for "$ASSET")"
      count="$(awk -v k="$plat/$tool" '$1 !~ /^#/ && $2 == k' "$BINARIES" | wc -l | tr -d ' ')"
      if [ "$count" != 1 ]; then
        log "install/binaries.sha256 has $count entries for $plat/$tool, want 1"
        failures=$((failures + 1))
        continue
      fi
      line="$(awk -v k="$plat/$tool" '$1 !~ /^#/ && $2 == k' "$BINARIES")"
      case "$line" in
        *"  $want") ;;
        *)
          log "install/binaries.sha256: $plat/$tool was made from another asset than checksums.txt pins; run hack/tools.sh --update-binaries"
          failures=$((failures + 1))
          ;;
      esac
      if [ -z "$MEMBER" ] && [ "${line%% *}" != "$want" ]; then
        log "install/binaries.sha256: $plat/$tool is a bare binary, so its digest is its asset's"
        failures=$((failures + 1))
      fi
    done
  done
  count="$(awk '$1 !~ /^#/ && NF' "$BINARIES" | wc -l | tr -d ' ')"
  [ "$count" = 36 ] || {
    log "install/binaries.sha256 has $count entries, want 36"
    failures=$((failures + 1))
  }
  [ "$failures" -eq 0 ] || die "$failures problem(s) in install/binaries.sha256"
  log "install/binaries.sha256 is complete and matches install/checksums.txt"
}

# Downloads (or reuses, as --verify-all does) the assets of every platform, each checked against
# install/checksums.txt, and fails when the binary inside one differs from install/binaries.sha256.
# --update-binaries writes the file; --check-binaries checks it against checksums.txt without a download.
verify_binaries() {
  local plat tool got failures=0
  mkdir -p "$ROOT/.cache"
  for plat in $PLATFORMS; do
    for tool in $TOOLS; do
      got="$(binary_digest "$tool" "$plat")"
      if ! awk -v k="$plat/$tool" -v d="$got" '$1 !~ /^#/ && $2 == k && $1 == d { found = 1 } END { exit !found }' "$BINARIES"; then
        log "install/binaries.sha256 does not hold $got for $plat/$tool"
        failures=$((failures + 1))
      fi
    done
  done
  [ "$failures" -eq 0 ] || die "$failures binary digest(s) differ from install/binaries.sha256; run hack/tools.sh --update-binaries"
  log "verified the binaries of all assets on every platform"
}

case "${1:-}" in
  "") install_all ;;
  --verify-all) verify_all ;;
  --update-binaries) update_binaries ;;
  --check-binaries) check_binaries ;;
  --verify-binaries) verify_binaries ;;
  *)
    log "usage: tools.sh [--verify-all|--update-binaries|--check-binaries|--verify-binaries]"
    exit 2
    ;;
esac
