#!/bin/bash -p
# Scans a container image for known vulnerabilities with Grype, for linux/amd64 and linux/arm64. For drydock's own
# images it fails on a Critical or High finding, with a fix or without one, unless
# install/accepted-vulnerabilities.json accepts it for that image by name. For the upstream images of the platform
# it fails on a Critical finding by the same rule and only counts the High ones.
#
# Usage: hack/image-scan.sh IMAGE REF    scan REF; the acceptances that count are those of IMAGE
#        hack/image-scan.sh --published  scan every image of install/published-images.txt
#        hack/image-scan.sh --built      build the snapshot store as this checkout has it and scan that
#        hack/image-scan.sh --platform   scan every upstream image that the platform runs (renders four charts)
#
# --built needs Docker: it runs hack/check-snapshot-image.sh, then builds the store's image for both platforms from
# tracked files, saves each to a file in the scratch directory for Grype and removes the tags it made. Grype reads
# no image from a registry, but a cold build pulls the base images. The acceptances that count are those of
# snapshot-store. --published tells what the released images hold, this mode whether a release would hold it too.
# An image that fails the check is not scanned: Grype finds no Alpine package in one with no package record, so a
# flaw in git would go unreported.
#
# IMAGE is a name such as snapshot-store. REF is that image pinned by digest on localhost:5000 (read over HTTP) or
# ghcr.io. The only variable of the caller it keeps is GITHUB_STEP_SUMMARY (see clean_env in lib.sh), so Grype
# sees no Docker login and no setting of its own from the shell. The vulnerability database (over 4 GB) is
# downloaded once a run into a scratch directory under TMPDIR, which needs 8 GB free.
#
# The platform images are the image lines (not the chart lines) of install/oci-digests.txt, the images that
# install/versions.env pins for agentgateway, metrics-server, the registry and PostgreSQL, and the images that the
# charts of the install pin by digest, each by digest and listed once. The charts are those hack/install-kagent.sh
# installs and checks: kagent, substrate, substrate-atelet and substrate-podcert. Today kagent pins its harness
# images (claude-harness, codex-harness and golang-adk) and substrate its own agentgateway build, RustFS and the
# AWS CLI. helm renders each chart by the digest that install/oci-digests.txt records, with the values of
# install/kagent-export/values/<chart>.yaml. A line that holds @sha256: must be "key: repository[:tag]@sha256:<64
# lowercase hex>", with one pair of quotes or none around the reference, and that image is added whatever the key
# is. An image, workerImage or guestImage line without a digest must name a kagent or Substrate image of that
# record at its tag; an empty workerImage or guestImage is skipped. Any other line without a digest that holds
# ghcr.io/kagent-dev/ must be "key: reference" in the same way, whatever the key, with a reference of that record at
# its tag. An image of another registry named only by tag under another key is not recognised. The images that only
# build or create something (the kind node, BuildKit, the SBOM scanner, the Go builder) are not among them.
# --platform prints a table with one line per image and platform that counts the Critical and High findings, and
# appends the same table to the file GITHUB_STEP_SUMMARY names when that is set. Once every image is scanned, it
# names on stderr each Critical finding that is not accepted for its image, and fails for it. A High finding fails
# nothing.
#
# An accepted entry has exactly the keys id, image, expires (a date at most 90 days ahead; it holds through that
# day, UTC) and reason (10 to 200 characters). image is the name of an image of drydock's (such as mock-llm) or,
# for a platform image, its repository with the registry and without a tag or a digest (such as
# docker.io/library/postgres, as the table prints it). Only the second holds a /, so neither is read as the other,
# and a run says which entries of its own kind match no finding. An expired entry fails every scan, of either kind.
#
# Exit status: 0 passed; 1 a scan that did not complete, too little room or an unverified tool, an unaccepted
# finding (with --platform a Critical one), an expired acceptance or a published list with no image, with --built a
# failed image check, a failed build or a source file that git does not track, and with --platform a chart that
# could not be rendered or a GITHUB_STEP_SUMMARY that cannot be written; 2 a usage error, or a reference, a name or
# a file that breaks the rules above
# (with --platform, a list that is malformed or has no image, a missing values file or record of a chart, a chart
# line that breaks the rules above, a chart that renders no image, or a kagent or substrate chart that pins none by
# digest).
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "GITHUB_STEP_SUMMARY" "$@"

ACCEPTED=install/accepted-vulnerabilities.json
PUBLISHED=install/published-images.txt
DIGESTS=install/oci-digests.txt
NEEDED_KIB=$((8 * 1024 * 1024))

