#!/bin/bash -p
# Usage: check-snapshot-image.sh
#
# Checks the snapshot store image that this checkout builds (images/snapshot-store/Dockerfile): that it stays
# minimal, that git works in it and that a vulnerability scanner can see what is in it. `make image` runs it. For
# linux/amd64 and linux/arm64 it fails unless the image holds exactly the files of want_files, its package record
# names git, musl, pcre2 and zlib and nothing else, and os-release says alpine. On the Docker server's own
# platform it also fails unless the user is 65532:65532, git is the version of the record and the git commands of
# internal/snapshotstore work with no network, a read-only root and no capabilities. Nothing of the other platform
# is run.
#
# The build context holds tracked files only (check_snapshot_files). It makes no cluster call and reads no secret,
# and it removes the image tag and the container that it makes. Exit status: 0 passed, 1 failed, 2 usage.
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
  docker rm -f "$NAME" >/dev/null 2>&1 || true
  docker image rm "$IMAGE" >/dev/null 2>&1 || true
  remove_private_dirs
}
trap cleanup EXIT

# build PLATFORM OPTION...: builds the store's image for PLATFORM. No provenance or SBOM attestation, so that the
# result is one platform's image and not an index.
build() {
  local platform="$1"
  shift
  docker build --provenance=false --sbom=false -q --platform "$platform" -f "$ROOT/$DOCKERFILE" "$@" "$ROOT" >/dev/null ||
    die "docker build of the snapshot store for $platform failed; fix the error above"
}

# want_files LOADER: every file of the image, and no other. A change to what the image holds changes this list.
want_files() {
  printf '%s\n' etc/os-release lib/apk/db/installed "lib/ld-musl-$1.so.1" snapshot-store usr/bin/git \
    usr/lib/libpcre2-8.so.0 usr/lib/libz.so.1
}

# check_files PLATFORM LOADER: the files, the package record and os-release of PLATFORM's image, read from a tar
# of it, so that nothing in it runs. Sets GIT_VERSION to the version that the record gives git.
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
  record="$(tar -xOf "$tar" lib/apk/db/installed)" || die "$platform: cannot read lib/apk/db/installed from the image"
  packages="$(sed -n 's/^P://p' <<<"$record" | sort | tr '\n' ' ')"
  [ "$packages" = "git musl pcre2 zlib " ] ||
    die "$platform: the package record names '${packages% }', not 'git musl pcre2 zlib'; a scanner sees only what it names, so fix $DOCKERFILE"
  release="$(tar -xOf "$tar" etc/os-release)" || die "$platform: cannot read etc/os-release from the image"
  grep -qx 'ID=alpine' <<<"$release" ||
    die "$platform: etc/os-release does not say ID=alpine, so a scanner cannot read the package record; fix $DOCKERFILE"
  GIT_VERSION="$(awk '/^P:/ { name = substr($0, 3) } /^V:/ && name == "git" { print substr($0, 3) }' <<<"$record")"
}

server="$(docker version --format '{{.Server.Arch}}')" || die "docker version failed; start Docker"
case "$server" in
  arm64 | aarch64) server=arm64 ;;
  amd64 | x86_64) server=amd64 ;;
  *) die "the Docker server is '$server'; the store's image is built for amd64 and arm64 only" ;;
esac

version=""
for arch in amd64 arm64; do
  loader=x86_64
  [ "$arch" = amd64 ] || loader=aarch64
  check_files "linux/$arch" "$loader"
  [ "$arch" != "$server" ] || version="$GIT_VERSION"
done

build "linux/$server" -t "$IMAGE"
user="$(docker image inspect --format '{{.Config.User}}' "$IMAGE")" || die "docker cannot inspect $IMAGE"
[ "$user" = 65532:65532 ] || die "the image's user is '$user', not 65532:65532; set USER in $DOCKERFILE"

# The container keeps a tmpfs while git runs in it, as the store's volume keeps its repositories: its own git
# waits for input that never comes, and the commands run beside it, in the store's environment (git.go).
docker run -d -i --name "$NAME" --network none --read-only --cap-drop ALL \
  --tmpfs /w:rw,uid=65532,gid=65532,mode=0700 \
  -e HOME=/w -e LANG=C -e GIT_CONFIG_GLOBAL=/dev/null -e GIT_CONFIG_NOSYSTEM=1 -e GIT_TERMINAL_PROMPT=0 \
  -e GIT_ALLOC_LIMIT=64m -e GIT_AUTHOR_NAME=check -e GIT_AUTHOR_EMAIL=check@example.com \
  -e GIT_COMMITTER_NAME=check -e GIT_COMMITTER_EMAIL=check@example.com \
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
commit="$(git_in --git-dir=/w/source.git commit-tree "$tree" -m check </dev/null)"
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

log "passed: linux/amd64 and linux/arm64 hold the listed files only; git ${version%-r*} works on linux/$server"
