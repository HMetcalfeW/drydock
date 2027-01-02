#!/usr/bin/env bash
# Fails when a pin of install/versions.env that PINS below lists is behind the latest stable release of its
# upstream project. Run by the scheduled nightly (make check-latest-pins), never by a pull request or a push:
# the answer changes when upstream releases, not when a commit does. Anyone can run it by hand.
#
# The latest stable release is the highest tag of the form vX.Y.Z that `git ls-remote --tags` lists for the
# project's public repository, compared number by number. That needs no GitHub token and uses no API, so
# there is no rate limit and this script holds no credential. A prerelease (v1.1.0-rc.1) and a tag of any
# other shape (conformance/v1.7.0, monthly-2025.01) are not a release. A pin marked `minor` is compared with the
# highest such tag of its own major.minor, so a newer minor does not make it behind. Git runs under `env -i`, so the only
# thing it takes from the caller's environment is PATH (which lib.sh starts with .bin, as in every script
# here: git is found there first). It reads no user or system configuration, starts outside every repository
# (so no .git/config of the working directory applies) and runs under a watchdog. The pins are read from
# install/versions.env itself, never from the caller's environment.
#
# Exit status:
#   0  every pin is at or ahead of the latest stable release
#   1  a pin is behind
#   2  a pin could not be checked (the remote did not answer in time, listed no stable release it can be
#      compared with, or the pin is missing from versions.env or is not a release version) and none is behind;
#      this is never reported as up to date
#   3  the script could not start: a bad DRYDOCK_PIN_FETCH_TIMEOUT, a versions.env line lib.sh refuses, a
#      line of PINS with a third column that is not `minor`, or no temporary directory
# SIGINT or SIGTERM ends it with 130 or 143 after killing the fetch in progress.
# STARTED turns on once the checks begin; until then any failing exit, including lib.sh's own, becomes 3.
STARTED=0
# The process group of the fetch in progress, empty when none is running (see fetch_tags).
FETCH_PID=""
# The directory the EXIT trap removes. Empty until mktemp makes it, so that one the caller exports is never removed.
SCRATCH=""
# on_signal NUMBER: the fetch has its own process group, so a signal sent to this script does not reach it; kill
# the group (already gone is fine), then exit with the usual status for the signal. The EXIT trap still runs.
on_signal() {
  STARTED=1
  if [ -n "$FETCH_PID" ]; then
    kill -TERM -- "-$FETCH_PID" 2>/dev/null || true
  fi
  exit "$((128 + $1))"
}
trap 'on_signal 2' INT
trap 'on_signal 15' TERM
trap 'rc=$?; if [ "$STARTED" -eq 0 ] && [ "$rc" -ne 0 ]; then rc=3; fi; [ -z "$SCRATCH" ] || rm -rf "$SCRATCH" || true; exit "$rc"' EXIT
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

# One pin per line: its name in install/versions.env, the GitHub repository whose releases it follows and,
# optionally, `minor`: compare only with the releases of the pin's own major.minor.
PINS="KAGENT_VERSION kagent-dev/kagent
SUBSTRATE_VERSION kagent-dev/substrate
AGENTGATEWAY_VERSION agentgateway/agentgateway
GATEWAY_API_VERSION kubernetes-sigs/gateway-api
HELM_VERSION helm/helm
KIND_VERSION kubernetes-sigs/kind
OPENTOFU_VERSION opentofu/opentofu
METRICS_SERVER_VERSION kubernetes-sigs/metrics-server
GRYPE_VERSION anchore/grype
KUBECTL_VERSION kubernetes/kubernetes minor"

# X.Y.Z with no leading zeros and at most nine digits a field, so bash arithmetic never overflows.
SEMVER_RE='^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$'

# Seconds a remote has to answer before it counts as unreachable. libcurl alone would wait about five minutes
# for a connect, a pin at a time. DRYDOCK_PIN_FETCH_TIMEOUT changes it (the tests do).
FETCH_TIMEOUT="${DRYDOCK_PIN_FETCH_TIMEOUT:-60}"
[[ "$FETCH_TIMEOUT" =~ ^[1-9][0-9]{0,3}$ ]] || die "DRYDOCK_PIN_FETCH_TIMEOUT must be a whole number of seconds from 1 to 9999"

SCRATCH="$(mktemp -d "${TMPDIR:-/tmp}/check-latest-pins.XXXXXX")" || die "could not create a temporary directory"

# fetch_tags OWNER/REPO: leaves the repository's tags, as `git ls-remote --tags --refs` prints them, in
# $SCRATCH/out, and fails when git fails or does not finish within FETCH_TIMEOUT seconds. Git's environment is built from nothing but PATH (the
# caller's, .bin first), so nothing else of the caller's (GIT_ASKPASS, GIT_SSH_COMMAND, a token, a proxy)
# reaches it; it starts in / with
# GIT_CEILING_DIRECTORIES set, so the .git/config of the repository this runs in (a url.<base>.insteadOf, an
# http.extraHeader) cannot steer it; stdin is closed so it cannot read the caller's loop input. Job control
# gives the fetch its own process group, which the watchdog kills whole, so a git-remote-https helper stuck
# in a connect goes with git. Its output goes to files in any case, so a process that outlived the kill could
# not hold this script's pipes open. The watchdog is a polling loop rather than a sleep that has to be killed
# afterwards, and ends by itself within a second of git ending. It is called directly, not in a command
# substitution, so that the shell waiting here is the one the signal traps run in. The watchdog signals the
# process group only, never a bare PID: a PID that was reused must not be hit.
fetch_tags() {
  local out="$SCRATCH/out" err="$SCRATCH/err" pid waited=0 rc=0
  : >"$out"
  : >"$err"
  set -m
  (
    cd /
    exec /usr/bin/env -i PATH="$PATH" LANG=C LC_ALL=C HOME=/dev/null \
      GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GIT_TERMINAL_PROMPT=0 GIT_CEILING_DIRECTORIES=/ \
      git -c http.lowSpeedLimit=1000 -c http.lowSpeedTime=30 \
      ls-remote --tags --refs "https://github.com/$1"
  ) </dev/null >"$out" 2>"$err" &
  pid=$!
  FETCH_PID="$pid"
  set +m
  (
    while [ "$waited" -lt "$FETCH_TIMEOUT" ] && kill -0 "$pid" 2>/dev/null; do
      sleep 1
      waited=$((waited + 1))
    done
    if [ "$waited" -ge "$FETCH_TIMEOUT" ]; then
      kill -TERM -- "-$pid" 2>/dev/null || true
    fi
  ) </dev/null >/dev/null 2>&1 &
  wait "$pid" || rc=$?
  FETCH_PID=""
  if [ "$rc" -ne 0 ]; then
    [ ! -s "$err" ] || head -n 3 "$err" >&2
    return "$rc"
  fi
}

