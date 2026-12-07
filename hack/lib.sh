#!/usr/bin/env bash
# Shared shell library, sourced by every script in hack/. Works on bash 3.2.
set -euo pipefail

# The names exported when the script started, kept for clean_env to check. compgen is a builtin, and
# no external command runs before clean_env can re-execute a script that handles a secret: it must not
# look anything up on the caller's PATH, which may start with .bin.
_drydock_initial_env="$(compgen -e)"

# CDPATH="" keeps an inherited CDPATH from making cd resolve the directory somewhere else (and print it).
case "${BASH_SOURCE[0]}" in
  */*) _lib_dir="$(CDPATH="" cd -P -- "${BASH_SOURCE[0]%/*}" && pwd -P)" ;;
  *) _lib_dir="$(CDPATH="" cd -P -- . && pwd -P)" ;;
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

# The directories where a docker CLI lives when it is not a system one (Docker Desktop, Homebrew). Only
# commands that need docker and hold no secret of the script's own (kind, docker) get them, after
# SYSTEM_PATH.
DOCKER_DIRS="/usr/local/bin:/opt/homebrew/bin"

# Replaces PATH with SYSTEM_PATH: not .bin, not the caller's directories. A script that passes a
# secret to a tool calls this first, runs project tools only through trusted_tool, and everything else
# by name from the system directories.
use_system_path() {
  PATH="$SYSTEM_PATH"
  export PATH
}

# clean_env NAMES "$@": a script that handles a secret calls it first, right after sourcing this file,
# and it re-executes the script once under `env -i` with an explicit list, so nothing else of the
# caller's environment (CDPATH, BASH_ENV, SHELLOPTS, DEVELOPER_DIR, SDKROOT, GIT_*, proxies, ...)
# reaches the script or anything it starts. The list is PATH=SYSTEM_PATH, LANG=C, LC_ALL=C, TERM and
# TMPDIR (absolute only) when set, HOME from the password database (not $HOME), and NAMES: a
# space-separated list of the variables this script documents it needs, where NAME* means every
# variable with that prefix and HOME means the caller's HOME is kept. The re-executed script is
# marked with its own pid (exec keeps it); it checks that nothing outside the list is exported, so a
# marker set by the caller cannot skip the cleaning. The steps before the exec are shell builtins and
# /usr/bin/env: nothing is looked up on the caller's PATH, in .bin or in the working directory.
clean_env() {
  local names="${1-}" name var allowed
  shift
  if [ "${_DRYDOCK_CLEAN-}" = "$$" ]; then
    PATH="$SYSTEM_PATH"
    allowed=" PATH HOME TERM LANG LC_ALL TMPDIR _DRYDOCK_CLEAN PWD OLDPWD SHLVL _ $names "
    for var in $_drydock_initial_env; do
      case "$allowed" in *" $var "*) continue ;; esac
      for name in $names; do
        case "$name" in
          *'*') case "$var" in "${name%\*}"*) continue 2 ;; esac ;;
        esac
      done
      die "the environment is not the clean one: $var is exported (internal error)"
    done
    if [ -z "${HOME+x}" ]; then
      HOME="$(passwd_home)" || die "cannot find this user's home directory in the password database"
    fi
    export PATH HOME
    return 0
  fi
  local keep=("PATH=$SYSTEM_PATH" "LANG=C" "LC_ALL=C" "_DRYDOCK_CLEAN=$$")
  [ -z "${TERM+x}" ] || keep+=("TERM=$TERM")
  case "${TMPDIR-}" in /*) keep+=("TMPDIR=$TMPDIR") ;; esac
  for name in $names; do
    case "$name" in
      *'*') for var in $(compgen -e "${name%\*}"); do keep+=("$var=${!var}"); done ;;
      *[!A-Za-z0-9_]* | [0-9]* | "") die "clean_env: unexpected variable name '$name'" ;;
      *) [ -z "${!name+x}" ] || keep+=("$name=${!name}") ;;
    esac
  done
  exec /usr/bin/env -i "${keep[@]}" "$BASH" -p "$0" "$@"
}

# Prints the home directory of the current user from the password database (not from $HOME), or fails.
# Uses /usr/bin/id by path, and PATH is the system directories where it is called.
passwd_home() {
  local user home
  user="$(/usr/bin/id -un)" || return 1
  case "$user" in
    "" | -* | +* | *[!A-Za-z0-9._-]*) return 1 ;;
  esac
  eval "home=~$user"
  case "$home" in
    /*) printf '%s\n' "$home" ;;
    *) return 1 ;;
  esac
}

# Makes the variables NAMES shell variables that no child process receives: a secret goes to a tool
# on its stdin, never in its environment.
withhold_from_children() {
  local name
  for name in "$@"; do
    [ -n "$name" ] || continue
    # shellcheck disable=SC2163 # NAME holds the variable to change, as export -n wants
    [ -z "${!name+x}" ] || export -n "$name"
  done
}

# Like use_system_path, plus the directories docker lives in.
use_docker_path() {
  PATH="$SYSTEM_PATH:$DOCKER_DIRS"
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

# check_chart_files: exits when charts/drydock holds a file git does not track, ignored or not (a
# templates/x.private.yaml that .gitignore hides would be rendered and applied all the same). Tracked
# files that were modified are allowed: git status shows them. git runs with no attributes file, hook
# or filesystem monitor from configuration, and ls-files runs no filter.
check_chart_files() {
  local extra
  command -v git >/dev/null 2>&1 || die "git not found; it is needed to check that charts/drydock holds only tracked files"
  extra="$(git -c core.attributesFile=/dev/null -c core.excludesFile=/dev/null -c core.hooksPath=/dev/null -c core.fsmonitor=false \
    -C "$ROOT" ls-files -o -z -- charts/drydock | tr '\0' '\n')" ||
    die "git cannot list the files of charts/drydock; is $ROOT a git work tree?"
  [ -z "$extra" ] || die "charts/drydock holds files git does not track (untracked or ignored); helm would render them. Remove them or commit them:
$(printf '%s\n' "$extra" | head -n 20)"
}

CLUSTER_NAME=drydock
KUBECONFIG_DIR=""

# Removes the private kubeconfig use_cluster_kubeconfig wrote. A script with its own EXIT trap calls it there.
remove_kubeconfig() {
  [ -z "$KUBECONFIG_DIR" ] || rm -rf "$KUBECONFIG_DIR"
  KUBECONFIG_DIR=""
}

# use_cluster_kubeconfig: a script that hands a secret or a credential to kubectl or helm talks to the
# cluster through a kubeconfig it generated itself, not .kube/config (ignored by git, so it can hold an
# exec plugin or a foreign server that would receive the Secret). It writes `kind get kubeconfig` from
# the verified kind into a private 0700 directory, refuses it when it names an exec or auth-provider
# plugin, a proxy, a credential file or any server other than https://127.0.0.1:PORT, points KUBECONFIG
# at it. The script removes it on exit (trap remove_kubeconfig EXIT, or remove_kubeconfig in its own
# trap). kind finds docker in the system directories and DOCKER_DIRS.
use_cluster_kubeconfig() {
  local kind cfg servers bad
  kind="$(trusted_tool kind)"
  KUBECONFIG_DIR="$(umask 077 && mktemp -d "${TMPDIR:-/tmp}/drydock-kubeconfig.XXXXXX")" ||
    die "cannot create a private directory for the kubeconfig"
  # A refusal below removes the directory before it exits: the caller's trap is not set yet.
  kube_die() {
    remove_kubeconfig
    die "$@"
  }
  cfg="$KUBECONFIG_DIR/config"
  (umask 077 && env "PATH=$SYSTEM_PATH:$DOCKER_DIRS" "$kind" get kubeconfig --name "$CLUSTER_NAME" >"$cfg" 2>/dev/null) ||
    kube_die "kind cannot print the kubeconfig of cluster $CLUSTER_NAME; run make cluster"
  if grep -Eq '(^|[[:space:]-])(exec|auth-provider|proxy-url|tokenFile|certificate-authority|client-certificate|client-key):' "$cfg"; then
    kube_die "the kubeconfig of cluster $CLUSTER_NAME names a plugin, a proxy or a credential file; refusing to send a secret through it"
  fi
  servers="$(grep -E '^[[:space:]]*server:' "$cfg" || true)"
  [ -n "$servers" ] || kube_die "the kubeconfig of cluster $CLUSTER_NAME has no server"
  bad="$(printf '%s\n' "$servers" | grep -Ev '^[[:space:]]*server:[[:space:]]*https://127\.0\.0\.1:[0-9]+[[:space:]]*$' || true)"
  [ -z "$bad" ] || kube_die "the kubeconfig of cluster $CLUSTER_NAME has a server other than https://127.0.0.1:PORT; refusing to send a secret to it"
  KUBECONFIG="$cfg"
  export KUBECONFIG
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
