#!/bin/bash -p
# drydock: the launcher for every command that handles a secret or a credential. It lives outside the
# repository, at <home>/.config/drydock/bin/drydock (hack/install-launcher.sh copies it there, mode 500),
# so the code that checks the checkout is not part of the checkout it checks.
#
#   drydock up | profile [NAME] | task [--agent NAME] "TASK" | aws-plan | aws-plan-destroy | aws-up |
#   aws-down | bedrock-live | secret set|check|delete NAME | header | forward [--address A] [PORT]
#
# Before it runs anything from the repository, it checks all of this, and refuses (exit 1) when any of it
# fails. There is no skip and no override.
#   a. the signing key is pinned: <home>/.config/drydock/head-signer.asc;
#   b. HEAD is signed by a key in that file (gpg runs with a scratch GNUPGHOME holding only that file);
#   c. every file HEAD tracks, in the whole tree, is byte for byte what HEAD has, mode included (git runs
#      with no configuration: no system or global file, hooks, fsmonitor, attributes or replace objects, and
#      the git directory and the work tree named on the command line);
#   d. there is no file git does not track under hack/, profiles/, charts/, install/ or images/, and the
#      Makefile is tracked;
#   e. these bytes are the bytes of hack/launcher.sh at that HEAD. If they differ, review the change and
#      run hack/install-launcher.sh again.
# Then it runs one fixed command for the verb, from the repository root, with an environment of its own.
#
# It sources nothing from the repository (not lib.sh, not install/versions.env) and runs only system tools:
# /usr/bin/git, gpg from fixed directories, /usr/bin/make, /usr/bin/env and the basic utilities of
# /usr/bin:/bin. The configuration it reads is two files in <home>/.config/drydock, the pin and
# launcher.conf (REPO=<the absolute path of the checkout>), both mode 600, in directories that are the
# user's, are not links and cannot be written by the group or by others.
set -euo pipefail

# Fixed values (a test replaces these lines in its own copy).
SYSTEM_PATH="/usr/bin:/bin:/usr/sbin:/sbin"
DOCKER_DIRS="/usr/local/bin:/opt/homebrew/bin"
ENV_BIN="/usr/bin/env"
GIT_BIN="/usr/bin/git"
MAKE_BIN="/usr/bin/make"
GPG_DIRS="/opt/homebrew/bin /usr/local/bin /usr/bin /usr/local/MacGPG2/bin"

die() {
  echo "drydock: error: $*" >&2
  exit 1
}

usage() {
  cat >&2 <<'EOF'
usage: drydock VERB [ARGS]
  up                                      create the whole stack (make up)
  profile [mock|anthropic|bedrock]        install the chart with an inference profile
  task [--agent NAME] "TASK"              run one task on an agent
  aws-plan | aws-plan-destroy             save a plan for the Bedrock module
  aws-up | aws-down                       apply the saved plan (asks for its sha256 on the terminal)
  bedrock-live                            two small billed requests to Bedrock
  secret set|check|delete NAME            keep a secret in the OS keyring
  header                                  the bearer-token header helper for Codex
  forward [--address ADDRESS] [PORT]      forward the orchestrator MCP endpoint on loopback
EOF
  exit 2
}

# --- what the caller may pass on, by verb -------------------------------------------------------------------
verb="${1-}"
[ -n "$verb" ] || usage
pass=""
tool_path="$SYSTEM_PATH"
case "$verb" in
  up)
    pass="INFERENCE_PROFILE"
    tool_path="$SYSTEM_PATH:$DOCKER_DIRS"
    [ "$#" -eq 1 ] || usage
    ;;
  profile)
    pass="DRYDOCK_VALUES"
    [ "$#" -le 2 ] || usage
    ;;
  task)
    pass="KAGENT_TASK_TIMEOUT"
    [ "$#" -ge 2 ] || usage
    ;;
  aws-plan | aws-plan-destroy | aws-up | aws-down)
    pass="AWS_*"
    [ "$#" -eq 1 ] || usage
    ;;
  bedrock-live)
    pass="DRYDOCK_LIVE"
    [ "$#" -eq 1 ] || usage
    ;;
  secret)
    [ "$#" -eq 3 ] || usage
    case "$2" in set | check | delete) ;; *) usage ;; esac
    ;;
  header)
    [ "$#" -eq 1 ] || usage
    ;;
  forward) ;;
  *)
    echo "drydock: unknown verb '$verb'" >&2
    usage
    ;;
esac