# pin_from_file NAME: the value install/versions.env gives NAME (the last line wins, as in lib.sh), or fails
# when the file has no such key. The caller's environment is never consulted: lib.sh exports the file's values
# over it, but a key the file lacks would otherwise fall back to whatever the caller exported.
pin_from_file() {
  local line value found=1
  while IFS= read -r line || [ -n "$line" ]; do
    case "$line" in "$1="*) value="${line#"$1"=}" found=0 ;; esac
  done <"$ROOT/install/versions.env"
  [ "$found" -eq 0 ] || return 1
  printf '%s\n' "$value"
}

# latest_stable [X.Y]: reads ls-remote output and prints the highest vX.Y.Z tag without its v, or nothing.
# With X.Y, only the tags of that major.minor count.
latest_stable() {
  local stable
  stable="$(sed -n -E 's#^[^[:space:]]+[[:space:]]+refs/tags/v([0-9]+\.[0-9]+\.[0-9]+)$#\1#p' | grep -E "$SEMVER_RE" || true)"
  if [ -n "${1:-}" ]; then
    stable="$(printf '%s\n' "$stable" | sed -n "/^${1%.*}\\.${1#*.}\\./p")"
  fi
  [ -n "$stable" ] || return 0
  printf '%s\n' "$stable" | sort -t. -k1,1n -k2,2n -k3,3n | tail -n 1
}

# version_lt A B: succeeds when A is an older version than B. Both are X.Y.Z (SEMVER_RE).
version_lt() {
  local a b i
  IFS=. read -r -a a <<<"$1"
  IFS=. read -r -a b <<<"$2"
  for i in 0 1 2; do
    if [ "$((10#${a[i]}))" -lt "$((10#${b[i]}))" ]; then
      return 0
    fi
    if [ "$((10#${a[i]}))" -gt "$((10#${b[i]}))" ]; then
      return 1
    fi
  done
  return 1
}

# A PINS line that asks for anything else is a mistake in this script, found before the first lookup.
while read -r name repo scope; do
  [ -z "$scope" ] || [ "$scope" = minor ] || die "PINS gives $name the third column '$scope'; only 'minor' is known"
done <<<"$PINS"

behind=0
unchecked=0
total=0
STARTED=1

while read -r name repo scope; do
  [ -n "$name" ] || continue
  total=$((total + 1))

  if ! pinned="$(pin_from_file "$name")"; then
    log "could not check $name: install/versions.env does not define it"
    unchecked=$((unchecked + 1))
    continue
  fi
  if [[ ! "$pinned" =~ $SEMVER_RE ]]; then
    log "could not check $name: install/versions.env has '$pinned', which is not a release version X.Y.Z"
    unchecked=$((unchecked + 1))
    continue
  fi

  if ! fetch_tags "$repo"; then
    log "could not check $name: git ls-remote of https://github.com/$repo failed or took over ${FETCH_TIMEOUT}s; this says nothing about whether $pinned is current"
    unchecked=$((unchecked + 1))
    continue
  fi

  # For a `minor` pin, series is its major.minor, within names it in a message and shape is the tag looked for.
  series="" within="" shape="vX.Y.Z"
  if [ "$scope" = minor ]; then
    series="${pinned%.*}" within=" in ${pinned%.*}" shape="v${pinned%.*}.Z"
  fi

  tags="$(cat "$SCRATCH/out")"
  latest="$(printf '%s\n' "$tags" | latest_stable "$series")"
  if [ -z "$latest" ]; then
    log "could not check $name: https://github.com/$repo lists no stable release tag $shape"
    unchecked=$((unchecked + 1))
    continue
  fi

  if version_lt "$pinned" "$latest"; then
    log "behind: $name is $pinned, the latest stable release of $repo$within is $latest: https://github.com/$repo/releases/tag/v$latest"
    behind=$((behind + 1))
  elif [ "$pinned" = "$latest" ]; then
    log "$name $pinned is the latest stable release of $repo$within"
  else
    log "$name $pinned is ahead of the latest stable release $latest of $repo$within"
  fi
done <<<"$PINS"

if [ "$behind" -gt 0 ]; then
  log "$behind of $total pins are behind the latest stable upstream release; bump them as AGENTS.md describes under Versions"
  [ "$unchecked" -eq 0 ] || log "$unchecked of $total pins could not be checked"
  exit 1
fi
if [ "$unchecked" -gt 0 ]; then
  log "$unchecked of $total pins could not be checked; none was found behind, but that is not a statement that they are current"
  exit 2
fi
log "all $total pins are at or ahead of the latest stable upstream release"
