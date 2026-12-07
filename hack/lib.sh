#!/usr/bin/env bash
# Shared shell library, sourced by every script in hack/. Works on bash 3.2.
set -euo pipefail

# No external command runs before use_system_path can be called: a script that handles a secret must
# not look anything up on the caller's PATH, which may start with .bin.
case "${BASH_SOURCE[0]}" in
  */*) _lib_dir="$(cd "${BASH_SOURCE[0]%/*}" && pwd)" ;;
  *) _lib_dir="$(pwd)" ;;
esac
ROOT="${_lib_dir%/*}"
unset _lib_dir
export ROOT

export PATH="$ROOT/.bin:$PATH"
export KUBECONFIG="$ROOT/.kube/config"

set -a
# shellcheck disable=SC1091
. "$ROOT/install/versions.env"
set +a

_script_name="${0##*/}"

# The directories system tools are looked up in by a script that handles a secret or a credential.
SYSTEM_PATH="/usr/bin:/bin:/usr/sbin:/sbin"

# Replaces PATH with SYSTEM_PATH: not .bin, not the caller's directories. A script that passes a
# secret to a tool calls this first, runs project tools only through trusted_tool, and everything else
# by name from the system directories.
use_system_path() {
  PATH="$SYSTEM_PATH"
  export PATH
}

# trusted_tool NAME: prints the absolute path of .bin/NAME when its sha256 is the one install/binaries.sha256
# tracks for this platform, and dies otherwise. .bin is ignored by git, so anything can be put there;
# a tool that receives a secret on stdin or in its environment must be the binary make tools verified.
trusted_tool() {
  local name="${1:?trusted_tool NAME}" bin want got plat
  # The lookups below (uname, awk, the hash tool) must not find anything in .bin either.
  local PATH="$SYSTEM_PATH"
  bin="$ROOT/.bin/$name"
  plat="$(platform)"
  want="$(awk -v key="$plat/$name" '$2 == key { print $1 }' "$ROOT/install/binaries.sha256")"
  [ -n "$want" ] || die "install/binaries.sha256 has no hash for $plat/$name; run make tools"
  [ -f "$bin" ] && [ ! -L "$bin" ] && [ -x "$bin" ] || die "$name is missing from .bin or is not a plain executable file; run make tools"
  got="$(sha256_of "$bin")"
  [ "$got" = "$want" ] || die "$name in .bin is not the verified binary (sha256 differs from install/binaries.sha256); run make tools"
  printf '%s\n' "$bin"
}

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
