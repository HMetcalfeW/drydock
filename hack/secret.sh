#!/bin/bash -p
# Usage: secret.sh set|check|delete NAME
# Keeps the secrets drydock uses in the OS keyring (the macOS Keychain, or the Linux Secret Service),
# service "drydock", account NAME. NAME is one of the names below. The profile and credential scripts read
# them from there (read_secret in lib.sh), never from the environment: a secret exported in your shell is
# ignored with a warning (CI, GITHUB_ACTIONS=true on Linux, is the one place the environment is used).
#   set NAME     asks for the value without echoing it and stores it (-U replaces an existing one)
#   check NAME   prints present or absent (exit 0 or 1), never the value
#   delete NAME  removes it
# The value never appears in an argument or in the environment of a process. macOS: security prompts
# for it itself (add-generic-password -w as the last argument). Linux: the value is read from /dev/tty and
# goes to secret-tool store on its standard input. Like the other scripts that handle a secret it re-executes
# itself under env -i (clean_env) and runs only from a commit (require_committed_tree).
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
      macos) keyring_run add-generic-password -U -s "$KEYRING_SERVICE" -a "$name" -w ;;
      *)
        [ -r /dev/tty ] || die "set needs a terminal to read the value from"
        read -rs -p "$name: " value </dev/tty
        echo >&2
        [ -n "$value" ] || die "empty value, nothing stored"
        printf '%s' "$value" | keyring_run store --label="$KEYRING_SERVICE-$name" service "$KEYRING_SERVICE" account "$name"
        unset value
        ;;
    esac
    log "stored $name in the keyring (service $KEYRING_SERVICE)"
    ;;
  check)
    if read_secret "$name" >/dev/null; then
      echo present
    else
      echo absent
      exit 1
    fi
    ;;
  delete)
    case "$(keyring_platform)" in
      macos) keyring_run delete-generic-password -s "$KEYRING_SERVICE" -a "$name" >/dev/null ;;
      *) keyring_run clear service "$KEYRING_SERVICE" account "$name" ;;
    esac
    log "removed $name from the keyring"
    ;;
  *) usage ;;
esac
