#!/bin/bash -p
# Usage: install-launcher.sh GPG-FINGERPRINT
# Installs the drydock launcher (hack/launcher.sh) outside the repository, where the code that checks the
# checkout is not part of it:
#   <home>/.config/drydock/bin/drydock    the launcher, mode 500
#   <home>/.config/drydock/head-signer.asc  your public key with that fingerprint, exported from your gpg, mode 600
#   <home>/.config/drydock/launcher.conf  REPO=<the absolute path of this checkout>, mode 600
# and prints the sha256 of the installed launcher.
#
# This is the one trust-on-first-use step: whatever this checkout holds now is what you install. Run it only
# from a HEAD you have reviewed, and check that the fingerprint is yours (gpg --list-secret-keys
# --with-colons). HEAD must be signed by that key, or the launcher would refuse every run, so that is
# checked first. After that, every `drydock VERB` checks the checkout against the key before it runs anything
# (hack/launcher.sh). To rotate the key, delete head-signer.asc, then run this again from a HEAD the new key
# signed. Every directory on the way must be yours, not a link, and not writable by the group or by others.
set -euo pipefail
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "" "$@"
require_committed_tree

usage() {
  log "usage: install-launcher.sh GPG-FINGERPRINT   (the 40 hexadecimal digits of your signing key)"
  exit 2
}

[ "$#" -eq 1 ] || usage
fpr="$(printf '%s' "$1" | tr 'a-f' 'A-F')"
[[ "$fpr" =~ ^[0-9A-F]{40}([0-9A-F]{24})?$ ]] || usage

base="$REAL_HOME/.config/drydock"
case "$ROOT" in
  *[[:cntrl:]]*) die "the path of this checkout has a control character in it" ;;
esac
[ -f "$ROOT/hack/launcher.sh" ] || die "$ROOT/hack/launcher.sh is missing"
gpg="$(find_gpg)" || die "gpg not found in $GPG_DIRS; it is needed to export the public key $fpr"

# The key: exported from the user's own gpg home (the scratch HOME has none), then read back in a scratch
# one, which must hold exactly one key with exactly this fingerprint that is neither expired nor revoked.
pub="$SCRATCH_HOME/pub.asc"
/usr/bin/env -i HOME="$REAL_HOME" PATH="$SYSTEM_PATH" "$gpg" --batch --no-tty --armor --export "$fpr" >"$pub" 2>/dev/null || true
[ -s "$pub" ] || die "your gpg has no public key $fpr"
gnupg_check="$SCRATCH_HOME/gnupg-check"
mkdir -m 700 "$gnupg_check"
listing="$(GNUPGHOME="$gnupg_check" "$gpg" --batch --no-tty --with-colons --show-keys "$pub" 2>/dev/null)" || die "gpg cannot read the exported key"
pubs=0
first=""
validity=""
while IFS= read -r line; do
  case "$line" in
    pub:*)
      pubs=$((pubs + 1))
      validity="$(printf '%s' "$line" | cut -d: -f2)"
      first="pub"
      ;;
    fpr:*)
      if [ "$first" = pub ]; then
        first="$(printf '%s' "$line" | cut -d: -f10)"
      fi
      ;;
  esac
done <<<"$listing"
[ "$pubs" -eq 1 ] || die "the export holds $pubs keys, not one; give the fingerprint of one primary key"
[ "$first" = "$fpr" ] || die "the key exported is $first, not $fpr; give the fingerprint of the primary key"
case "$validity" in e | r) die "the key $fpr is expired or revoked" ;; esac
head_signed_by "$pub" "$gpg" || die "HEAD is not signed by $fpr: sign it with that key first (git commit --amend -S), or the launcher would refuse every run"

# The directories: made with mode 700 when missing, checked either way.
for d in "$REAL_HOME/.config" "$base" "$base/bin"; do
  if [ ! -e "$d" ] && [ ! -L "$d" ]; then
    mkdir -m 700 "$d"
  fi
done
for d in "$REAL_HOME" "$REAL_HOME/.config" "$base" "$base/bin"; do
  if problem="$(private_path_problem "$d")"; then
    die "$d $problem; it must be yours, not a link, and not writable by the group or by others"
  fi
done
for f in "$base/head-signer.asc" "$base/launcher.conf" "$base/bin/drydock"; do
  if [ -L "$f" ]; then
    die "$f is a symbolic link; remove it first"
  fi
  [ ! -e "$f" ] || [ -f "$f" ] || die "$f is not a regular file; remove it first"
done

# install_file SOURCE DEST MODE: a new file of this mode in the same directory, then renamed over DEST.
install_file() {
  local tmp
  tmp="$(mktemp "$(dirname "$2")/.install.XXXXXX")"
  cat "$1" >"$tmp"
  chmod "$3" "$tmp"
  mv -f "$tmp" "$2"
}

printf 'REPO=%s\n' "$ROOT" >"$SCRATCH_HOME/launcher.conf"
install_file "$pub" "$base/head-signer.asc" 600
install_file "$SCRATCH_HOME/launcher.conf" "$base/launcher.conf" 600
install_file "$ROOT/hack/launcher.sh" "$base/bin/drydock" 500

if command -v sha256sum >/dev/null 2>&1; then
  sum="$(sha256sum "$base/bin/drydock" | cut -d ' ' -f 1)"
else
  sum="$(shasum -a 256 "$base/bin/drydock" | cut -d ' ' -f 1)"
fi
log "installed $base/bin/drydock (sha256 $sum)"
log "pinned the signing key $fpr in $base/head-signer.asc"
log "the checkout it serves: $ROOT"
log "run it as $base/bin/drydock VERB (up, profile, task, aws-*, secret, header, ...); put that directory on your PATH or alias it"
log "from now on HEAD must be signed by that key: merge locally with git merge -S, never in GitHub's web UI"
