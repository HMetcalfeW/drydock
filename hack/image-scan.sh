#!/bin/bash -p
# Scans a container image for known vulnerabilities with Grype, for linux/amd64 and linux/arm64. For drydock's own
# images it fails on a Critical or High finding, with a fix or without one, unless
# install/accepted-vulnerabilities.json accepts it for that image by name. For the upstream images of the platform
# it only reports.
#
# Usage: hack/image-scan.sh IMAGE REF    scan REF; the acceptances that count are those of IMAGE
#        hack/image-scan.sh --published  scan every image of install/published-images.txt
#        hack/image-scan.sh --platform   report on every upstream image that the platform runs (renders one chart)
#
# IMAGE is a name such as snapshot-store. REF is that image pinned by digest on localhost:5000 (read over HTTP) or
# ghcr.io. The only variable of the caller it keeps is GITHUB_STEP_SUMMARY (see clean_env in lib.sh), so Grype
# sees no Docker login and no setting of its own from the shell. The vulnerability database (over 4 GB) is
# downloaded once a run into a scratch directory under TMPDIR, which needs 8 GB free.
#
# The platform images are the image lines (not the chart lines) of install/oci-digests.txt, two of kagent's harness
# images, the images that install/versions.env pins for agentgateway, metrics-server, the registry and PostgreSQL,
# and the images that the substrate chart pins by digest itself (today its own agentgateway build, RustFS and the
# AWS CLI), each by digest and listed once. The harness images are golang-adk, which agent sandboxes run, and
# claude-harness, which the images of the opt-in subscription mode and of the build agent are built on. Each is the
# reference of the last FROM line of images/snapshot-store/Dockerfile and images/claude-subscription/Dockerfile,
# which hack/check-images.sh holds to the kagent chart. The images that only build or create something (the kind
# node, BuildKit, the SBOM scanner, the Go builder) are not among them. For the chart, helm renders it by the
# digest that install/oci-digests.txt records, with the values of install/kagent-export/values/substrate.yaml. An
# image line of it without a digest must name a Substrate image of that record at its tag.
# --platform prints a table with one line per image and platform that counts the Critical and High findings, and
# appends the same table to the file GITHUB_STEP_SUMMARY names when that is set. A finding fails nothing, and the
# accepted file is not read.
#
# An accepted entry has exactly the keys id, image, expires (a date at most 90 days ahead; it holds through that
# day, UTC) and reason (10 to 200 characters). An expired entry fails every scan of drydock's own images.
#
# Exit status: 0 passed (with --platform, every scan completed, whatever it found); 1 a scan that did not
# complete, too little room or an unverified tool, with --platform a chart that could not be rendered or a
# GITHUB_STEP_SUMMARY that cannot be written, and without --platform an unaccepted finding, an expired acceptance or
# a published list with no image; 2 a usage error, or a reference, a name or a file that breaks the rules above
# (with --platform, a list that is malformed or has no image, a Dockerfile that does not give its one harness
# reference, or a chart that pins no image by digest or names another without one).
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
  printf 'usage: image-scan.sh IMAGE REF | image-scan.sh --published | image-scan.sh --platform\n' >&2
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

# add_harness IMAGE REPOSITORY: adds the image that the last stage of images/IMAGE/Dockerfile is built on, a
# digest of ghcr.io/kagent-dev/kagent/REPOSITORY, read as hack/check-images.sh reads it. Every FROM line that
# names that repository must give the same reference.
add_harness() {
  local rel="images/$1/Dockerfile" repository="ghcr.io/kagent-dev/kagent/$2" line last="" ref=""
  local names="ghcr\\.io/kagent-dev/kagent/$2([@:[:space:]]|\$)"
  local pinned="^FROM[[:space:]]+(ghcr\\.io/kagent-dev/kagent/$2@sha256:[a-f0-9]{64})[[:space:]]*\$"
  local from='^FROM[[:space:]]'
  [ -f "$ROOT/$rel" ] || refuse "$rel is missing"
  while IFS= read -r line || [ -n "$line" ]; do
    [[ "$line" =~ $from ]] || continue
    last="$line"
    [[ "$line" =~ $names ]] || continue
    [[ "$line" =~ $pinned ]] ||
      refuse "$rel: a FROM line names $repository other than as $repository@sha256:<64 lowercase hex>"
    [ -z "$ref" ] || [ "$ref" = "${BASH_REMATCH[1]}" ] || refuse "$rel: names two references of $repository"
    ref="${BASH_REMATCH[1]}"
  done <"$ROOT/$rel"
  [[ "$last" =~ $pinned ]] ||
    refuse "$rel: the last FROM line is not $repository@sha256:<64 lowercase hex>"
  add_ref "${BASH_REMATCH[1]}"
}

