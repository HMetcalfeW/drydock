#!/bin/bash -p
# Records and verifies non-secret SHA-256 fingerprints of the host kubeconfig (~/.kube/config)
# without ever echoing file contents, symlink targets or digests on failure.
#   hack/host-kubeconfig.sh fingerprint PATH
#   hack/host-kubeconfig.sh record BASELINE_FILE
#   hack/host-kubeconfig.sh verify [--remove] [--real-only] BASELINE_FILE
#   hack/host-kubeconfig.sh print-real BASELINE_FILE
#   hack/host-kubeconfig.sh clean BASELINE_FILE
# Re-executes itself once under env -i (clean_env), keeping only HOME from the caller's environment
# (saved in CALLER_HOME) so CI scratch homes are checked too while the host kubeconfig itself is
# always resolved from REAL_HOME (the password database). Every child runs with PATH=SYSTEM_PATH
# and a scratch HOME, so nothing in .bin or under the user's home steers it.
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "HOME" "$@"

# CALLER_HOME_DIR holds CALLER_HOME with all trailing slashes stripped when CALLER_HOME is a
# non-root absolute path, and is empty otherwise (so "/" and "//" never match any path).
CALLER_HOME_DIR=""
normalize_caller_home() {
  local dir="$CALLER_HOME"
  CALLER_HOME_DIR=""
  case "$dir" in
    /*) ;;
    *) return 0 ;;
  esac
  while [ "${dir%/}" != "$dir" ]; do
    dir="${dir%/}"
  done
  [ -n "$dir" ] || return 0
  CALLER_HOME_DIR="$dir"
}
normalize_caller_home

usage() {
  log "usage: host-kubeconfig.sh fingerprint PATH | record BASELINE_FILE | verify [--remove] [--real-only] BASELINE_FILE | print-real BASELINE_FILE | clean BASELINE_FILE"
  exit 2
}

sha256_stdin() {
  local sum
  if command -v sha256sum >/dev/null 2>&1; then
    sum="$(sha256sum | cut -d ' ' -f 1)" || die "failed to hash host kubeconfig"
  elif command -v shasum >/dev/null 2>&1; then
    sum="$(shasum -a 256 | cut -d ' ' -f 1)" || die "failed to hash host kubeconfig"
  else
    die "neither sha256sum nor shasum found on PATH"
  fi
  sum="$(_lower "$sum")" || die "failed to hash host kubeconfig"
  valid_sha256 "$sum" || die "unexpected sha256 output"
  printf '%s' "$sum"
}

valid_sha256() {
  local hex="${1-}"
  local re='^[0-9a-f]{64}$'
  [[ "$hex" =~ $re ]]
}

valid_fingerprint() {
  local fp="${1-}"
  local re='^((absent|dir|other|file:[0-9a-f]{64})|symlink:[0-9a-f]{64}:(absent|dir|other|file:[0-9a-f]{64}))$'
  [[ "$fp" =~ $re ]]
}

fingerprint_kind() {
  printf '%s' "${1%%:*}"
}

fingerprint_path() {
  local path="$1" target_hash target_state sum stat_out stat_err stat_rc
  local bsd_symlink_re='^[0-9]+[[:space:]]+[0-9]+[[:space:]]+l'
  if [ -L "$path" ]; then
    target_hash="$(readlink -n -- "$path" 2>/dev/null | sha256_stdin)" || die "cannot read host kubeconfig symlink"
    if [ -d "$path" ]; then
      target_state="dir"
    elif [ -f "$path" ] && [ ! -p "$path" ]; then
      [ -r "$path" ] || die "cannot read host kubeconfig"
      sum="$(sha256_stdin <"$path")" || die "failed to hash host kubeconfig"
      [ -n "$sum" ] || die "failed to hash host kubeconfig"
      target_state="file:$sum"
    elif [ -e "$path" ]; then
      target_state="other"
    else
      stat_rc=0
      stat_out="$(stat -L -- "$path" 2>&1)" || stat_rc=$?
      if [ "$stat_rc" -eq 0 ]; then
        # BSD stat -L falls back to lstat(2) on ENOENT, emitting a symlink mode, while ELOOP,
        # ENOTDIR, and EACCES exit non-zero. GNU stat -L exits non-zero for all of them.
        if [[ "$stat_out" =~ $bsd_symlink_re ]] && [ ! -e "$path" ]; then
          target_state="absent"
        else
          die "cannot stat host kubeconfig target"
        fi
      else
        case "$stat_out" in
          *": No such file or directory") target_state="absent" ;;
          *) die "cannot stat host kubeconfig target" ;;
        esac
      fi
    fi
    printf 'symlink:%s:%s' "$target_hash" "$target_state"
    return 0
  fi
  if [ ! -e "$path" ]; then
    stat_rc=0
    stat_err="$(stat -- "$path" 2>&1 >/dev/null)" || stat_rc=$?
    [ "$stat_rc" -ne 0 ] || die "cannot stat host kubeconfig"
    case "$stat_err" in
      *": No such file or directory") printf 'absent' ;;
      *) die "cannot stat host kubeconfig" ;;
    esac
  elif [ -d "$path" ]; then
    printf 'dir'
  elif [ -f "$path" ] && [ ! -p "$path" ]; then
    [ -r "$path" ] || die "cannot read host kubeconfig"
    sum="$(sha256_stdin <"$path")" || die "failed to hash host kubeconfig"
    [ -n "$sum" ] || die "failed to hash host kubeconfig"
    printf 'file:%s' "$sum"
  else
    printf 'other'
  fi
}

BASELINE_FILE=""

resolve_baseline_path() {
  local mode="$1" raw="$2" abs="" base="" rel="" kube_dir="$ROOT/.kube" nl=$'\n'
  BASELINE_FILE=""
  [ -n "$raw" ] || die "baseline path is required"
  case "$raw" in
    *"$nl"*) die "baseline path is invalid" ;;
  esac
  case "/$raw/" in
    */../*) die "baseline path must not contain '..'" ;;
  esac
  case "$raw" in
    /*) abs="$raw" ;;
    *) abs="$(pwd -P)/$raw" ;;
  esac
  case "$abs" in
    "$kube_dir"/*)
      base="$kube_dir"
      rel="${abs#"$kube_dir"/}"
      ;;
    *)
      if [ -n "$CALLER_HOME_DIR" ]; then
        case "$abs" in
          "$CALLER_HOME_DIR"/*)
            base="$CALLER_HOME_DIR"
            rel="${abs#"$CALLER_HOME_DIR"/}"
            while [ "${rel#/}" != "$rel" ]; do
              rel="${rel#/}"
            done
            ;;
        esac
      fi
      ;;
  esac
  [ -n "$base" ] && [ -n "$rel" ] || die "baseline path must be inside .kube/ or the caller's HOME"
  case "/$rel/" in
    */../* | */./* | *//*) die "baseline path is invalid" ;;
  esac
  [ ! -L "$base" ] || die "baseline directory must not be a symlink"
  if [ "$mode" = clean ] && [ ! -e "$base" ]; then
    return 0
  fi
  if [ "$base" = "$kube_dir" ] && [ "$mode" = record ]; then
    [ -d "$base" ] || mkdir -p -- "$base" || die "cannot create .kube directory"
  fi
  [ -d "$base" ] && [ ! -L "$base" ] || die "baseline directory is missing or not a directory"
  local cur="$base" part rest="$rel"
  while [ -n "$rest" ]; do
    case "$rest" in
      */*)
        part="${rest%%/*}"
        rest="${rest#*/}"
        cur="$cur/$part"
        [ ! -L "$cur" ] || die "baseline path must not traverse a symlink"
        if [ "$mode" = clean ] && [ ! -e "$cur" ]; then
          return 0
        fi
        if [ "$mode" = record ]; then
          [ -d "$cur" ] || mkdir -- "$cur" || die "cannot create baseline directory"
        fi
        [ -d "$cur" ] && [ ! -L "$cur" ] || die "baseline parent is not a directory"
        ;;
      *)
        cur="$cur/$rest"
        rest=""
        [ ! -L "$cur" ] || die "baseline file must not be a symlink"
        ;;
    esac
  done
  BASELINE_FILE="$cur"
}