usage() {
  printf 'usage: image-scan.sh IMAGE REF | image-scan.sh --published | image-scan.sh --built | image-scan.sh --platform\n' >&2
  exit 2
}

# refuse MESSAGE: something the caller or a file got wrong.
refuse() {
  log "error: $*"
  exit 2
}

mode=one
case "$#:${1-}" in
  1:--published) mode=published ;;
  1:--built) mode=built ;;
  1:--platform) mode=platform ;;
  2:--*) usage ;;
  2:*) ;;
  *) usage ;;
esac

# add_pin KEY NAME REPOSITORY: adds REPOSITORY at the digest of KEY of versions.env, whose value is a digest
# alone or, with NAME, NAME:tag@digest.
add_pin() {
  local key="$1" name="$2" value re='^(sha256:[a-f0-9]{64})$'
  value="${!key:-}"
  [ -z "$name" ] || re="^$name:[A-Za-z0-9._-]+@(sha256:[a-f0-9]{64})\$"
  [[ "$value" =~ $re ]] ||
    refuse "install/versions.env: $key is not ${name:+$name:<tag>@}sha256:<64 lowercase hex>"
  add_ref "$3@${BASH_REMATCH[1]}"
}

# add_ref REF: adds REF to the platform list, unless it is there already.
add_ref() {
  local have
  for have in ${refs[@]+"${refs[@]}"}; do
    [ "$have" != "$1" ] || return 0
  done
  refs+=("$1")
}