# --- the environment: re-execute once under env -i ---------------------------------------------------------
set -f
if [ "${_DRYDOCK_LAUNCHER-}" != "$$" ]; then
  keep=("PATH=$SYSTEM_PATH" "LANG=C" "LC_ALL=C" "_DRYDOCK_LAUNCHER=$$")
  [ -z "${TERM+x}" ] || keep+=("TERM=$TERM")
  case "${TMPDIR-}" in /*) keep+=("TMPDIR=$TMPDIR") ;; esac
  for name in $pass; do
    case "$name" in
      *'*') for var in $(compgen -e "${name%\*}"); do keep+=("$var=${!var}"); done ;;
      *) [ -z "${!name+x}" ] || keep+=("$name=${!name}") ;;
    esac
  done
  exec "$ENV_BIN" -i "${keep[@]}" "$BASH" -p "$0" "$@"
fi
unset _DRYDOCK_LAUNCHER
# Nothing but the list above is in the environment, whatever marker the caller set: a launcher started by
# hand with a forged marker and extra variables is refused here.
allowed=" PATH LANG LC_ALL TERM TMPDIR PWD OLDPWD SHLVL _ $pass "
for var in $(compgen -e); do
  case "$allowed" in *" $var "*) continue ;; esac
  case "$pass" in *'AWS_*'*) case "$var" in AWS_*) continue ;; esac ;; esac
  die "the environment is not the clean one: $var is exported (internal error)"
done
PATH="$SYSTEM_PATH"
umask 077
ulimit -c 0 2>/dev/null || true
# What the caller passed on for the verb is held in shell variables that no child of the launcher
# (git, gpg) receives; the verb's own command gets it at the end.
passed=()
for name in $pass; do
  case "$name" in
    *'*') for var in $(compgen -e "${name%\*}"); do passed+=("$var=${!var}"); done ;;
    *) [ -z "${!name+x}" ] || passed+=("$name=${!name}") ;;
  esac
done
for name in $pass; do
  case "$name" in
    *'*') for var in $(compgen -e "${name%\*}"); do declare +x "$var"; done ;;
    *) [ -z "${!name+x}" ] || declare +x "$name" ;;
  esac
done
set +f

# --- where everything is: the password database, never $HOME ---------------------------------------------
REAL_HOME="$(unset HOME && printf '%s' ~)"
case "$REAL_HOME" in /*) ;; *) die "no home directory in the password database" ;; esac
BASE="$REAL_HOME/.config/drydock"
SELF="$BASE/bin/drydock"
PIN="$BASE/head-signer.asc"
CONF="$BASE/launcher.conf"

# path_problem PATH: prints what is wrong with it and succeeds, or fails when it is fine: a path of this
# user that is not a link and that the group and others cannot write.
path_problem() {
  local mode uid rest
  if [ -L "$1" ]; then
    printf 'is a symbolic link'
    return 0
  fi
  read -r mode _ uid rest < <(ls -ldn -- "$1") || {
    printf 'cannot be listed'
    return 0
  }
  if [ "$uid" != "$UID" ]; then
    printf 'is not owned by you'
    return 0
  fi
  if [ "${mode:5:1}" = w ] || [ "${mode:8:1}" = w ]; then
    printf 'is writable by its group or by others'
    return 0
  fi
  return 1
}

# exact_mode PATH MODE: the first ten characters of ls -l are MODE (the eleventh may be @ or +).
exact_mode() {
  local mode rest
  read -r mode rest < <(ls -ldn -- "$1") || return 1
  [ "${mode:0:10}" = "$2" ]
}

check_path() {
  local p="$1" what="$2" problem
  if problem="$(path_problem "$p")"; then
    die "$what $p $problem; it must be yours, not a link, and not writable by the group or by others"
  fi
}

for d in "$REAL_HOME" "$REAL_HOME/.config" "$BASE" "$BASE/bin"; do
  [ -d "$d" ] || die "$d does not exist; run hack/install-launcher.sh from a checkout you have reviewed"
  check_path "$d" "the directory"
done
[ -f "$SELF" ] || die "$SELF is not a regular file"
check_path "$SELF" "the launcher"
exact_mode "$SELF" "-r-x------" || die "$SELF must have mode 500"
[ "$0" -ef "$SELF" ] || die "run the installed launcher, $SELF"

# --- launcher.conf and the pin ------------------------------------------------------------------------------
[ -f "$CONF" ] || die "$CONF is missing; run hack/install-launcher.sh"
check_path "$CONF" "the file"
exact_mode "$CONF" "-rw-------" || die "$CONF must have mode 600"
conf_text="$(<"$CONF")"
if [[ "$conf_text" =~ ^REPO=(/[^[:cntrl:]]+)$ ]]; then
  REPO="${BASH_REMATCH[1]}"
else
  die "$CONF must hold one line, REPO=<the absolute path of the checkout>"
fi
[ -d "$REPO" ] || die "$REPO (REPO in $CONF) is not a directory"
[ "$(cd -P -- "$REPO" && pwd -P)" = "$REPO" ] || die "$REPO (REPO in $CONF) is not a physical path (it has a link or a . or .. in it)"

[ -e "$PIN" ] || [ -L "$PIN" ] || die "no signing key is pinned ($PIN is missing); run hack/install-launcher.sh <gpg fingerprint>"
check_path "$PIN" "the pinned signing key"
[ -f "$PIN" ] || die "$PIN is not a regular file"
exact_mode "$PIN" "-rw-------" || die "$PIN must have mode 600"

GITDIR=""
if [ -L "$REPO/.git" ]; then
  die "$REPO/.git is a symbolic link"
elif [ -d "$REPO/.git" ]; then
  GITDIR="$REPO/.git"
elif [ -f "$REPO/.git" ]; then
  git_line="$(<"$REPO/.git")"
  [[ "$git_line" =~ ^gitdir:\ (/[^[:cntrl:]]+)$ ]] || die "$REPO/.git is not a gitdir: line"
  GITDIR="${BASH_REMATCH[1]}"
  [ -d "$GITDIR" ] || die "$GITDIR (named by $REPO/.git) is not a directory"
else
  die "$REPO is not a git work tree"
fi

# owned_by_user_or_root PATH: the file, following links, belongs to this user or to root.
owned_by_user_or_root() {
  local mode uid rest
  read -r mode _ uid rest < <(ls -ldnL -- "$1") || return 1
  [ "$uid" = 0 ] || [ "$uid" = "$UID" ]
}

gpg=""
for d in $GPG_DIRS; do
  if [ -f "$d/gpg" ] && [ -x "$d/gpg" ] && owned_by_user_or_root "$d/gpg"; then
    gpg="$d/gpg"
    break
  fi
done
[ -n "$gpg" ] || die "gpg not found in $GPG_DIRS; it is needed to check the signature of HEAD"

# --- a scratch directory for git's home and gpg's -----------------------------------------------------------
tmp="/tmp"
if [ -n "${TMPDIR+x}" ]; then
  tmp="$TMPDIR"
  case "$tmp" in /*) ;; *) die "TMPDIR is not an absolute path" ;; esac
  [ -d "$tmp" ] && [ -O "$tmp" ] || die "TMPDIR $tmp is not a directory you own"
  up="$tmp"
  while :; do
    [ ! "$up" -ef "$REPO" ] || die "TMPDIR $tmp is inside the repository"
    case "$up" in "" | / | .) break ;; esac
    up="${up%/*}"
  done
fi
SCRATCH="$(umask 077 && mktemp -d "$tmp/drydock-launcher.XXXXXX")" || die "cannot make a directory in $tmp"
cleanup() {
  case "$SCRATCH" in */drydock-launcher.??????) rm -rf -- "$SCRATCH" ;; esac
  case "${GNUPGHOME-}" in /tmp/drydock-gpg.??????) rm -rf -- "$GNUPGHOME" ;; esac
}
trap cleanup EXIT