BASELINE_REAL=""
BASELINE_CALLER_HOME=""
BASELINE_CALLER=""

parse_baseline_file() {
  local file="$1" line val byte_count non_nul_count
  local seen_real=0 seen_caller_home=0 seen_caller=0
  BASELINE_REAL=""
  BASELINE_CALLER_HOME=""
  BASELINE_CALLER=""
  [ ! -L "$file" ] && [ -f "$file" ] && [ ! -p "$file" ] || die "host kubeconfig baseline file is missing or not a regular file"
  [ -r "$file" ] || die "cannot read host kubeconfig baseline file"
  byte_count="$(wc -c <"$file" | tr -d '[:space:]')" || die "invalid host kubeconfig baseline file"
  [[ "$byte_count" =~ ^[0-9]+$ ]] && [ "$byte_count" -le 4096 ] || die "invalid host kubeconfig baseline file"
  non_nul_count="$(LC_ALL=C tr -d '\000' <"$file" | wc -c | tr -d '[:space:]')" || die "invalid host kubeconfig baseline file"
  [ "$byte_count" = "$non_nul_count" ] || die "invalid host kubeconfig baseline file"
  while IFS= read -r line || [ -n "$line" ]; do
    [ -n "$line" ] || continue
    case "$line" in
      real=*)
        [ "$seen_real" -eq 0 ] || die "invalid host kubeconfig baseline file"
        val="${line#real=}"
        valid_fingerprint "$val" || die "invalid host kubeconfig baseline digest"
        BASELINE_REAL="$val"
        seen_real=1
        ;;
      caller_home=*)
        [ "$seen_caller_home" -eq 0 ] || die "invalid host kubeconfig baseline file"
        val="${line#caller_home=}"
        valid_sha256 "$val" || die "invalid host kubeconfig baseline file"
        BASELINE_CALLER_HOME="$val"
        seen_caller_home=1
        ;;
      caller=*)
        [ "$seen_caller" -eq 0 ] || die "invalid host kubeconfig baseline file"
        val="${line#caller=}"
        valid_fingerprint "$val" || die "invalid host kubeconfig baseline digest"
        BASELINE_CALLER="$val"
        seen_caller=1
        ;;
      *)
        die "invalid host kubeconfig baseline file"
        ;;
    esac
  done <"$file"
  [ "$seen_real" -eq 1 ] || die "host kubeconfig baseline is missing real entry"
  if [ "$seen_caller_home" -ne "$seen_caller" ]; then
    die "invalid host kubeconfig baseline file"
  fi
}