# add_chart NAME: adds the images that the chart NAME of the install pins by digest, read from the chart as helm
# renders it. An image it names by tag must be one that install/oci-digests.txt records at that tag, added already.
add_chart() {
  local name="$1" path=kagent-dev/substrate version="${SUBSTRATE_VERSION:-}"
  [ "$name" != kagent ] || path=kagent-dev/kagent version="${KAGENT_VERSION:-}"
  local chart="ghcr.io/$path/helm/$name" values="install/kagent-export/values/$name.yaml"
  local key_re='^[[:space:]]*(-[[:space:]]+)?([A-Za-z0-9_.-]+):([[:space:]]+(.*[^[:space:]])?)?[[:space:]]*$'
  local quoted_re="^(\"(.*)\"|'(.*)')\$"
  local pinned_re='^([a-z0-9][a-z0-9.-]*(/[a-z0-9][a-z0-9._-]*)*)(:[A-Za-z0-9._-]+)?@(sha256:[a-f0-9]{64})$'
  local tagged_re='^ghcr\.io/kagent-dev/(kagent|substrate)/[a-z0-9._-]+:[A-Za-z0-9._-]+$'
  local bad="has an image that is not key: repository[:tag]@sha256:<64 lowercase hex>"
  local helm digest line key value repository n=0 named=0 pinned=0
  [ -f "$ROOT/$values" ] || refuse "$values is missing"
  digest="$(oci_digest "$chart:$version")" || exit 2
  helm="$(trusted_tool helm)"
  # From /, because helm takes a folder in the working directory with the chart's name before the registry.
  # To a file, not a pipe: the status of a failed helm is seen, so what it printed is never taken for the list.
  (cd / && "$helm" template "$name" "oci://$chart@$digest" -f "$ROOT/$values") >"$SCRATCH_HOME/$name.yaml" ||
    die "helm template of the $name chart failed"
  while IFS= read -r line || [ -n "$line" ]; do
    n=$((n + 1))
    key="" value=""
    if [[ "$line" =~ $key_re ]]; then
      key="${BASH_REMATCH[2]}" value="${BASH_REMATCH[4]}"
      if [[ "$value" =~ $quoted_re ]]; then
        value="${BASH_REMATCH[2]}${BASH_REMATCH[3]}"
      fi
    fi
    if [[ "$line" == *@sha256:* ]]; then
      [[ "$value" =~ $pinned_re ]] || refuse "$chart: line $n $bad: ${line//[^ -~]/?}"
      repository="${BASH_REMATCH[1]}"
      # A name with no registry host is on docker.io.
      case "$repository" in
        */*) case "${repository%%/*}" in *.* | localhost) ;; *) repository="docker.io/$repository" ;; esac ;;
        *) repository="docker.io/library/$repository" ;;
      esac
      add_ref "$repository@${BASH_REMATCH[4]}"
      named=1 pinned=1
      continue
    fi
    # A line that names a kagent-dev image is read whatever its key is, and when it has no key at all.
    if [[ "$line" != *ghcr.io/kagent-dev/* ]]; then
      case "$key" in image | workerImage | guestImage) ;; *) continue ;; esac
      # A chart leaves a worker or guest image empty when it has none.
      [ -n "$value" ] || [ "$key" = image ] || continue
    fi
    [[ "$value" != *@* ]] || refuse "$chart: line $n $bad: ${line//[^ -~]/?}"
    if ! [[ "$value" =~ $tagged_re ]] || ! (oci_digest "$value") >/dev/null 2>&1; then
      refuse "$chart: line $n has an image without a digest that $DIGESTS does not record as key: repository:tag: ${line//[^ -~]/?}"
    fi
    named=1
  done <"$SCRATCH_HOME/$name.yaml"
  [ "$named" = 1 ] || refuse "$chart renders no image: the chart is not what this script reads"
  case "$name" in
    kagent | substrate) [ "$pinned" = 1 ] || refuse "$chart pins no image by digest: the chart is not what this script reads" ;;
  esac
}

images=()
refs=()
blank_re='^[[:space:]]*(#.*)?$'
if [ "$mode" = platform ]; then
  line_re='^([a-z0-9][a-z0-9.-]*(/[a-z0-9][a-z0-9._-]*)+):[A-Za-z0-9._-]+ (sha256:[a-f0-9]{64})$'
  image_re='^ghcr\.io/kagent-dev/(kagent|substrate)/[a-z0-9][a-z0-9._-]*$'
  [ -f "$ROOT/$DIGESTS" ] || refuse "$DIGESTS is missing"
  n=0
  while IFS= read -r line || [ -n "$line" ]; do
    n=$((n + 1))
    [[ "$line" =~ $blank_re ]] && continue
    [[ "$line" =~ $line_re ]] || refuse "$DIGESTS: line $n is not registry/path:tag sha256:<64 lowercase hex>"
    repository="${BASH_REMATCH[1]}" digest="${BASH_REMATCH[3]}"
    case "$repository" in */helm/* | */charts/*) continue ;; esac
    [[ "$repository" =~ $image_re ]] || refuse "$DIGESTS: line $n is not a kagent or Substrate image on ghcr.io"
    add_ref "$repository@$digest"
  done <"$ROOT/$DIGESTS"
  # The pins below are never an empty list, so a record with no image is refused by itself.
  [ "${#refs[@]}" -gt 0 ] || refuse "$DIGESTS lists no image"
  add_pin AGENTGATEWAY_CONTROLLER_DIGEST "" cr.agentgateway.dev/controller
  add_pin AGENTGATEWAY_PROXY_DIGEST "" cr.agentgateway.dev/agentgateway
  add_pin METRICS_SERVER_IMAGE_DIGEST "" registry.k8s.io/metrics-server/metrics-server
  add_pin REGISTRY_IMAGE registry docker.io/library/registry
  add_pin POSTGRES_IMAGE postgres docker.io/library/postgres
  # Last, because they need the network: a list or a pin that breaks a rule is refused without it.
  for chart in kagent substrate substrate-atelet substrate-podcert; do
    add_chart "$chart"
  done
elif [ "$mode" = one ]; then
  image_re='^[a-z][a-z0-9-]{1,40}$'
  ref_re='^(localhost:5000|ghcr\.io)/[a-z0-9][a-z0-9._/-]*@sha256:[a-f0-9]{64}$'
  [[ "$1" =~ $image_re ]] || refuse "$1 is not an image name (a to z, 0 to 9 and -, 2 to 41 characters)"
  [[ "$2" =~ $ref_re ]] || refuse "$2 is not an image pinned by digest on localhost:5000 or ghcr.io"
  images=("$1")
  refs=("$2")
elif [ "$mode" = built ]; then
  images=(snapshot-store)
  refs=("snapshot-store as this checkout builds it")
else
  line_re='^ghcr\.io/hmetcalfew/drydock/[a-z][a-z0-9-]{1,40}@sha256:[a-f0-9]{64}$'
  [ -f "$ROOT/$PUBLISHED" ] || refuse "$PUBLISHED is missing"
  n=0
  while IFS= read -r line || [ -n "$line" ]; do
    n=$((n + 1))
    [[ "$line" =~ $blank_re ]] && continue
    [[ "$line" =~ $line_re ]] || refuse "$PUBLISHED: line $n is not a ghcr.io/hmetcalfew/drydock image pinned by digest"
    name="${line%@*}"
    images+=("${name##*/}")
    refs+=("$line")
  done <"$ROOT/$PUBLISHED"
