#!/usr/bin/env bash
# Shared shell library, sourced by every script in hack/. Works on bash 3.2.
set -euo pipefail

_lib_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(dirname "$_lib_dir")"
unset _lib_dir
export ROOT

export PATH="$ROOT/.bin:$PATH"
export KUBECONFIG="$ROOT/.kube/config"

set -a
# shellcheck disable=SC1091
. "$ROOT/install/versions.env"
set +a

_script_name="${0##*/}"

log() {
  printf '%s: %s\n' "$_script_name" "$*" >&2
}

die() {
  log "error: $*"
  exit 1
}

require_cmd() {
  local name="${1:?require_cmd NAME HINT}"
  local hint="${2:-}"
  command -v "$name" >/dev/null 2>&1 || die "$name not found on PATH; $hint"
}

# Reads the variable by name and never prints its value.
require_env() {
  local var="${1:?require_env VAR}"
  [ -n "${!var:-}" ] || die "environment variable $var is required (unset or empty)"
}

platform() {
  local os arch
  os="$(uname -s)"
  arch="$(uname -m)"
  case "$os-$arch" in
    Darwin-arm64) echo darwin-arm64 ;;
    Linux-x86_64 | Linux-amd64) echo linux-amd64 ;;
    Linux-aarch64 | Linux-arm64) echo linux-arm64 ;;
    *) die "unsupported platform: $os $arch" ;;
  esac
}

sha256_of() {
  local file="${1:?sha256_of FILE}"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$file" | cut -d ' ' -f 1
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$file" | cut -d ' ' -f 1
  else
    die "neither sha256sum nor shasum found on PATH"
  fi
}

_lower() {
  printf '%s' "$1" | tr '[:upper:]' '[:lower:]'
}

verify_sha256() {
  local file="${1:?verify_sha256 FILE HEX}"
  local want got
  want="$(_lower "${2:?verify_sha256 FILE HEX}")"
  got="$(sha256_of "$file")"
  [ "$got" = "$want" ] || die "sha256 mismatch for $file: expected $want, got $got"
}

fetch_verified() {
  local url="${1:?fetch_verified URL DEST HEX}"
  local dest="${2:?fetch_verified URL DEST HEX}"
  local want
  want="$(_lower "${3:?fetch_verified URL DEST HEX}")"
  local tmp got
  mkdir -p "$ROOT/.cache" "$(dirname "$dest")"
  tmp="$(mktemp "$ROOT/.cache/fetch.XXXXXX")"
  if ! curl -fsSL -o "$tmp" "$url"; then
    rm -f "$tmp"
    die "download failed: $url"
  fi
  got="$(sha256_of "$tmp")"
  if [ "$got" != "$want" ]; then
    rm -f "$tmp"
    die "sha256 mismatch for $url: expected $want, got $got"
  fi
  mv "$tmp" "$dest"
}
