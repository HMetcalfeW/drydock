#!/bin/bash -p
# Usage: check-snapshot-image.sh
#
# Checks the snapshot store image that this checkout builds (images/snapshot-store/Dockerfile): that it stays
# minimal, that the store and git run in it and that a vulnerability scanner can see what is in it. `make image`
# and `image-scan.sh --built` run it. For linux/amd64 and linux/arm64 it fails unless the image holds exactly the
# files of want_files; the store, git, the loader and the libraries are ELF files of the platform's machine; others
# may execute the store, git and the loader; its package record names git, musl, pcre2 and zlib and nothing else;
# and os-release says alpine. It also fails unless git, the loader, the libraries and os-release are byte for byte
# those of the image that the Dockerfile's one 'FROM <kagent golang-adk>@sha256:<digest> AS kagent' line names, and
# the package record is exactly that image's entries for those four packages. That the line names the image that
# kagent ships is for check-images.sh to check. On the Docker server's own platform it also fails unless the user is
# 65532:65532, the store, started with no configuration, exits saying that DRYDOCK_SNAPSHOT_ROOT must be set, git is
# the version of the record and the git commands of internal/snapshotstore work. Both run with no network, a
# read-only root and no capabilities. Nothing of the other platform is run.
#
# The build context holds tracked files only (check_snapshot_files). It makes no cluster call and reads no secret,
# and it removes the image tag and the containers that it makes. Exit status: 0 passed, 1 failed, 2 usage.
#
# Environment: DRYDOCK_PLATFORM (any: no cluster is called).
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM" "$@"
use_docker_path

DOCKERFILE=images/snapshot-store/Dockerfile
NAME="drydock-snapshot-check-$$"
STORE="$NAME-store"
IMAGE="drydock/snapshot-store:check-$$"

[ "$#" -eq 0 ] || {
  log "usage: check-snapshot-image.sh"
  exit 2
}
check_snapshot_files
require_cmd docker "install Docker"
use_docker_host
use_docker_buildx

cleanup() {
  docker rm -f "$NAME" "$STORE" >/dev/null 2>&1 || true
  docker image rm "$IMAGE" >/dev/null 2>&1 || true
  remove_private_dirs
}
trap cleanup EXIT

# build PLATFORM OPTION...: builds the store's image for PLATFORM. No provenance or SBOM attestation, so that the
# result is one platform's image and not an index.
build() {
  local platform="$1"
  shift
  docker build --provenance=false --sbom=false --platform "$platform" -f "$ROOT/$DOCKERFILE" "$@" "$ROOT" >/dev/null ||
    die "docker build of the snapshot store for $platform failed; fix the error above"
}

# want_files LOADER: every file of the image, and no other. A change to what the image holds changes this list.
want_files() {
  printf '%s\n' etc/os-release lib/apk/db/installed "lib/ld-musl-$1.so.1" snapshot-store usr/bin/git \
    usr/lib/libpcre2-8.so.0 usr/lib/libz.so.1
}

# check_programs PLATFORM LOADER MACHINE TAR TYPES: the programs and libraries of PLATFORM's image are ELF files
# of its machine (MACHINE is e_machine, the two bytes at offset 18 of the header, as the file holds them), and the
# image's user, who owns none of them, may execute the store, git and the loader (TYPES is TAR's long listing).
check_programs() {
  local platform="$1" loader="lib/ld-musl-$2.so.1" machine="$3" tar="$4" types="$5"
  local file="$SCRATCH_HOME/program" name header
  for name in snapshot-store usr/bin/git "$loader" usr/lib/libpcre2-8.so.0 usr/lib/libz.so.1; do
    tar -xOf "$tar" "$name" >"$file" || die "$platform: cannot read $name from the image"
    header="$(od -An -v -tx1 -N20 "$file" | tr -d ' \n')"
    [ "${header:0:8}" = 7f454c46 ] && [ "${header:36:4}" = "$machine" ] ||
      die "$platform: $name is not an ELF file of this platform's machine; build or copy it for $platform in $DOCKERFILE"
  done
  for name in snapshot-store usr/bin/git "$loader"; do
    awk -v name="$name" '$NF == name && substr($1, 10, 1) ~ /[xt]/ { found = 1 } END { exit !found }' <<<"$types" ||
      die "$platform: $name is not executable by others, so the image's user cannot run it; fix its mode in $DOCKERFILE"
  done
}