fi

jq="$(trusted_tool jq)"

# use_grype: the verified Grype, its empty configuration and the room that its database needs.
use_grype() {
  local free
  grype="$(trusted_tool grype)"
  mkdir "$SCRATCH_HOME/tmp"
  # Grype reads .grype.yaml of the current directory, and an ignore rule there hides findings. Every call names this
  # empty file instead (it takes no /dev/null: the name must end in .yaml).
  : >"$SCRATCH_HOME/grype.yaml"
  free="$(df -Pk "$SCRATCH_HOME" | awk 'NR == 2 { print $4 }')"
  [[ "$free" =~ ^[0-9]+$ ]] || die "cannot read the free space under $SCRATCH_HOME"
  [ "$free" -ge "$NEEDED_KIB" ] ||
    die "less than 8 GB free under ${TMPDIR:-/tmp}: the vulnerability database alone takes over 4 GB (set TMPDIR to a directory on a larger disk)"
}

# findings SOURCE PLATFORM INSECURE IDS: scans one platform of SOURCE and prints one line per finding, tagged below,
# accepted (its id is in the JSON list IDS) or found. It fails when Grype gave no report that can be read.
findings() {
  GRYPE_DB_CACHE_DIR="$SCRATCH_HOME/grype-db" GRYPE_CHECK_FOR_APP_UPDATE=false \
    GRYPE_REGISTRY_INSECURE_USE_HTTP="$3" TMPDIR="$SCRATCH_HOME/tmp" \
    "$grype" -c "$SCRATCH_HOME/grype.yaml" "$1" --platform "$2" -o json >"$SCRATCH_HOME/report.json" ||
    return 1
  # shellcheck disable=SC2016 # a jq program
  "$jq" -r -s --argjson ids "$4" '
    def shown: tostring | gsub("[^ -~]"; "?");
    if length == 1 and (.[0] | type) == "object" and (.[0].matches | type) == "array"
      and all(.[0].matches[]; (.vulnerability.id | type) == "string"
        and (.vulnerability.id | test("\\A[!-~]+\\z"))
        and (.vulnerability.severity | IN("Critical", "High", "Medium", "Low", "Negligible", "Unknown")))
    then
      [.[0].matches[]
        | .vulnerability as $v
        | "\($v.id | shown) \($v.severity | shown) \(.artifact.name // "?" | shown) \(.artifact.version // "?" | shown) fix:\($v.fix.state // "unknown" | shown)" as $line
        | if $v.severity != "Critical" and $v.severity != "High" then "below \($line)"
          elif ($ids | index($v.id)) then "accepted \($line)"
          else "found \($line)"
          end]
      | unique[]
    else error("not a report with a list of matches, each with an id without spaces and a severity that Grype defines")
    end
  ' "$SCRATCH_HOME/report.json"
}

# The tags that build_snapshot_store makes.
built=()
remove_built() {
  [ "${#built[@]}" -eq 0 ] || docker image rm "${built[@]}" >/dev/null 2>&1 || true
  remove_private_dirs
}

# build_snapshot_store: builds the store's image for both platforms from the checkout and saves each to
# $SCRATCH_HOME/built-ARCH.tar.
build_snapshot_store() {
  local arch tag
  check_snapshot_files
  use_docker_path
  require_cmd docker "install Docker"
  use_docker_host
  use_docker_buildx
  # Grype finds no Alpine package in an image with no package record, so a flaw in git would go unreported. The check
  # refuses such an image, and what is scanned here is built from the same Dockerfile and context.
  "$ROOT/hack/check-snapshot-image.sh" ||
    die "the snapshot store image failed hack/check-snapshot-image.sh (error above), so a scan would prove nothing about such an image"
  trap remove_built EXIT
  for arch in amd64 arm64; do
    tag="drydock/snapshot-store:scan-$$-$arch"
    built+=("$tag")
    docker build --provenance=false --sbom=false --platform "linux/$arch" \
      -f "$ROOT/images/snapshot-store/Dockerfile" -t "$tag" "$ROOT" >/dev/null ||
      die "docker build of the snapshot store for linux/$arch failed; fix the error above"
    docker save -o "$SCRATCH_HOME/built-$arch.tar" "$tag" ||
      die "docker save of the linux/$arch snapshot store image failed; fix the error above"
  done
}

