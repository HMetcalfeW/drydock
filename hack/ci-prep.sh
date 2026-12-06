#!/usr/bin/env bash
# Prepares a GitHub Actions Linux runner for the e2e job: prints its resources, frees disk and lets
# gVisor create user namespaces. Refuses to run unless CI=true, so it cannot touch a laptop.
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

[ "${CI:-}" = "true" ] || die "refusing to run outside CI (CI=true is not set)"
[ "$(uname -s)" = "Linux" ] || die "ci-prep supports Linux runners only"

df -h /
nproc
free -m

# The runner guarantees only 14 GB of disk; the stack pulls about 570 MB of images and kind keeps a
# second copy.
sudo rm -rf /usr/share/dotnet /opt/ghc /usr/local/lib/android /opt/hostedtoolcache/CodeQL
df -h /

# Same step as kagent's own CI, so gVisor can create user namespaces.
sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0 || true