# kagent_ref: sets KAGENT_REF to the image on the one line of the Dockerfile that starts the stage kagent, which
# git, its libraries and their package records come from.
KAGENT_REF=""
kagent_ref() {
  local re='ghcr\.io/kagent-dev/kagent/golang-adk@sha256:[a-f0-9]{64}'
  KAGENT_REF="$(sed -n -E "s#^FROM[[:space:]]+($re)[[:space:]]+AS[[:space:]]+kagent[[:space:]]*\$#\\1#p" "$ROOT/$DOCKERFILE")" ||
    die "cannot read $DOCKERFILE"
  [[ -n "$KAGENT_REF" && "$KAGENT_REF" != *$'\n'* ]] ||
    die "$DOCKERFILE must have exactly one 'FROM ghcr.io/kagent-dev/kagent/golang-adk@sha256:<64 hex> AS kagent' line; pin that stage by digest"
}

# check_copies PLATFORM LOADER TAR: what PLATFORM's image (TAR) ships from kagent is byte for byte what the image
# KAGENT_REF holds, and its package record is that image's entries for the four packages, cut as the Dockerfile
# cuts them. A second build, whose Dockerfile comes on standard input and runs nothing, takes the files out of
# KAGENT_REF; it reuses the layers that the first build pulled.
check_copies() {
  local platform="$1" loader="lib/ld-musl-$2.so.1" tar="$3"
  local source="$SCRATCH_HOME/kagent.tar" want="$SCRATCH_HOME/want" have="$SCRATCH_HOME/have" name
  printf '%s\n' "FROM $KAGENT_REF AS kagent" 'FROM scratch' \
    'COPY --from=kagent /etc/os-release /etc/os-release' \
    'COPY --from=kagent /lib/apk/db/installed /lib/apk/db/installed' \
    "COPY --from=kagent /$loader /lib/" \
    'COPY --from=kagent /usr/lib/libpcre2-8.so.0 /usr/lib/libz.so.1 /usr/lib/' \
    'COPY --from=kagent /usr/bin/git /usr/bin/git' |
    docker build --provenance=false --sbom=false --platform "$platform" --output "type=tar,dest=$source" - >/dev/null ||
    die "docker build of kagent's files for $platform failed; fix the error above"
  for name in usr/bin/git "$loader" usr/lib/libpcre2-8.so.0 usr/lib/libz.so.1 etc/os-release lib/apk/db/installed; do
    tar -xOf "$source" "$name" >"$want" || die "$platform: cannot read $name from kagent's image"
    if [ "$name" = lib/apk/db/installed ]; then
      awk 'BEGIN{RS="";ORS="\n\n"} /(^|\n)P:(git|musl|pcre2|zlib)\n/' "$want" >"$want.record"
      mv "$want.record" "$want"
    fi
    tar -xOf "$tar" "$name" >"$have" || die "$platform: cannot read $name from the image"
    cmp -s "$want" "$have" ||
      die "$platform: $name differs from what the kagent stage's image in $DOCKERFILE holds (of the package record, its entries for git, musl, pcre2 and zlib); copy it from that stage unchanged"
  done
}

