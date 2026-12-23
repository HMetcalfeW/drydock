#!/usr/bin/env bash
# Fails unless the base image of images/claude-subscription is the Claude harness image that kagent
# KAGENT_VERSION ships. The reference comes from the published chart (config.harnessImages.claude in
# the controller ConfigMap), so this needs network access to ghcr.io but no cluster.
# shellcheck disable=SC1091
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

DOCKERFILE="$ROOT/images/claude-subscription/Dockerfile"
CHART=oci://ghcr.io/kagent-dev/kagent/helm/kagent
REF_RE='ghcr\.io/kagent-dev/kagent/claude-harness@sha256:[a-f0-9]{64}'

require_cmd helm "run hack/tools.sh"
[ -f "$DOCKERFILE" ] || die "images/claude-subscription/Dockerfile is missing"

have="$(sed -n -E "s#^FROM[[:space:]]+($REF_RE)[[:space:]]*\$#\\1#p" "$DOCKERFILE")"
[ -n "$have" ] || die "images/claude-subscription/Dockerfile has no 'FROM <kagent claude-harness>@sha256:<digest>' line"

# The chart is read by the digest install/oci-digests.txt records, like the one make install pulls.
digest="$(oci_digest "${CHART#oci://}:$KAGENT_VERSION")"
rendered="$(helm template kagent "$CHART@$digest" --version "$KAGENT_VERSION" --show-only templates/controller-configmap.yaml)" ||
  die "helm template of kagent $KAGENT_VERSION failed"
want="$(printf '%s\n' "$rendered" | sed -n -E "s#^[[:space:]]+claude:[[:space:]]+($REF_RE)[[:space:]]*\$#\\1#p" | head -n 1)"
[ -n "$want" ] || die "kagent $KAGENT_VERSION's controller config has no harnessImages.claude"

[ "$have" = "$want" ] ||
  die "images/claude-subscription/Dockerfile is based on $have, but kagent $KAGENT_VERSION ships $want"
log "claude-subscription base image matches kagent $KAGENT_VERSION"
