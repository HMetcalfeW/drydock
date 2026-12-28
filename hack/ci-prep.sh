#!/usr/bin/env bash
# Prepares a GitHub Actions Linux runner for the e2e job: prints its resources, frees disk when it is
# short and lets gVisor create user namespaces. Refuses to run unless CI=true, so it cannot touch a laptop.
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

[ "${CI:-}" = "true" ] || die "refusing to run outside CI (CI=true is not set)"
[ "$(uname -s)" = "Linux" ] || die "ci-prep supports Linux runners only"

# With this many GB free on / there is nothing to clean up: GitHub documents 14 GB for the runner, and the
# stack needs a fraction of 40 (it pulls about 570 MB of images and kind keeps a second copy).
readonly ENOUGH_FREE_GB=40

df -h /
nproc
free -m

# Removing the preinstalled SDKs takes a while, so it happens only when the disk is short, or when df's
# answer cannot be read.
free_kb="$(df -Pk / | awk 'NR == 2 { print $4 }')" || free_kb=""
if [[ "$free_kb" =~ ^[0-9]+$ ]] && [ "$free_kb" -ge $((ENOUGH_FREE_GB * 1024 * 1024)) ]; then
  log "/ has at least $ENOUGH_FREE_GB GB free; keeping the preinstalled SDKs"
else
  sudo rm -rf /usr/share/dotnet /opt/ghc /usr/local/lib/android /opt/hostedtoolcache/CodeQL
  df -h /
fi

# Same step as kagent's own CI, so gVisor can create user namespaces.
sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0 || true