compare_fingerprints() {
  local before="$1" after="$2"
  valid_fingerprint "$before" || die "invalid host kubeconfig baseline digest"
  valid_fingerprint "$after" || die "invalid host kubeconfig digest"
  if [ "$before" = "$after" ]; then
    return 0
  fi
  if [ "$before" = absent ]; then
    die "host kubeconfig changed: file was created"
  elif [ "$after" = absent ]; then
    die "host kubeconfig changed: file was removed"
  elif [ "$(fingerprint_kind "$before")" != "$(fingerprint_kind "$after")" ]; then
    die "host kubeconfig changed: entry type changed"
  else
    die "host kubeconfig changed: digest differs"
  fi
}

verify_file() {
  local file="$1" real_only="$2"
  local cur_real cur_caller_home cur_caller
  parse_baseline_file "$file"
  cur_real="$(fingerprint_path "$REAL_HOME/.kube/config")" || exit 1
  compare_fingerprints "$BASELINE_REAL" "$cur_real"
  if [ "$real_only" -eq 0 ] && [ -n "$BASELINE_CALLER" ] && [ -n "$CALLER_HOME_DIR" ]; then
    cur_caller_home="$(printf '%s' "$CALLER_HOME_DIR" | sha256_stdin)" || exit 1
    if [ "$cur_caller_home" = "$BASELINE_CALLER_HOME" ]; then
      cur_caller="$(fingerprint_path "$CALLER_HOME_DIR/.kube/config")" || exit 1
      compare_fingerprints "$BASELINE_CALLER" "$cur_caller"
    fi
  fi
}