# add_substrate: adds the images that the substrate chart pins by digest itself, read from the chart as helm
# renders it. Its images without a digest must be the ones that install/oci-digests.txt records, added already.
add_substrate() {
  local chart=ghcr.io/kagent-dev/substrate/helm/substrate values=install/kagent-export/values/substrate.yaml
  local image_re='^[[:space:]]*(-[[:space:]]+)?image:[[:space:]]*(.*[^[:space:]])?[[:space:]]*$'
  local pinned_re='^([a-z0-9][a-z0-9.-]*(/[a-z0-9][a-z0-9._-]*)*)(:[A-Za-z0-9._-]+)?@(sha256:[a-f0-9]{64})$'
  local tagged_re='^ghcr\.io/kagent-dev/substrate/[a-z0-9._-]+:[A-Za-z0-9._-]+$'
  local helm digest line ref repository n=0 found=0
  [ -f "$ROOT/$values" ] || refuse "$values is missing"
  digest="$(oci_digest "$chart:${SUBSTRATE_VERSION:-}")" || exit 2
  helm="$(trusted_tool helm)"
  # A file, not a pipe: the status of a failed helm is seen, so what it printed is never taken for the list.
  "$helm" template substrate "oci://$chart@$digest" -f "$ROOT/$values" >"$SCRATCH_HOME/substrate.yaml" ||
    die "helm template of the substrate chart failed"
  while IFS= read -r line || [ -n "$line" ]; do
    n=$((n + 1))
    [[ "$line" =~ $image_re ]] || continue
    ref="${BASH_REMATCH[2]}"
    if [[ "$ref" =~ $pinned_re ]]; then
      repository="${BASH_REMATCH[1]}"
      # A name with no registry host is on docker.io.
      case "$repository" in
        */*) case "${repository%%/*}" in *.* | localhost) ;; *) repository="docker.io/$repository" ;; esac ;;
        *) repository="docker.io/library/$repository" ;;
      esac
      add_ref "$repository@${BASH_REMATCH[4]}"
      found=1
      continue
    fi
    case "$ref" in
      *@*) refuse "$chart: line $n has an image that is not repository[:tag]@sha256:<64 lowercase hex>: ${ref//[^ -~]/?}" ;;
    esac
    if ! [[ "$ref" =~ $tagged_re ]] || ! (oci_digest "$ref") >/dev/null 2>&1; then
      refuse "$chart: line $n has an image without a digest that $DIGESTS does not record: ${ref//[^ -~]/?}"
    fi
  done <"$SCRATCH_HOME/substrate.yaml"
  [ "$found" = 1 ] || refuse "$chart pins no image by digest: the chart is not what this script reads"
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
  add_harness snapshot-store golang-adk
  add_harness claude-subscription claude-harness
  add_pin AGENTGATEWAY_CONTROLLER_DIGEST "" cr.agentgateway.dev/controller
  add_pin AGENTGATEWAY_PROXY_DIGEST "" cr.agentgateway.dev/agentgateway
  add_pin METRICS_SERVER_IMAGE_DIGEST "" registry.k8s.io/metrics-server/metrics-server
  add_pin REGISTRY_IMAGE registry docker.io/library/registry
  add_pin POSTGRES_IMAGE postgres docker.io/library/postgres
  # Last, because it needs the network: a file that breaks a rule is refused without it.
  add_substrate
elif [ "$mode" = one ]; then
  image_re='^[a-z][a-z0-9-]{1,40}$'
  ref_re='^(localhost:5000|ghcr\.io)/[a-z0-9][a-z0-9._/-]*@sha256:[a-f0-9]{64}$'
  [[ "$1" =~ $image_re ]] || refuse "$1 is not an image name (a to z, 0 to 9 and -, 2 to 41 characters)"
  [[ "$2" =~ $ref_re ]] || refuse "$2 is not an image pinned by digest on localhost:5000 or ghcr.io"
  images=("$1")
  refs=("$2")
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

# findings REF PLATFORM INSECURE IDS: scans one platform of REF and prints one line per finding, tagged below,
# accepted (its id is in the JSON list IDS) or found. It fails when Grype gave no report that can be read.
findings() {
  GRYPE_DB_CACHE_DIR="$SCRATCH_HOME/grype-db" GRYPE_CHECK_FOR_APP_UPDATE=false \
    GRYPE_REGISTRY_INSECURE_USE_HTTP="$3" TMPDIR="$SCRATCH_HOME/tmp" \
    "$grype" -c "$SCRATCH_HOME/grype.yaml" "registry:$1" --platform "$2" -o json >"$SCRATCH_HOME/report.json" ||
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

# row TEXT: one line of the platform table, printed and appended to the job summary when there is one.
row() {
  printf '%s\n' "$1"
  [ -z "${GITHUB_STEP_SUMMARY:-}" ] || printf '%s\n' "$1" >>"$GITHUB_STEP_SUMMARY"
}

if [ "$mode" = platform ]; then
  use_grype
  row '| Platform image | Platform | Critical | High |'
  row '|---|---|---|---|'
  incomplete=0
  for ref in "${refs[@]}"; do
    for platform in linux/amd64 linux/arm64; do
      if ! lines="$(findings "$ref" "$platform" false '[]')"; then
        log "error: the scan of $ref ($platform) did not complete"
        row "| $ref | $platform | not scanned | not scanned |"
        incomplete=1
        continue
      fi
      critical=0 high=0
      while read -r _ _ severity _; do
        case "$severity" in
          Critical) critical=$((critical + 1)) ;;
          High) high=$((high + 1)) ;;
        esac
      done <<<"$lines"
      row "| $ref | $platform | $critical | $high |"
    done
  done
  exit "$incomplete"
fi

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
          elif ($e.image | type) != "string" or ($e.image | test("\\A[a-z][a-z0-9-]{1,40}\\z") | not)
          then "2 \($who): the image is not an image name"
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

[ "${#refs[@]}" -gt 0 ] || die "$PUBLISHED lists no image"

use_grype
: >"$SCRATCH_HOME/matched"

failed=0
incomplete=0

# scan IMAGE REF: scans both platforms of REF and sets failed, and incomplete when Grype gave no report. It is
# never called in a condition, so set -e stays on inside it.
scan() {
  local image="$1" ref="$2" platform ids lines tag text found n insecure=false complete=1 clean=1
  # shellcheck disable=SC2016 # a jq program
  ids="$("$jq" -c --arg image "$image" '[.accepted[] | select(.image == $image) | .id]' "$ROOT/$ACCEPTED")"
  case "$ref" in localhost:5000/*) insecure=true ;; esac
  : >"$SCRATCH_HOME/below"
  : >"$SCRATCH_HOME/accepted"
  for platform in linux/amd64 linux/arm64; do
    if ! lines="$(findings "$ref" "$platform" "$insecure" "$ids")"; then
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
# image says nothing about the entries of the others.
if [ "$incomplete" = 0 ]; then
  only=""
  [ "$mode" = published ] || only="${images[0]}"
  # shellcheck disable=SC2016 # a jq program
  entries="$("$jq" -r --arg image "$only" '.accepted[] | select($image == "" or .image == $image) | "\(.id) \(.image)"' "$ROOT/$ACCEPTED")"
  while IFS=' ' read -r id image; do
    [ -n "$id" ] || continue
    grep -qxF -- "$id $image" "$SCRATCH_HOME/matched" ||
      log "note: $ACCEPTED: $id for $image matches no Critical or High finding"
  done <<<"$entries"
fi
[ "$failed" = 0 ] || exit 1
