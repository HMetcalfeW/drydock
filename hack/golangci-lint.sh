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
BUILD_TMP=""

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

compute_stamp() {
  local config_sha gcl_sha go_env=""
  config_sha="$(sha256_of "$CONFIG")"
  gcl_sha="$(sha256_of "$GCL_BIN")"
  if command -v go >/dev/null 2>&1; then
    if go_env="$(go env GOVERSION GOOS GOARCH 2>/dev/null)"; then
      go_env="$(printf '%s' "$go_env" | tr '\n' ' ')"
    else
      go_env=""
    fi
  fi
  printf 'config=%s\ngolangci-lint=%s\ngo=%s\n' "$config_sha" "$gcl_sha" "$go_env"
}

cached_ok() {
  local want="$1" got
  [ -f "$DEST" ] && [ ! -L "$DEST" ] && [ -s "$DEST" ] && [ -x "$DEST" ] || return 1
  [ -f "$STAMP_FILE" ] && [ ! -L "$STAMP_FILE" ] && [ -r "$STAMP_FILE" ] || return 1
  got="$(<"$STAMP_FILE")" || return 1
  [ "$got" = "$want" ]
}

build_custom() {
  local want="$1"
  [ ! -d "$DEST" ] || die "refusing directory destination: $DEST"
  [ ! -d "$STAMP_FILE" ] || die "refusing directory destination: $STAMP_FILE"
  trap cleanup EXIT
  trap 'on_signal INT' INT
  trap 'on_signal TERM' TERM
  BUILD_TMP="$(mktemp -d "$ROOT/.bin/.custom-gcl.XXXXXX")"
  (cd "$ROOT" && "$GCL_BIN" custom --destination "$BUILD_TMP") >&2 ||
    die "failed to build custom-gcl from .custom-gcl.yml"
  [ -f "$BUILD_TMP/custom-gcl" ] && [ ! -L "$BUILD_TMP/custom-gcl" ] &&
    [ -s "$BUILD_TMP/custom-gcl" ] && [ -x "$BUILD_TMP/custom-gcl" ] ||
    die "golangci-lint custom did not produce a valid executable at $BUILD_TMP/custom-gcl"
  printf '%s\n' "$want" >"$BUILD_TMP/stamp"
  [ ! -d "$DEST" ] || die "refusing directory destination: $DEST"
  [ ! -L "$DEST" ] || rm -f -- "$DEST"
  [ ! -d "$STAMP_FILE" ] || die "refusing directory destination: $STAMP_FILE"
  [ ! -L "$STAMP_FILE" ] || rm -f -- "$STAMP_FILE"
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
  local want_stamp
  want_stamp="$(compute_stamp)"
  if ! cached_ok "$want_stamp"; then
    build_custom "$want_stamp"
  fi
  exec "$DEST" "$@"
}

main "$@"