# row TEXT: one line of the platform table, printed and appended to the job summary when there is one.
row() {
  printf '%s\n' "$1"
  [ -z "${GITHUB_STEP_SUMMARY:-}" ] || printf '%s\n' "$1" >>"$GITHUB_STEP_SUMMARY"
}

# The accepted file is checked whole before anything is scanned, and with nothing to scan too. Each line of the
# answer is an exit status and a problem.
[ -f "$ROOT/$ACCEPTED" ] || refuse "$ACCEPTED is missing"
# shellcheck disable=SC2016 # a jq program
problems="$("$jq" -r -s '
  def shown: tostring | gsub("[^ -~]"; "?");
  def isdate: type == "string" and test("\\A[0-9]{4}-[0-9]{2}-[0-9]{2}\\z")
    and . == (. as $s | try (strptime("%Y-%m-%d") | mktime | strftime("%Y-%m-%d")) catch "");
  if length != 1 or (.[0] | type) != "object" or (.[0] | keys) != ["accepted"] or (.[0].accepted | type) != "array"
  then "2 not one object whose only key is the list accepted"
  else
    (now / 86400 | floor) as $today
    | .[0].accepted
    | (to_entries[]
        | .value as $e
        | (if ($e | type) == "object" and ($e.id | type) == "string" and ($e.image | type) == "string"
           then "\($e.id | shown) for \($e.image | shown)" else "entry \(.key + 1)" end) as $who
        | if ($e | type) != "object" or ($e | keys) != ["expires", "id", "image", "reason"]
          then "2 \($who): the keys are not exactly expires, id, image and reason"
          elif ($e.id | type) != "string"
            or ($e.id | test("\\A(CVE-[0-9]{4}-[0-9]{4,}|GO-[0-9]{4}-[0-9]{4,}|GHSA(-[a-z0-9]{4}){3})\\z") | not)
          then "2 \($who): the id is not a CVE, GO or GHSA id"
          elif ($e.image | type) != "string"
            or ($e.image | test("\\A([a-z][a-z0-9-]{1,40}|[a-z0-9-]+([.][a-z0-9-]+)+(/[a-z0-9][a-z0-9._-]*)+)\\z") | not)
          then "2 \($who): the image is not an image name, or the repository of a platform image without tag or digest"
          elif ($e.reason | type) != "string" or ($e.reason | length < 10 or length > 200)
          then "2 \($who): the reason is not 10 to 200 characters"
          elif ($e.expires | isdate | not)
          then "2 \($who): expires is not a date"
          else
            ($e.expires | strptime("%Y-%m-%d") | mktime / 86400 | floor) as $last
            | if $last - $today > 90 then "2 \($who): expires is more than 90 days ahead"
              elif $last < $today
              then "1 the acceptance of \($who) expired on \($e.expires); remove it or renew it in a pull request"
              else empty
              end
          end),
      ([.[] | objects | [.id, .image]] | group_by(.)[] | select(length > 1)
        | "2 \(.[0][0] | shown) for \(.[0][1] | shown): listed more than once")
  end
' "$ROOT/$ACCEPTED")" || refuse "$ACCEPTED: cannot be read as JSON"
status=0
while IFS= read -r line; do
  [ -n "$line" ] || continue
  log "error: $ACCEPTED: ${line#? }"
  [ "$status" = 2 ] || status="${line%% *}"
done <<<"$problems"
[ "$status" = 0 ] || exit "$status"

# accepted_ids IMAGE: the JSON list of the ids that the accepted file holds for IMAGE.
accepted_ids() {
  # shellcheck disable=SC2016 # a jq program
  "$jq" -c --arg image "$1" '[.accepted[] | select(.image == $image) | .id]' "$ROOT/$ACCEPTED"
}

# note_unmatched IMAGE PLATFORM: a note for each entry of IMAGE (empty: of every image) that is a platform image
# (PLATFORM yes) or one of drydock's (no) and whose id is not in the matched file for that image.
note_unmatched() {
  local entries id image
  # shellcheck disable=SC2016 # a jq program
  entries="$("$jq" -r --arg image "$1" --arg platform "$2" '.accepted[]
    | select(($image == "" or .image == $image) and (.image | contains("/")) == ($platform == "yes"))
    | "\(.id) \(.image)"' "$ROOT/$ACCEPTED")"
  while IFS=' ' read -r id image; do
    [ -n "$id" ] || continue
    grep -qxF -- "$id $image" "$SCRATCH_HOME/matched" ||
      log "note: $ACCEPTED: $id for $image matches no Critical or High finding"
  done <<<"$entries"
}