# check_files PLATFORM LOADER MACHINE: the files, the package record and os-release of PLATFORM's image, read from
# a tar of it, so that nothing in it runs, and compared with kagent's. Sets GIT_VERSION to the version that the
# record gives git.
GIT_VERSION=""
check_files() {
  local platform="$1" tar="$SCRATCH_HOME/image.tar" names types odd want extra missing record packages release
  build "$platform" --output "type=tar,dest=$tar"
  { names="$(tar -tf "$tar")" && types="$(tar -tvf "$tar")"; } || die "$platform: tar cannot list the image; run the script again"
  # Plain files and directories only: a link under a listed name would pass a check of names.
  odd="$(sed -n '/^[^-d]/{p;q;}' <<<"$types")"
  [ -z "$odd" ] || die "$platform: not a plain file or directory: $odd; copy the file itself in $DOCKERFILE"
  names="$(sed -n '/\/$/!p' <<<"$names" | sort)"
  want="$(want_files "$2" | sort)"
  extra="$(comm -23 <(printf '%s\n' "$names") <(printf '%s\n' "$want") | tr '\n' ' ')"
  missing="$(comm -13 <(printf '%s\n' "$names") <(printf '%s\n' "$want") | tr '\n' ' ')"
  [ -z "$extra$missing" ] ||
    die "$platform: the image's files differ from want_files in hack/check-snapshot-image.sh (extra: ${extra:-none }; missing: ${missing:-none }); fix $DOCKERFILE, or the list if the change is meant"
  check_programs "$platform" "$2" "$3" "$tar" "$types"
  record="$(tar -xOf "$tar" lib/apk/db/installed)" || die "$platform: cannot read lib/apk/db/installed from the image"
  packages="$(sed -n 's/^P://p' <<<"$record" | sort | tr '\n' ' ')"
  [ "$packages" = "git musl pcre2 zlib " ] ||
    die "$platform: the package record names '${packages% }', not 'git musl pcre2 zlib'; a scanner sees only what it names, so fix $DOCKERFILE"
  release="$(tar -xOf "$tar" etc/os-release)" || die "$platform: cannot read etc/os-release from the image"
  grep -qx 'ID=alpine' <<<"$release" ||
    die "$platform: etc/os-release does not say ID=alpine, so a scanner cannot read the package record; fix $DOCKERFILE"
  check_copies "$platform" "$2" "$tar"
  GIT_VERSION="$(awk '/^P:/ { name = substr($0, 3) } /^V:/ && name == "git" { print substr($0, 3) }' <<<"$record")"
}

kagent_ref
server="$(docker version --format '{{.Server.Arch}}')" || die "docker version failed; start Docker"
case "$server" in
  arm64 | aarch64) server=arm64 ;;
  amd64 | x86_64) server=amd64 ;;
  *) die "the Docker server is '$server'; the store's image is built for amd64 and arm64 only" ;;
esac

version=""
for arch in amd64 arm64; do
  loader=x86_64 machine=3e00
  [ "$arch" = amd64 ] || loader=aarch64 machine=b700
  check_files "linux/$arch" "$loader" "$machine"
  [ "$arch" != "$server" ] || version="$GIT_VERSION"
done

build "linux/$server" -t "$IMAGE"
user="$(docker image inspect --format '{{.Config.User}}' "$IMAGE")" || die "docker cannot inspect $IMAGE"
[ "$user" = 65532:65532 ] || die "the image's user is '$user', not 65532:65532; set USER in $DOCKERFILE"

# The store itself, locked down as git is below: with no configuration it says which setting is missing and exits.
# One that cannot run says something else, and one that serves all the same never exits. macOS has no timeout(1),
# so the wait is a count of looks, a second apart.
docker run -d --name "$STORE" --network none --read-only --cap-drop ALL "$IMAGE" >/dev/null ||
  die "the store does not start in the linux/$server image (error above); fix $DOCKERFILE"
looks=0
while :; do
  state="$(docker inspect --format '{{.State.Status}} {{.State.ExitCode}}' "$STORE")" ||
    die "docker cannot inspect the store's container"
  case "$state" in 'exited '*) break ;; esac
  [ "$looks" -lt 30 ] ||
    die "the store in the linux/$server image has not exited after a start with no configuration (state: ${state% *}); see cmd/snapshot-store and $DOCKERFILE"
  looks=$((looks + 1))
  sleep 1