cmd_fingerprint() {
  [ "$#" -eq 1 ] || usage
  local path="$1" fp
  [ -n "$path" ] || usage
  fp="$(fingerprint_path "$path")" || exit 1
  valid_fingerprint "$fp" || die "invalid host kubeconfig digest"
  printf '%s\n' "$fp"
}

cmd_record() {
  [ "$#" -eq 1 ] || usage
  local file
  resolve_baseline_path record "$1"
  file="$BASELINE_FILE"
  [ ! -L "$file" ] || die "baseline file must not be a symlink"
  if [ -e "$file" ]; then
    if ! (verify_file "$file" 0); then
      printf 'host-kubeconfig.sh: a previous incomplete run left %s; inspect ~/.kube/config, then run make down or remove that baseline file\n' "$1" >&2
      exit 1
    fi
  fi
  local real_fp caller_home_hash="" caller_fp="" tmp
  real_fp="$(fingerprint_path "$REAL_HOME/.kube/config")" || exit 1
  valid_fingerprint "$real_fp" || die "invalid host kubeconfig digest"
  if [ -n "$CALLER_HOME_DIR" ] && [ "$CALLER_HOME_DIR" != "$REAL_HOME" ]; then
    caller_home_hash="$(printf '%s' "$CALLER_HOME_DIR" | sha256_stdin)" || exit 1
    caller_fp="$(fingerprint_path "$CALLER_HOME_DIR/.kube/config")" || exit 1
    valid_fingerprint "$caller_fp" || die "invalid host kubeconfig digest"
  fi
  tmp="$(mktemp "$(dirname -- "$file")/.host-kubeconfig.XXXXXX")" || die "cannot create temporary baseline file"
  if [ -n "$caller_fp" ]; then
    printf 'real=%s\ncaller_home=%s\ncaller=%s\n' "$real_fp" "$caller_home_hash" "$caller_fp" >"$tmp" || {
      rm -f -- "$tmp"
      die "cannot write host kubeconfig baseline"
    }
  else
    printf 'real=%s\n' "$real_fp" >"$tmp" || {
      rm -f -- "$tmp"
      die "cannot write host kubeconfig baseline"
    }
  fi
  mv -f -- "$tmp" "$file" || {
    rm -f -- "$tmp"
    die "cannot install host kubeconfig baseline file"
  }
}

cmd_verify() {
  local remove=0 real_only=0
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --remove) remove=1 ;;
      --real-only) real_only=1 ;;
      --)
        shift
        break
        ;;
      -*) usage ;;
      *) break ;;
    esac
    shift
  done
  [ "$#" -eq 1 ] || usage
  local file
  resolve_baseline_path verify "$1"
  file="$BASELINE_FILE"
  verify_file "$file" "$real_only"
  if [ "$remove" -eq 1 ]; then
    rm -f -- "$file"
  fi
}

cmd_print_real() {
  [ "$#" -eq 1 ] || usage
  local file
  resolve_baseline_path verify "$1"
  file="$BASELINE_FILE"
  parse_baseline_file "$file"
  printf '%s\n' "$BASELINE_REAL"
}

cmd_clean() {
  [ "$#" -eq 1 ] || usage
  local file
  resolve_baseline_path clean "$1"
  file="$BASELINE_FILE"
  [ -n "$file" ] || return 0
  if [ ! -e "$file" ] && [ ! -L "$file" ]; then
    return 0
  fi
  [ ! -L "$file" ] && [ -f "$file" ] && [ ! -p "$file" ] || die "baseline path is not a regular file"
  if ! (verify_file "$file" 0); then
    printf 'host-kubeconfig.sh: warning: removing baseline after detected host kubeconfig drift\n' >&2
  fi
  rm -f -- "$file"
}

case "${1:-}" in
  fingerprint)
    shift
    cmd_fingerprint "$@"
    ;;
  record)
    shift
    cmd_record "$@"
    ;;
  verify)
    shift
    cmd_verify "$@"
    ;;
  print-real)
    shift
    cmd_print_real "$@"
    ;;
  clean)
    shift
    cmd_clean "$@"
    ;;
  *) usage ;;
esac
