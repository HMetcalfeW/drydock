#!/usr/bin/env bash
# Fails unless each image built on a kagent image is based on the one kagent KAGENT_VERSION ships:
# images/claude-subscription and images/build-agent on the Claude harness image, and images/snapshot-store
# on the golang-adk image of the kagent harness, the one a golden actor clones with, so both ends run one
# git. For the store's image it checks that its stage named kagent is that image and that the stage that ships
# is FROM scratch; check-snapshot-image.sh checks that git, its libraries, os-release and the package records
# in the image are that stage's. The references come from the published chart (config.harnessImages in the
# controller ConfigMap), so this needs network access to ghcr.io but no cluster.
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

CHART=oci://ghcr.io/kagent-dev/kagent/helm/kagent

require_cmd helm "run hack/tools.sh"
# The chart is read by the digest install/oci-digests.txt records, like the one make install pulls.
digest="$(oci_digest "${CHART#oci://}:$KAGENT_VERSION")"
# From /, because helm takes a folder in the working directory with the chart's name before the registry.
rendered="$(cd / && helm template kagent "$CHART@$digest" --show-only templates/controller-configmap.yaml)" ||
  die "helm template of kagent $KAGENT_VERSION failed"

# shipped HARNESS REPOSITORY: sets want to harnessImages.HARNESS, a digest of
# ghcr.io/kagent-dev/kagent/REPOSITORY.
want=""
shipped() {
  local re="ghcr\\.io/kagent-dev/kagent/$2@sha256:[a-f0-9]{64}"
  want="$(printf '%s\n' "$rendered" | sed -n -E "s#^[[:space:]]+$1:[[:space:]]+($re)[[:space:]]*\$#\\1#p" | head -n 1)"
  [ -n "$want" ] || die "kagent $KAGENT_VERSION's controller config has no harnessImages.$1"
}

# check_base IMAGE HARNESS REPOSITORY: the last FROM of images/IMAGE/Dockerfile, the stage that ships, is
# harnessImages.HARNESS.
check_base() {
  local rel="images/$1/Dockerfile" re="ghcr\\.io/kagent-dev/kagent/$3@sha256:[a-f0-9]{64}" have
  [ -f "$ROOT/$rel" ] || die "$rel is missing"
  have="$(sed -n -E '/^FROM[[:space:]]/p' "$ROOT/$rel" | tail -n 1 | sed -n -E "s#^FROM[[:space:]]+($re)[[:space:]]*\$#\\1#p")"
  [ -n "$have" ] || die "$rel has no 'FROM <kagent $3>@sha256:<digest>' line as its last stage"
  shipped "$2" "$3"
  [ "$have" = "$want" ] || die "$rel is based on $have, but kagent $KAGENT_VERSION ships $want"
  log "$1 base image matches kagent $KAGENT_VERSION"
}

# check_copied_base IMAGE HARNESS REPOSITORY: the one stage of images/IMAGE/Dockerfile named kagent is
# harnessImages.HARNESS and the stage that ships is FROM scratch.
check_copied_base() {
  local rel="images/$1/Dockerfile" re="ghcr\\.io/kagent-dev/kagent/$3@sha256:[a-f0-9]{64}" froms named have
  [ -f "$ROOT/$rel" ] || die "$rel is missing"
  # Every FROM, however it is written, so that no later or second stage is missed.
  froms="$(sed -n -E '/^[[:space:]]*[Ff][Rr][Oo][Mm][[:space:]]/p' "$ROOT/$rel")"
  [[ "$(tail -n 1 <<<"$froms")" =~ ^FROM[[:space:]]+scratch[[:space:]]*$ ]] ||
    die "$rel does not end in a 'FROM scratch' stage, so the image can hold more than it copies"
  named="$(sed -n -E '/[[:space:]][Aa][Ss][[:space:]]+[Kk][Aa][Gg][Ee][Nn][Tt][[:space:]]*$/p' <<<"$froms")"
  have="$(sed -n -E "s#^FROM[[:space:]]+($re)[[:space:]]+AS[[:space:]]+kagent[[:space:]]*\$#\\1#p" <<<"$named")"
  { [ -n "$have" ] && [ "$named" = "${named%%$'\n'*}" ]; } ||
    die "$rel has no single 'FROM <kagent $3>@sha256:<digest> AS kagent' stage"
  shipped "$2" "$3"
  [ "$have" = "$want" ] || die "the kagent stage of $rel is $have, but kagent $KAGENT_VERSION ships $want"
  log "$1 base image matches kagent $KAGENT_VERSION"
}

check_base claude-subscription claude claude-harness
check_copied_base snapshot-store kagent golang-adk
check_base build-agent claude claude-harness
