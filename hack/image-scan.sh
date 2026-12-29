#!/bin/bash -p
# Scans a container image for known vulnerabilities with Grype, for linux/amd64 and linux/arm64, and fails on a
# Critical or High finding, with a fix or without one, unless install/accepted-vulnerabilities.json accepts it for
# that image by name.
#
# Usage: hack/image-scan.sh IMAGE REF    scan REF; the acceptances that count are those of IMAGE
#        hack/image-scan.sh --published  scan every image of install/published-images.txt
#
# IMAGE is a name such as snapshot-store. REF is that image pinned by digest on localhost:5000 (read over HTTP) or
# ghcr.io. It keeps no variable of the caller (see clean_env in lib.sh), so Grype sees no Docker login and no
# setting of its own from the shell. The vulnerability database (over 4 GB) is downloaded once a run into a scratch
# directory under TMPDIR, which needs 8 GB free.
#
# An accepted entry has exactly the keys id, image, expires (a date at most 90 days ahead; it holds through that
# day, UTC) and reason (10 to 200 characters). An expired entry fails every scan.
#
# Exit status: 0 passed; 1 an unaccepted finding, an expired acceptance, a scan that did not complete, too little
# room or an unverified tool; 2 a usage error, or a reference, a name or a file that breaks the rules above.
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "" "$@"

ACCEPTED=install/accepted-vulnerabilities.json
PUBLISHED=install/published-images.txt
NEEDED_KIB=$((8 * 1024 * 1024))

usage() {
  printf 'usage: image-scan.sh IMAGE REF | image-scan.sh --published\n' >&2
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
  2:--*) usage ;;
  2:*) ;;
  *) usage ;;
esac

images=()
refs=()
if [ "$mode" = one ]; then
  image_re='^[a-z][a-z0-9-]{1,40}$'
  ref_re='^(localhost:5000|ghcr\.io)/[a-z0-9][a-z0-9._/-]*@sha256:[a-f0-9]{64}$'
  [[ "$1" =~ $image_re ]] || refuse "$1 is not an image name (a to z, 0 to 9 and -, 2 to 41 characters)"
  [[ "$2" =~ $ref_re ]] || refuse "$2 is not an image pinned by digest on localhost:5000 or ghcr.io"
  images=("$1")
  refs=("$2")
else
  line_re='^ghcr\.io/hmetcalfew/drydock/[a-z][a-z0-9-]{1,40}@sha256:[a-f0-9]{64}$'
  blank_re='^[[:space:]]*(#.*)?$'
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

# The accepted file is checked whole before anything is scanned, and with nothing to scan too. Each line of the
# answer is an exit status and a problem.
jq="$(trusted_tool jq)"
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

if [ "${#refs[@]}" -eq 0 ]; then
  printf 'no published images recorded\n'
  exit 0
fi

grype="$(trusted_tool grype)"
mkdir "$SCRATCH_HOME/tmp"
# Grype reads .grype.yaml of the current directory, and an ignore rule there hides findings. Every call names this
# empty file instead (it takes no /dev/null: the name must end in .yaml).
: >"$SCRATCH_HOME/grype.yaml"
free="$(df -Pk "$SCRATCH_HOME" | awk 'NR == 2 { print $4 }')"
[[ "$free" =~ ^[0-9]+$ ]] || die "cannot read the free space under $SCRATCH_HOME"
[ "$free" -ge "$NEEDED_KIB" ] ||
  die "less than 8 GB free under ${TMPDIR:-/tmp}: the vulnerability database alone takes over 4 GB (set TMPDIR to a directory on a larger disk)"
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
    # shellcheck disable=SC2016 # a jq program
    if ! GRYPE_DB_CACHE_DIR="$SCRATCH_HOME/grype-db" GRYPE_CHECK_FOR_APP_UPDATE=false \
      GRYPE_REGISTRY_INSECURE_USE_HTTP="$insecure" TMPDIR="$SCRATCH_HOME/tmp" \
      "$grype" -c "$SCRATCH_HOME/grype.yaml" "registry:$ref" --platform "$platform" -o json >"$SCRATCH_HOME/report.json" ||
      ! lines="$("$jq" -r -s --argjson ids "$ids" '
        def shown: tostring | gsub("[^ -~]"; "?");
        if length == 1 and (.[0] | type) == "object" and (.[0].matches | type) == "array"
          and all(.[0].matches[]; (.vulnerability.id | type) == "string"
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
        else error("not a report with a list of matches, each with a severity that Grype defines")
        end
      ' "$SCRATCH_HOME/report.json")"; then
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
