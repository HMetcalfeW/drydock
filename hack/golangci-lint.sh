#!/usr/bin/env bash
# Builds and caches .bin/custom-gcl from .custom-gcl.yml using the pinned .bin/golangci-lint,
# rebuilding whenever .custom-gcl.yml, .bin/golangci-lint or the Go toolchain changes, then execs it.
set -euo pipefail
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

GCL_BIN="$ROOT/.bin/golangci-lint"
CONFIG="$ROOT/.custom-gcl.yml"
DEST="$ROOT/.bin/custom-gcl"
STAMP_FILE="$ROOT/.bin/.custom-gcl.stamp"
STAMP_FORMAT=2
BUILD_TMP=""
GO_VERSION_ACTUAL=""
GO_ENV_STAMP=""
WANT_STAMP=""

cleanup() {
  if [ -n "${BUILD_TMP:-}" ]; then
    rm -rf -- "$BUILD_TMP"
    BUILD_TMP=""
  fi
}

on_signal() {
  local sig="$1"
  cleanup
  trap - EXIT INT TERM
  kill "-$sig" "$$"
}

read_go_env() {
  local raw="" ver="" os="" arch=""
  GO_VERSION_ACTUAL=""
  GO_ENV_STAMP=""
  if command -v go >/dev/null 2>&1; then
    if raw="$(CDPATH="" cd "$ROOT" && go env GOVERSION GOOS GOARCH 2>/dev/null)"; then
      {
        IFS= read -r ver || true
        IFS= read -r os || true
        IFS= read -r arch || true
      } <<<"$raw"
      GO_VERSION_ACTUAL="$ver"
      GO_ENV_STAMP="$ver $os $arch"
    fi
  fi
}

sha256_checked() {
  local file="$1" out=""
  out="$(sha256_of "$file")" || return 1
  [[ "$out" =~ ^[0-9a-f]{64}$ ]] || return 1
  printf '%s' "$out"
}

compute_stamp() {
  local config_sha="" gcl_sha="" wrapper_sha=""
  config_sha="$(sha256_checked "$CONFIG")" || die "failed to hash $CONFIG"
  gcl_sha="$(sha256_checked "$GCL_BIN")" || die "failed to hash $GCL_BIN"
  wrapper_sha="$(sha256_checked "${BASH_SOURCE[0]}")" || die "failed to hash ${BASH_SOURCE[0]}"
  WANT_STAMP="$(printf 'format=%s\nwrapper=%s\nconfig=%s\ngolangci-lint=%s\ngo=%s' \
    "$STAMP_FORMAT" "$wrapper_sha" "$config_sha" "$gcl_sha" "$GO_ENV_STAMP")"
}

cached_ok() {
  local want="$1" got
  [ -f "$DEST" ] && [ ! -L "$DEST" ] && [ -s "$DEST" ] && [ -x "$DEST" ] || return 1
  [ -f "$STAMP_FILE" ] && [ ! -L "$STAMP_FILE" ] && [ -r "$STAMP_FILE" ] || return 1
  got="$(<"$STAMP_FILE")" || return 1
  [ "$got" = "$want" ]
}

build_custom() {
  local want="$1" go_version="${2:-}"
  [ ! -d "$DEST" ] || die "refusing directory destination: $DEST"
  [ ! -d "$STAMP_FILE" ] || die "refusing directory destination: $STAMP_FILE"
  trap cleanup EXIT
  trap 'on_signal INT' INT
  trap 'on_signal TERM' TERM
  BUILD_TMP="$(mktemp -d "$ROOT/.bin/.custom-gcl.XXXXXX")"
  mkdir -p -- "$BUILD_TMP/cfg"
  cp -- "$CONFIG" "$BUILD_TMP/cfg/.custom-gcl.yml"
  if [ -n "$go_version" ]; then
    (CDPATH="" cd "$BUILD_TMP/cfg" && GOTOOLCHAIN="$go_version" "$GCL_BIN" custom --destination "$BUILD_TMP") >&2 ||
      die "failed to build custom-gcl from .custom-gcl.yml"
  else
    (CDPATH="" cd "$BUILD_TMP/cfg" && "$GCL_BIN" custom --destination "$BUILD_TMP") >&2 ||
      die "failed to build custom-gcl from .custom-gcl.yml"
  fi
  [ -f "$BUILD_TMP/custom-gcl" ] && [ ! -L "$BUILD_TMP/custom-gcl" ] &&
    [ -s "$BUILD_TMP/custom-gcl" ] && [ -x "$BUILD_TMP/custom-gcl" ] ||
    die "golangci-lint custom did not produce a valid executable at $BUILD_TMP/custom-gcl"
  printf '%s\n' "$want" >"$BUILD_TMP/stamp"
  [ ! -d "$DEST" ] || die "refusing directory destination: $DEST"
  [ ! -L "$DEST" ] || rm -f -- "$DEST"
  [ ! -d "$STAMP_FILE" ] || die "refusing directory destination: $STAMP_FILE"
  rm -f -- "$STAMP_FILE"
  mv -f -- "$BUILD_TMP/custom-gcl" "$DEST"
  mv -f -- "$BUILD_TMP/stamp" "$STAMP_FILE"
  cleanup
  trap - EXIT INT TERM
}

main() {
  [ -f "$GCL_BIN" ] && [ ! -L "$GCL_BIN" ] && [ -x "$GCL_BIN" ] ||
    die "$GCL_BIN is missing or is not an executable file; run make tools"
  [ -f "$CONFIG" ] && [ ! -L "$CONFIG" ] ||
    die "$CONFIG is missing"
  read_go_env
  compute_stamp
  if ! cached_ok "$WANT_STAMP"; then
    build_custom "$WANT_STAMP" "$GO_VERSION_ACTUAL"
  fi
  exec "$DEST" "$@"
}

main "$@"
