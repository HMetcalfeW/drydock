#!/bin/bash -p
# Usage: secret.sh set|check|delete NAME
# Keeps the secrets drydock uses in the OS keyring (the macOS Keychain, or the Linux Secret Service),
# service "drydock", account NAME. NAME is one of the names below. The profile and credential scripts read
# them from there (read_secret in lib.sh), never from the environment: a secret exported in your shell is
# ignored with a warning (CI, GITHUB_ACTIONS=true on Linux, is the one place the environment is used).
#   set NAME     asks for the value without echoing it and stores it, replacing an existing one
#   check NAME   prints present or absent (exit 0 or 1), never the value, and never makes the keychain ask
#   delete NAME  removes it
# The value never appears in an argument or in the environment of a process. It is read from /dev/tty.
# macOS: it goes, hex-encoded, to `security -i` on its standard input as add-generic-password -T "" -X <hex>
# <login keychain file> (security's own prompt, -w as the last argument, cannot be combined with a keychain
# file operand). -T "" leaves the item with no trusted application, so every read of it shows a keychain
# prompt, and the user must click Allow, not Always Allow (Always Allow would trust /usr/bin/security, and
# then any process of this user reads the key silently). An existing item is deleted first: replacing one
# in place keeps its old trust list. Linux: it goes to secret-tool store on its standard input. Every macOS
# call names the login keychain file (use_login_keychain checks it), never the search list. Like the other
# scripts that handle a secret it re-executes itself under env -i (clean_env) and runs only from a commit
# (require_committed_tree).
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "" "$@"
require_committed_tree

usage() {
  echo "usage: secret.sh set|check|delete NAME   (NAME: ANTHROPIC_API_KEY, AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, AWS_SESSION_TOKEN)" >&2
  exit 2
}

[ "$#" -eq 2 ] || usage
action="$1"
name="$2"
case "$name" in
  ANTHROPIC_API_KEY | AWS_ACCESS_KEY_ID | AWS_SECRET_ACCESS_KEY | AWS_SESSION_TOKEN) ;;
  *) usage ;;
esac

[ "$(keyring_platform)" != macos ] || use_login_keychain

# hex_of STRING: the bytes of STRING as lower case hex, with builtins only (the value is in no argument).
hex_of() {
  local LC_ALL=C s="$1" i out="" byte
  for ((i = 0; i < ${#s}; i++)); do
    printf -v byte '%02x' "'${s:i:1}"
    out="$out$byte"
  done
  printf '%s' "$out"
}

# keyring_run ARGS...: the platform's keyring tool with the user's real HOME and nothing else.
keyring_run() {
  local bus
  case "$(keyring_platform)" in
    macos) /usr/bin/env -i HOME="$REAL_HOME" "$SECURITY_BIN" "$@" ;;
    linux)
      bus="$RUN_USER_DIR/$UID/bus"
      { [ -S "$bus" ] && [ -O "$bus" ]; } || die "no Secret Service session bus at $bus (is a keyring daemon running for this login?)"
      /usr/bin/env -i HOME="$REAL_HOME" DBUS_SESSION_BUS_ADDRESS="unix:path=$bus" "$SECRET_TOOL_BIN" "$@"
      ;;
    *) die "no supported keyring on this platform (macOS Keychain and Linux Secret Service only)" ;;
  esac
}

case "$action" in
  set)
    case "$(keyring_platform)" in
      macos)
        [ -r "$TTY_DEV" ] || die "set needs a terminal to read the value from"
        read -rs -p "$name: " value <"$TTY_DEV"
        echo >&2
        [ -n "$value" ] || die "empty value, nothing stored"
        keyring_run delete-generic-password -s "$KEYRING_SERVICE" -a "$name" "$KEYCHAIN" >/dev/null 2>&1 || true
        printf 'add-generic-password -s %s -a %s -T "" -X %s "%s"\n' "$KEYRING_SERVICE" "$name" "$(hex_of "$value")" "$KEYCHAIN" |
          keyring_run -i >/dev/null || die "security could not store $name"
        unset value
        # security -i reports some failures only on its output, so look the item up (the attributes, not
        # the value: that would make the keychain ask).
        keyring_run find-generic-password -s "$KEYRING_SERVICE" -a "$name" "$KEYCHAIN" >/dev/null 2>&1 || die "security did not store $name in $KEYCHAIN"
        ;;
      *)
        [ -r "$TTY_DEV" ] || die "set needs a terminal to read the value from"
        read -rs -p "$name: " value <"$TTY_DEV"
        echo >&2
        [ -n "$value" ] || die "empty value, nothing stored"
        printf '%s' "$value" | keyring_run store --label="$KEYRING_SERVICE-$name" service "$KEYRING_SERVICE" account "$name"
        unset value
        ;;
    esac
    log "stored $name in the keyring (service $KEYRING_SERVICE)"
    ;;
  check)
    if secret_present "$name"; then
      echo present
    else
      echo absent
      exit 1
    fi
    ;;
  delete)
    case "$(keyring_platform)" in
      macos) keyring_run delete-generic-password -s "$KEYRING_SERVICE" -a "$name" "$KEYCHAIN" >/dev/null ;;
      *) keyring_run clear service "$KEYRING_SERVICE" account "$name" ;;
    esac
    log "removed $name from the keyring"
    ;;
  *) usage ;;
esac