if [ "$mode" = platform ]; then
  use_grype
  : >"$SCRATCH_HOME/matched"
  row '| Platform image | Platform | Critical | High |'
  row '|---|---|---|---|'
  incomplete=0
  unaccepted=""
  for ref in "${refs[@]}"; do
    image="${ref%@*}"
    ids="$(accepted_ids "$image")"
    for platform in linux/amd64 linux/arm64; do
      if ! lines="$(findings "registry:$ref" "$platform" false "$ids")"; then
        log "error: the scan of $ref ($platform) did not complete"
        row "| $ref | $platform | not scanned | not scanned |"
        incomplete=1
        continue
      fi
      critical=0 high=0
      while read -r tag id severity rest; do
        [ "$tag" != accepted ] || printf '%s %s\n' "$id" "$image" >>"$SCRATCH_HOME/matched"
        case "$severity" in
          Critical)
            critical=$((critical + 1))
            [ "$tag" != found ] ||
              unaccepted="$unaccepted$ref ($platform): unaccepted Critical finding: $id $rest"$'\n'
            ;;
          High) high=$((high + 1)) ;;
        esac
      done <<<"$lines"
      row "| $ref | $platform | $critical | $high |"
    done
  done
  while IFS= read -r line; do
    [ -z "$line" ] || log "error: $line"
  done <<<"$unaccepted"
  # Only a run whose scans all completed can tell that an entry matched nothing.
  if [ "$incomplete" = 0 ]; then
    note_unmatched "" yes
  fi
  [ "$incomplete" = 0 ] && [ -z "$unaccepted" ] || exit 1
  exit 0
fi

[ "${#refs[@]}" -gt 0 ] || die "$PUBLISHED lists no image"

use_grype
[ "$mode" != built ] || build_snapshot_store
: >"$SCRATCH_HOME/matched"

failed=0
incomplete=0

# scan IMAGE REF: scans both platforms of REF and sets failed, and incomplete when Grype gave no report. It is
# never called in a condition, so set -e stays on inside it.
scan() {
  local image="$1" ref="$2" platform from ids lines tag text found n insecure=false complete=1 clean=1
  ids="$(accepted_ids "$image")"
  case "$ref" in localhost:5000/*) insecure=true ;; esac
  : >"$SCRATCH_HOME/below"
  : >"$SCRATCH_HOME/accepted"
  for platform in linux/amd64 linux/arm64; do
    from="registry:$ref"
    # Grype reads a saved image as the platform that the file holds, whatever --platform says.
    [ "$mode" != built ] || from="docker-archive:$SCRATCH_HOME/built-${platform#linux/}.tar"
    if ! lines="$(findings "$from" "$platform" "$insecure" "$ids")"; then
      log "error: the scan of $ref ($platform) did not complete"
      complete=0 incomplete=1 failed=1
      continue
    fi
    found=""
    n=0
    while IFS=' ' read -r tag text; do
      case "$tag" in
        below) printf '%s\n' "$text" >>"$SCRATCH_HOME/below" ;;
        accepted)
          printf '%s\n' "$text" >>"$SCRATCH_HOME/accepted"
          printf '%s %s\n' "${text%% *}" "$image" >>"$SCRATCH_HOME/matched"
          ;;
        found)
          found="$found$text"$'\n'
          n=$((n + 1))
          ;;
      esac
    done <<<"$lines"
    if [ "$n" -gt 0 ]; then
      log "error: $ref ($platform) has $n Critical or High findings that are not accepted:"
      printf '%s' "$found" >&2
      clean=0 failed=1
    fi
  done
  [ "$complete" = 1 ] && [ "$clean" = 1 ] || return 0
  printf 'scan passed: %s (%s findings below High, %s accepted)\n' "$ref" \
    "$(sort -u "$SCRATCH_HOME/below" | awk 'END { print NR }')" \
    "$(sort -u "$SCRATCH_HOME/accepted" | awk 'END { print NR }')"
}

i=0
while [ "$i" -lt "${#refs[@]}" ]; do
  scan "${images[$i]}" "${refs[$i]}"
  i=$((i + 1))
done

# An entry that matched nothing is one to remove. Only a run whose scans all completed can tell, and a run of one
# image says nothing about the entries of the others. --built cannot tell: a published image may need the entry.
if [ "$incomplete" = 0 ] && [ "$mode" != built ]; then
  only=""
  [ "$mode" = published ] || only="${images[0]}"
  note_unmatched "$only" no
fi
[ "$failed" = 0 ] || exit 1
