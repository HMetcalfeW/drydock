#!/bin/bash -p
# Installs the pinned tools (kubectl, helm, kind, kagent, jq, gitleaks, tflint,
# golangci-lint, shellcheck, tofu, tflint-ruleset-aws, grype) into .bin/, each verified against
# install/checksums.txt. A tool already in .bin is kept when .bin/<tool> is a plain executable file, not a
# link, whose sha256 is the one install/binaries.sha256 tracks for this platform; anything else there is
# fetched again and replaced. A bump changes install/versions.env, install/checksums.txt and then
# install/binaries.sha256 (--verify-all, then --update-binaries) before make tools installs the new
# version. make tools stops before it installs anything when install/checksums.txt names an asset digest
# that this platform's line of install/binaries.sha256 was not made from. No file in .bin is run: every
# program the script runs comes from the system directories (SYSTEM_PATH in lib.sh), whatever the caller's
# PATH holds. docker and go, which other targets need, are only looked for on that PATH, outside .bin, and
# never run.
#
#   hack/tools.sh              install for this platform
#   hack/tools.sh --verify-all download and verify all 36 assets without installing (version bumps)
#   hack/tools.sh --update-binaries   write install/binaries.sha256 from the verified assets (version bumps)
#   hack/tools.sh --check-binaries    offline: install/binaries.sha256 is complete and matches checksums.txt
#   hack/tools.sh --verify-binaries   compare the binaries inside all 36 assets (every platform) with the file (make drift)
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here

TOOLS="kubectl helm kind kagent jq gitleaks tflint golangci-lint shellcheck tofu tflint-ruleset-aws grype"
PLATFORMS="darwin-arm64 linux-amd64 linux-arm64"
CHECKSUMS="$ROOT/install/checksums.txt"
BINARIES="$ROOT/install/binaries.sha256"

# lib.sh and make both put .bin on PATH. It is ignored by git and can hold anything, so the programs this
# script runs are looked up in the system directories only. CALLER_PATH is kept for require_host.
CALLER_PATH="$PATH"
use_system_path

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
    grype)
      ASSET="grype_${GRYPE_VERSION}_${os}_${arch}.tar.gz"
      URL="https://github.com/anchore/grype/releases/download/v$GRYPE_VERSION/$ASSET"
      MEMBER="grype"
      ;;
    *) die "unknown tool: $tool" ;;
  esac
}

# A line of install/checksums.txt or install/binaries.sha256 that holds data: it is not blank and its first
# field does not start with #. Fields are separated by spaces and tabs; the groups are the first and second.
DATA_LINE='^[[:blank:]]*([^#[:blank:]][^[:blank:]]*)([[:blank:]]+([^[:blank:]]+))?'

# The two files are read and searched with builtins only, so that --check-binaries starts no process for
# any of its rows.

# Dies when FILE holds a byte other than printable ASCII, tab, LF and CR, so that no line is read as another
# one: bash 5's read drops a NUL. LC_ALL=C makes the range space to ~ the printable ASCII.
require_ascii() {
  local content="" LC_ALL=C
  # read returns 0 only at a NUL, so 1 is a whole file without one.
  if IFS= read -r -d '' content <"$1" || [[ "$content" == *[!$'\t\n\r '-~]* ]]; then
    die "${1#"$ROOT/"} holds a byte other than printable ASCII, tab, LF and CR"
  fi
}

# Reads install/checksums.txt: SUM_SHA[i] and SUM_ASSET[i] are the two fields of its i-th data line.
load_checksums() {
  local line
  [ -f "$CHECKSUMS" ] || die "missing $CHECKSUMS"
  require_ascii "$CHECKSUMS"
  SUM_SHA=()
  SUM_ASSET=()
  while IFS= read -r line || [ -n "$line" ]; do
    [[ "$line" =~ $DATA_LINE ]] || continue
    SUM_SHA+=("${BASH_REMATCH[1]}")
    SUM_ASSET+=("${BASH_REMATCH[3]}")
  done <"$CHECKSUMS"
}