done
said="$(docker logs "$STORE" 2>&1)" || die "docker cannot read the log of the store's container"
{ [ "$state" != 'exited 0' ] && grep -qF 'DRYDOCK_SNAPSHOT_ROOT must be set' <<<"$said"; } ||
  die "the store in the linux/$server image did not fail on its missing DRYDOCK_SNAPSHOT_ROOT (exit status ${state#exited }, log: ${said:-none}); fix $DOCKERFILE or cmd/snapshot-store"

# The container keeps a tmpfs while git runs in it, as the store's volume keeps its repositories: its own git
# waits for input that never comes, and the commands run beside it, with the variables the store sets for git
# (git.go). PATH stays the image's, on which the store looks git up.
docker run -d -i --name "$NAME" --network none --read-only --cap-drop ALL \
  --tmpfs /w:rw,uid=65532,gid=65532,mode=0700 \
  -e HOME=/w -e LANG=C -e GIT_CONFIG_GLOBAL=/dev/null -e GIT_CONFIG_NOSYSTEM=1 -e GIT_TERMINAL_PROMPT=0 \
  -e GIT_ALLOC_LIMIT=64m \
  --entrypoint git "$IMAGE" hash-object --stdin >/dev/null ||
  die "git does not start in the linux/$server image; fix $DOCKERFILE"

# git_in ARG...: one git command in that container.
git_in() {
  docker exec -i "$NAME" git "$@" ||
    die "'git $*' failed in the linux/$server image (error above); the store needs it, so fix $DOCKERFILE"
}

got="$(git_in version </dev/null)"
[ "$got" = "git version ${version%-r*}" ] ||
  die "the image says '$got' but its package record says git $version; both must be of one package, so fix $DOCKERFILE"
git_in init --quiet --bare --template= --initial-branch=main /w/source.git </dev/null
git_in init --quiet --bare --template= --initial-branch=main /w/store.git </dev/null
blob="$(git_in --git-dir=/w/source.git hash-object -w --stdin <<<check)"
tree="$(printf '100644 blob %s\tfile\n' "$blob" | git_in --git-dir=/w/source.git mktree)"
commit="$(git_in -c user.name=check -c user.email=check@example.com --git-dir=/w/source.git commit-tree "$tree" -m check </dev/null)"
git_in --git-dir=/w/source.git pack-objects --quiet --revs --stdout <<<"$commit" >"$SCRATCH_HOME/pack"
git_in --git-dir=/w/store.git index-pack --fsck-objects --stdin <"$SCRATCH_HOME/pack" >/dev/null
git_in --git-dir=/w/store.git update-ref refs/heads/main "$commit" </dev/null
git_in --git-dir=/w/store.git cat-file --batch-all-objects \
  '--batch-check=%(objectname) %(objecttype) %(objectsize) %(deltabase)' </dev/null >/dev/null
git_in --git-dir=/w/store.git cat-file commit "$commit" </dev/null >/dev/null
git_in --git-dir=/w/store.git ls-tree -r -t -z -l --full-tree "$commit" </dev/null >/dev/null
git_in --git-dir=/w/store.git cat-file blob "$blob" </dev/null >/dev/null
git_in upload-pack --stateless-rpc --http-backend-info-refs /w/store.git </dev/null >"$SCRATCH_HOME/refs"
grep -aq refs/heads/main "$SCRATCH_HOME/refs" ||
  die "git upload-pack advertised no refs/heads/main in the linux/$server image; fix $DOCKERFILE"
# A fetch of the commit: upload-pack starts git pack-objects, so git has to find itself on PATH.
printf '003ewant %s no-progress\n00000009done\n' "$commit" |
  git_in upload-pack --stateless-rpc /w/store.git >"$SCRATCH_HOME/fetch"
grep -aq PACK "$SCRATCH_HOME/fetch" ||
  die "git upload-pack sent no pack in the linux/$server image; fix $DOCKERFILE"

log "passed: linux/amd64 and linux/arm64 hold the listed files only, with kagent's git, libraries and records; the store starts and git ${version%-r*} works on linux/$server"