# git with no configuration of its own: nothing from the system or the user's home, and the repository's
# own file cannot turn on a hook, a filter, a monitor or an attributes file.
export HOME="$SCRATCH" GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_TERMINAL_PROMPT=0 xcrun_nocache=1
# gpg's own home gets a short path: a long one (a macOS TMPDIR is about 50 characters) makes it fail to
# reach its agent socket ("File name too long") and exit with an error even for a good signature.
GNUPGHOME="$(umask 077 && mktemp -d /tmp/drydock-gpg.XXXXXX)" || die "cannot make a directory in /tmp"
export GNUPGHOME
g() {
  "$GIT_BIN" --no-replace-objects --git-dir="$GITDIR" --work-tree="$REPO" \
    -c core.attributesFile=/dev/null -c core.excludesFile=/dev/null -c core.hooksPath=/dev/null \
    -c core.fsmonitor=false -c core.untrackedCache=false "$@"
}
cd "$REPO"
g rev-parse --verify --quiet 'HEAD^{commit}' >/dev/null 2>&1 || die "$REPO has no commit HEAD"

# --- b. HEAD is signed by the pinned key ----------------------------------------------------------------------
"$gpg" --batch --no-tty --quiet --no-autostart --import "$PIN" >/dev/null 2>&1 || die "gpg cannot import the pinned key $PIN"
status="$(g -c gpg.format=openpgp -c "gpg.openpgp.program=$gpg" verify-commit --raw HEAD 2>&1)" ||
  die "HEAD is not signed by the key pinned in $PIN: nothing runs from a commit you did not sign"
case "$status" in *"[GNUPG:] VALIDSIG "*) ;; *) die "HEAD has no valid signature by the key pinned in $PIN" ;; esac
case "$status" in *"[GNUPG:] EXPKEYSIG "* | *"[GNUPG:] REVKEYSIG "* | *"[GNUPG:] EXPSIG "* | *"[GNUPG:] BADSIG "* | *"[GNUPG:] ERRSIG "*)
  die "the signature of HEAD is by an expired or revoked key, or is bad ($PIN)"
  ;;