# Sets WANT to the sha256 the loaded checksums.txt pins for ASSET (one line per entry, should it have
# several, which no digest equals), and dies when it has none.
require_checksum() {
  local asset="$1" i
  WANT=""
  for ((i = 0; i < ${#SUM_ASSET[@]}; i++)); do
    [ "${SUM_ASSET[i]}" = "$asset" ] || continue
    [ -z "$WANT" ] || WANT+=$'\n'
    WANT+="${SUM_SHA[i]}"
  done
  [ -n "$WANT" ] || die "no checksum for $asset in install/checksums.txt"
}

checksum_for() {
  load_checksums
  require_checksum "$1"
  printf '%s\n' "$WANT"
}

# Copies ASSET from the main checkout's .cache to DEST when ROOT is a linked worktree, whose .git is a file of
# one line, "gitdir: <main>/.git/worktrees/<name>". The source is not trusted: only a copy with the pinned
# digest is moved into place. Fails, leaving nothing, when there is none.
copy_from_main() {
  local asset="$1" dest="$2" want="$3" text="" nl=$'\n' src tmp
  [ -f "$ROOT/.git" ] && [ ! -L "$ROOT/.git" ] || return 1
  # read returns 1 at the end of the file, and 0 at a NUL, which git never writes.
  ! IFS= read -r -d '' text <"$ROOT/.git" || return 1
  text="${text%"$nl"}"
  [[ "$text" == "gitdir: /"*"/.git/worktrees/"?* && "$text" != *"$nl"* && "${text##*/.git/worktrees/}" != */* ]] || return 1
  text="${text#gitdir: }"
  src="${text%/.git/worktrees/*}/.cache/$asset"
  [ -f "$src" ] && [ ! -L "$src" ] || return 1
  mkdir -p "$ROOT/.cache" && tmp="$(mktemp "$ROOT/.cache/copy.XXXXXX")" || return 1
  if cp "$src" "$tmp" && [ "$(sha256_of "$tmp")" = "$want" ] && mv -f "$tmp" "$dest"; then
    log "copied $asset from the main checkout"
    return 0
  fi
  rm -f "$tmp"
  return 1
}

# Puts ASSET into .cache/ unless a regular file with the pinned digest is already there: a download, or with
# a fourth argument "or-copy" the main checkout's file when it has one. Only an install asks for that. The
# modes for a version bump must request the URL, which a copy of the old version would hide.
fetch_cached() {
  local asset="$1" url="$2" want="$3" copy="${4:-}" dest="$ROOT/.cache/$1"
  if [ -d "$dest" ]; then
    die "refusing directory destination: $dest"
  fi
  if [ -f "$dest" ] && [ ! -L "$dest" ] && [ "$(sha256_of "$dest")" = "$want" ]; then
    log "cached $asset"
    return 0
  fi
  if [ "$copy" = or-copy ] && copy_from_main "$asset" "$dest" "$want"; then
    return 0
  fi
  log "downloading $asset"
  fetch_verified "$url" "$dest" "$want"
}

# Reads install/binaries.sha256: BIN_LINE[i] is its i-th data line as written, BIN_KEY[i] its second field.
load_binaries() {
  local line
  require_ascii "$BINARIES"
  BIN_LINE=()
  BIN_KEY=()
  while IFS= read -r line || [ -n "$line" ]; do
    [[ "$line" =~ $DATA_LINE ]] || continue
    BIN_LINE+=("$line")
    BIN_KEY+=("${BASH_REMATCH[3]}")
  done <"$BINARIES"
}

# Sets FOUND to the loaded lines of binaries.sha256 for KEY (platform/tool), empty when there is none, and
# FOUND_COUNT to how many there are.
find_binary() {
  local key="$1" i
  FOUND=""
  FOUND_COUNT=0
  for ((i = 0; i < ${#BIN_KEY[@]}; i++)); do
    [ "${BIN_KEY[i]}" = "$key" ] || continue
    [ -z "$FOUND" ] || FOUND+=$'\n'
    FOUND+="${BIN_LINE[i]}"
    FOUND_COUNT=$((FOUND_COUNT + 1))
  done
}

# The line of install/binaries.sha256 for TOOL on PLAT, empty when it has none.
binary_line() {
  load_binaries
  find_binary "$2/$1"
  printf '%s\n' "$FOUND"
}

# True when LINE of install/binaries.sha256 was made from the asset with the sha256 ASSET_SHA.
made_from() {
  case "$1" in
    *"  $2") return 0 ;;
  esac
  return 1
}

stale_line() {
  printf '%s\n' "install/binaries.sha256: $1 was made from another asset than checksums.txt pins; run hack/tools.sh --update-binaries"
}

# Prints the binary digest install/binaries.sha256 holds for TOOL on PLAT. Dies when it holds none, or one
# made from another asset than the one pinned now, as after a version bump and before --update-binaries.
tracked_digest() {
  local tool="$1" plat="$2" line want
  [ -f "$BINARIES" ] || die "missing $BINARIES; run hack/tools.sh --update-binaries"
  line="$(binary_line "$tool" "$plat")"
  [ -n "$line" ] || die "install/binaries.sha256 has no hash for $plat/$tool; run hack/tools.sh --update-binaries"
  resolve "$tool" "$plat"
  want="$(checksum_for "$ASSET")"
  made_from "$line" "$want" || die "$(stale_line "$plat/$tool")"
  printf '%s\n' "${line%% *}"
}

# True when .bin/TOOL is the binary install/binaries.sha256 tracks for PLAT. The file is read, never run.
installed() {
  local tool="$1" plat="$2" bin="$ROOT/.bin/$1" want
  want="$(tracked_digest "$tool" "$plat")" || exit 1
  [ -f "$bin" ] && [ ! -L "$bin" ] && [ -x "$bin" ] && [ "$(sha256_of "$bin")" = "$want" ]
}

# Extracts MEMBER of the archive ARCHIVE (.zip or .tar.gz) into DEST. It fails rather than exits, so that the
# caller can remove DEST.
extract() {
  local archive="$1" dest="$2" member="$3"
  case "$archive" in
    *.zip)
      command -v unzip >/dev/null 2>&1 || {
        log "unzip not found on PATH; install unzip (apt install unzip)"
        return 1
      }
      unzip -q -o "$archive" "$member" -d "$dest"
      ;;
    *) tar -xzf "$archive" -C "$dest" "$member" ;;
  esac
}

# Installs the verified download CACHED as .bin/TOOL, extracting MEMBER from an archive.
install_binary() {
  local tool="$1" cached="$2" member="$3" scratch src dest="$ROOT/.bin/$1"
  mkdir -p "$ROOT/.bin"
  # mv would follow a link to a directory and leave the binary inside it.
  [ ! -L "$dest" ] || rm -f "$dest"
  [ ! -d "$dest" ] || die "refusing directory destination: $dest"
  scratch="$(mktemp -d "$ROOT/.cache/extract.XXXXXX")"
  src="$cached"
  if [ -n "$member" ]; then
    extract "$cached" "$scratch" "$member" || {
      rm -rf "$scratch"
      die "could not extract $member from $cached"
    }
    src="$scratch/$member"
  fi
  # install writes into a directory, or a link to one, left at this path, and mv would then move that.
  if ! { rm -rf "$ROOT/.bin/.$tool.new" &&
    install -m 0755 "$src" "$ROOT/.bin/.$tool.new" &&
    mv -f "$ROOT/.bin/.$tool.new" "$dest"; }; then
    rm -rf "$scratch" "$ROOT/.bin/.$tool.new"
    die "could not install .bin/$tool"
  fi
  rm -rf "$scratch"
}

# require_host NAME HINT: NAME is an executable in a directory of CALLER_PATH other than .bin, however
# that directory is spelled (-ef compares the directories themselves). It is looked for, never run: docker
# and go are installed in many places.
require_host() {
  local name="$1" hint="$2" dir IFS=:
  set -f
  for dir in $CALLER_PATH; do
    dir="${dir:-.}"
    if [ ! "$dir" -ef "$ROOT/.bin" ] && [ -f "$dir/$name" ] && [ -x "$dir/$name" ]; then
      set +f
      return 0
    fi
  done
  die "$name not found on PATH; $hint"
}

check_prerequisites() {
  require_host docker "install Docker Desktop (brew install --cask docker) or docker.io (apt install docker.io)"
  require_host go "brew install go, or apt install golang-go"
}

install_all() {
  local plat tool want
  check_prerequisites
  plat="$(platform)"
  mkdir -p "$ROOT/.cache"
  # Every line first, so a stale or missing one installs nothing.
  for tool in $TOOLS; do
    tracked_digest "$tool" "$plat" >/dev/null
  done
  for tool in $TOOLS; do
    if installed "$tool" "$plat"; then
      log "$tool matches install/binaries.sha256"
      continue
    fi
    resolve "$tool" "$plat"
    want="$(checksum_for "$ASSET")"
    fetch_cached "$ASSET" "$URL" "$want" or-copy
    install_binary "$tool" "$ROOT/.cache/$ASSET" "$MEMBER"
    installed "$tool" "$plat" || die ".bin/$tool is not the binary install/binaries.sha256 tracks for $plat/$tool"
    log "installed $tool -> .bin/$tool"
  done
}

verify_all() {
  local plat tool want count=0
  mkdir -p "$ROOT/.cache"
  for plat in $PLATFORMS; do
    for tool in $TOOLS; do
      resolve "$tool" "$plat"
      want="$(checksum_for "$ASSET")"
      fetch_cached "$ASSET" "$URL" "$want"
      count=$((count + 1))
    done
  done
  log "verified $count assets"
}

# Prints the sha256 of the binary of TOOL on PLAT: the verified asset itself for a bare binary, else
# the member extracted from the verified archive. These are the digests scripts that hand a secret to a
# tool check .bin/TOOL against (trusted_tool in lib.sh): .bin is ignored by git and can hold anything.
binary_digest() {
  local tool="$1" plat="$2" scratch want digest
  resolve "$tool" "$plat"
  # Every caller runs this in a command substitution, where errexit is off: each failure is checked here.
  want="$(checksum_for "$ASSET")" || exit 1
  fetch_cached "$ASSET" "$URL" "$want" || exit 1
  if [ -z "$MEMBER" ]; then
    sha256_of "$ROOT/.cache/$ASSET" || die "could not hash $ASSET"
    return 0
  fi
  scratch="$(mktemp -d "$ROOT/.cache/extract.XXXXXX")" || exit 1
  if ! extract "$ROOT/.cache/$ASSET" "$scratch" "$MEMBER"; then
    rm -rf "$scratch"
    die "could not extract $MEMBER from $ASSET"
  fi
  digest="$(sha256_of "$scratch/$MEMBER")" || {
    rm -rf "$scratch"
    die "could not hash $MEMBER from $ASSET"
  }
  rm -rf "$scratch"
  printf '%s\n' "$digest"
}

# Rewrites install/binaries.sha256: "<binary sha256>  <platform>/<tool>  <sha256 of the asset it came from>".
update_binaries() {
  local plat tool tmp digest rows=""
  # Before any download, so that an unreadable record stops here.
  load_checksums
  mkdir -p "$ROOT/.cache"
  # Every row before the temporary file, so that a failure leaves neither it nor a new BINARIES.
  for plat in $PLATFORMS; do
    for tool in $TOOLS; do
      resolve "$tool" "$plat"
      require_checksum "$ASSET"
      digest="$(binary_digest "$tool" "$plat")"
      rows+="$digest  $plat/$tool  $WANT"$'\n'
    done
  done
  tmp="$(mktemp "$ROOT/.cache/binaries.XXXXXX")"
  if ! { {
    printf '%s\n' '# sha256 of the binary of every pinned tool on every platform, from the verified release assets of' \
      '# install/checksums.txt (the third column is that asset'"'"'s digest). Generated by hack/tools.sh' \
      '# --update-binaries; hack/tools.sh --check-binaries (make lint) and --verify-binaries (make drift) fail' \
      '# when it is stale. trusted_tool in hack/lib.sh runs .bin/<tool> only when it matches this file.' &&
      printf '%s' "$rows"
  } >"$tmp" && mv "$tmp" "$BINARIES"; }; then
    rm -f "$tmp"
    die "could not write $BINARIES"
  fi
  log "wrote $BINARIES"
}

# Fails when install/binaries.sha256 lacks a platform/tool, repeats or adds one, or was made from an
# asset other than the one install/checksums.txt pins now. A bare binary's digest is its asset's.
check_binaries() {
  local plat tool failures=0 count
  [ -f "$BINARIES" ] || die "missing $BINARIES; run hack/tools.sh --update-binaries"
  load_checksums
  load_binaries
  for plat in $PLATFORMS; do
    for tool in $TOOLS; do
      resolve "$tool" "$plat"
      require_checksum "$ASSET"
      find_binary "$plat/$tool"
      if [ "$FOUND_COUNT" != 1 ]; then
        log "install/binaries.sha256 has $FOUND_COUNT entries for $plat/$tool, want 1"
        failures=$((failures + 1))
        continue
      fi
      if ! made_from "$FOUND" "$WANT"; then
        log "$(stale_line "$plat/$tool")"
        failures=$((failures + 1))
      fi
      if [ -z "$MEMBER" ] && [ "${FOUND%% *}" != "$WANT" ]; then
        log "install/binaries.sha256: $plat/$tool is a bare binary, so its digest is its asset's"
        failures=$((failures + 1))
      fi
    done
  done
  count="${#BIN_LINE[@]}"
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
