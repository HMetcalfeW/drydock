#!/bin/bash -p
# Applies what drydock needs on the cluster infra/aws/eks makes (make eks-setup): the default StorageClass of
# install/eks/storageclass.yaml, an encrypted gp3 volume from the EBS CSI driver. DRYDOCK_PLATFORM=existing or
# disposable only: a kind cluster brings its own. See docs/eks.md.
#
# It applies the file of the checked-out commit and nothing else: a manifest git does not track, or one that was
# changed, is refused. A claim that names no class gets the default one, so where another class is the default
# already the script names it and applies nothing.
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM DRYDOCK_KUBECONFIG DRYDOCK_DISPOSABLE_TRUST_FILE DRYDOCK_DISPOSABLE_TRUST_SHA256" "$@"

MANIFEST="install/eks/storageclass.yaml"

if [ "$#" -ne 0 ]; then
  log "usage: eks-setup.sh"
  exit 2
fi
case "${DRYDOCK_PLATFORM:-kind}" in
  existing | disposable) ;;
  *)
    log "error: eks-setup is for DRYDOCK_PLATFORM=existing or disposable"
    exit 2
    ;;
esac

refuse() {
  log "error: $*"
  exit 2
}

# git for reading the repository: no attributes file, hooks or filesystem monitor from configuration.
git_plain() {
  git -c core.attributesFile=/dev/null -c core.hooksPath=/dev/null -c core.fsmonitor=false -C "$ROOT" --work-tree="$ROOT" "$@"
}

[ -f "$ROOT/$MANIFEST" ] && [ ! -L "$ROOT/$MANIFEST" ] || refuse "$MANIFEST is missing or not a plain file"
command -v git >/dev/null 2>&1 || die "git not found; it is needed to check that $MANIFEST is the committed one"
committed="$(git_plain rev-parse --verify --quiet "HEAD:$MANIFEST")" ||
  refuse "$MANIFEST is not in the checked-out commit; commit it first"
# --no-filters: the bytes kubectl would read, not what a line-ending rule would make of them.
present="$(git_plain hash-object --no-filters "$ROOT/$MANIFEST")" || die "git cannot hash $MANIFEST"
[ "$present" = "$committed" ] || refuse "$MANIFEST differs from the checked-out commit; commit the change or restore the file"

KUBECTL="$(trusted_tool kubectl)"
JQ="$(trusted_tool jq)"
use_cluster_kubeconfig

classes="$("$KUBECTL" get storageclass -o json --request-timeout=10s)" || die "cannot list the StorageClasses"
# "ok" first, so that an empty answer is not read as a list with no class in it.
answer="$(printf '%s' "$classes" | "$JQ" -r '
  def is_default: (.metadata.annotations // {})
    | .["storageclass.kubernetes.io/is-default-class"] == "true"
      or .["storageclass.beta.kubernetes.io/is-default-class"] == "true";
  if (.items | type) == "array"
  then "ok " + ([.items[] | select(.metadata.name != "drydock-gp3" and is_default) | .metadata.name] | join(", "))
  else error("not a list") end')" || die "cannot read the list of StorageClasses"
case "$answer" in
  "ok "*) ;;
  *) die "cannot read the list of StorageClasses" ;;
esac
others="${answer#ok }"
[ -z "$others" ] ||
  die "StorageClass $others is already the default; nothing was applied. Remove the default mark from it (kubectl annotate storageclass NAME storageclass.kubernetes.io/is-default-class=false --overwrite) and rerun"

"$KUBECTL" apply --server-side -f "$ROOT/$MANIFEST" || die "cannot apply $MANIFEST"