esac

# --- e. this launcher is the one at HEAD -----------------------------------------------------------------------
want="$(g rev-parse --verify --quiet 'HEAD:hack/launcher.sh')" || die "HEAD has no hack/launcher.sh"
have="$(g hash-object --no-filters -- "$SELF")" || die "cannot hash $SELF"
[ "$want" = "$have" ] || die "$SELF is not hack/launcher.sh at HEAD. Review the change to the launcher, then run hack/install-launcher.sh again"

# --- c. every tracked file is what HEAD has ---------------------------------------------------------------------
g ls-tree -r -z HEAD >"$SCRATCH/tree" || die "git cannot list the tree of HEAD"
paths=()
oids=()
bad=""
have_makefile=""
while IFS= read -r -d '' entry; do
  meta="${entry%%$'\t'*}"
  path="${entry#*$'\t'}"
  read -r mode _ oid <<<"$meta"
  case "$mode" in 100644 | 100755) ;; *) die "$path is not a regular file in HEAD (mode $mode); refusing" ;; esac
  case "$path" in *$'\n'*) die "a path with a newline in HEAD; refusing" ;; esac
  [ "$path" != Makefile ] || have_makefile=1
  if [ ! -f "$REPO/$path" ] || [ -L "$REPO/$path" ]; then
    bad="$bad$path (missing or not a regular file)"$'\n'
    continue
  fi
  if { [ "$mode" = 100755 ] && [ ! -x "$REPO/$path" ]; } || { [ "$mode" = 100644 ] && [ -x "$REPO/$path" ]; }; then
    bad="$bad$path (differs from HEAD: mode)"$'\n'
    continue
  fi
  paths+=("$path")
  oids+=("$oid")
done <"$SCRATCH/tree"
[ -n "$have_makefile" ] || die "the Makefile is not tracked in HEAD; refusing"
got=()
while IFS= read -r line; do got+=("$line"); done < <(printf '%s\n' "${paths[@]}" | g hash-object --no-filters --stdin-paths)
[ "${#got[@]}" -eq "${#paths[@]}" ] || die "git could not hash the tracked files; refusing"
for i in "${!paths[@]}"; do
  [ "${got[$i]}" = "${oids[$i]}" ] || bad="$bad${paths[$i]} (differs from HEAD)"$'\n'
done
[ -z "$bad" ] || die "files that HEAD tracks differ from HEAD; refusing:"$'\n'"$bad"

# --- d. nothing untracked where scripts, charts and pins are read from ----------------------------------------
g ls-files --others -z -- hack profiles charts install images >"$SCRATCH/untracked"
if [ -s "$SCRATCH/untracked" ]; then
  list=""
  while IFS= read -r -d '' file; do list="$list$file"$'\n'; done <"$SCRATCH/untracked"
  die "files git does not track (ignored or not) are in the tree; refusing:"$'\n'"$list"
fi

# --- the verb ---------------------------------------------------------------------------------------------------
cleanup
trap - EXIT
run=("$ENV_BIN" -i "PATH=$tool_path" "HOME=$REAL_HOME" "LANG=C" "LC_ALL=C" "xcrun_nocache=1")
[ -z "${TERM+x}" ] || run+=("TERM=$TERM")
[ -z "${TMPDIR+x}" ] || run+=("TMPDIR=$TMPDIR")
run+=(${passed[@]+"${passed[@]}"})
shift
case "$verb" in
  up) exec "${run[@]}" "$MAKE_BIN" -C "$REPO" "MAKE=$MAKE_BIN" up ;;
  profile) exec "${run[@]}" "$REPO/hack/profile.sh" "$@" ;;
  task) exec "${run[@]}" "$REPO/hack/task.sh" "$@" ;;
  aws-plan) exec "${run[@]}" "$REPO/hack/aws.sh" plan ;;
  aws-plan-destroy) exec "${run[@]}" "$REPO/hack/aws.sh" plan-destroy ;;
  aws-up) exec "${run[@]}" "$REPO/hack/aws.sh" up ;;
  aws-down) exec "${run[@]}" "$REPO/hack/aws.sh" down ;;
  bedrock-live) exec "${run[@]}" "$REPO/hack/bedrock-live.sh" ;;
  secret) exec "${run[@]}" "$REPO/hack/secret.sh" "$@" ;;
  header) exec "${run[@]}" "$REPO/hack/orchestrator.sh" header ;;
  forward) exec "${run[@]}" "$REPO/hack/orchestrator.sh" forward "$@" ;;
esac
die "no command for the verb $verb (internal error)"
